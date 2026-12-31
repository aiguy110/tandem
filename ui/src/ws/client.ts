// Durable WebSocket client for the Tandem daemon.
//
// - Token auth (D15): the token is read once from the URL fragment (#t=<token>),
//   persisted to localStorage, and appended as ?token= on the WS URL. A 4401
//   close means the token was rejected → surface the paste-token screen.
// - Auto-reconnect with exponential backoff + jitter.
// - The client is transport only: it hands raw ServerMsgs to `onMessage` and
//   reports transport state via `onState`. All state projection lives in the
//   store, which also decides what to (re)subscribe on (re)connect.

import type { ClientMsg, ServerMsg } from '../wire';

export type ConnState = 'connecting' | 'connected' | 'reconnecting' | 'need-token' | 'rejected';

const TOKEN_KEY = 'tandem.token';

// Resolve the token: URL fragment (#t=…) wins and is persisted, else localStorage.
export function resolveToken({ fragmentOnly = false } = {}): string | null {
  const frag = window.location.hash;
  // A route (#/…) can carry a parameter that is also called t.
  const m = frag.startsWith('#/') ? null : frag.match(/[#&]t=([^&]+)/);
  if (m) {
    const tok = decodeURIComponent(m[1]);
    localStorage.setItem(TOKEN_KEY, tok);
    // Strip the token out of the visible URL so it doesn't linger in the bar.
    history.replaceState(null, '', window.location.pathname + window.location.search);
    return tok;
  }
  return fragmentOnly ? null : storedToken();
}

export function storeToken(tok: string): void {
  localStorage.setItem(TOKEN_KEY, tok.trim());
}
export function clearToken(): void {
  localStorage.removeItem(TOKEN_KEY);
}
export function storedToken(): string | null {
  return localStorage.getItem(TOKEN_KEY);
}

// The WS origin: a runtime override (window.__TANDEM_WS__ or VITE_TANDEM_WS at
// build time) else same-origin (the daemon serves UI + WS on one port, D15).
function wsBase(): string {
  const override =
    (globalThis as { __TANDEM_WS__?: string }).__TANDEM_WS__ ??
    (import.meta.env.VITE_TANDEM_WS as string | undefined);
  if (override) return override;
  const proto = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
  return `${proto}//${window.location.host}`;
}

export interface WsClientOpts {
  onMessage: (msg: ServerMsg) => void;
  onState: (state: ConnState) => void;
  // Called every time a socket opens, so the store can (re)subscribe with sinceSeq.
  onOpen: () => void;
  // Round-trip health of the open socket, sampled with periodic pings.
  onHealth?: (health: LinkHealth) => void;
  // A command whose first reply took long enough to be worth explaining.
  onSlowCommand?: (report: SlowCommand) => void;
  // A stalled socket was replaced by a parallel one that connected first.
  onLinkSwitched?: (report: LinkSwitch) => void;
}

// How long wake()'s liveness probe waits for its pong before deciding
// the socket is dead. Short enough to feel instant, long enough for a phone
// re-acquiring its radio on unlock.
const WAKE_PROBE_TIMEOUT_MS = 3000;

// How often the link is probed. Probes are skipped while the page is hidden: a
// throttled background tab would report its own timer slop as network latency.
// A command sent on an idle link also probes at once (at most every
// PROBE_KICK_GAP_MS), so a stall is noticed when the user acts, not up to an
// interval later.
const RTT_TICK_MS = 1000;
const RTT_INTERVAL_MS = 5000;
const PROBE_KICK_GAP_MS = 1000;
// A probe unanswered this long, with nothing else received for as long, marks
// the link stalled. On a lossy mobile link TCP retransmit backoff can hold a
// socket silent for minutes, so a stalled link is hedged: a second socket is
// opened in parallel and whichever answers first wins (the old one by its
// pong, the new one by opening). Traffic still arriving defers the hedge so a
// slow but working link (a large replay on cellular) is not replaced.
const HEDGE_AFTER_MS = 4000;
// Minimum gap between hedge attempts, and how long one may stay connecting.
const HEDGE_RETRY_MS = 5000;
const CANDIDATE_TIMEOUT_MS = 10_000;
// First-reply latency above which a command is reported through onSlowCommand.
const SLOW_COMMAND_MS = 3000;
const MAX_TRACKED_COMMANDS = 200;

export interface LinkHealth {
  rttMs: number | null;
  // A probe has gone unanswered, and nothing arrived, for HEDGE_AFTER_MS.
  stale: boolean;
  // Bytes the browser has accepted for sending but not yet put on the wire.
  bufferedBytes: number;
}

export interface SlowCommand {
  command: string;
  corrId: string;
  // Send (onto the socket) to first reply carrying the same corrId.
  latencyMs: number;
  // Time spent in the offline outbox before the send.
  queuedMs: number;
  bufferedBytes: number;
}

export interface LinkSwitch {
  // From the stall being detected to the replacement socket taking over.
  staleMs: number;
  // How long the replacement socket took to open.
  connectMs: number;
}

interface TrackedCommand {
  command: string;
  sentAt: number;
  queuedMs: number;
  bufferedBytes: number;
}

export class WsClient {
  private ws: WebSocket | null = null;
  private token: string | null = null;
  private attempts = 0;
  private reconnectTimer: ReturnType<typeof setTimeout> | null = null;
  private closedByUs = false;
  private outbox: { m: ClientMsg; queuedAt: number }[] = [];
  private probeTimer: ReturnType<typeof setTimeout> | null = null;
  private probeId: string | null = null;
  private probeSequence = 0;
  private snapshots = new Map<string, string[]>();
  private inflight = new Map<string, TrackedCommand>();
  private rttTimer: ReturnType<typeof setTimeout> | undefined;
  private rttPingId: string | null = null;
  private rttSentAt = 0;
  private rttSequence = 0;
  private lastRttMs: number | null = null;
  private lastRecvAt = 0;
  // When the current socket was declared stalled (0 while healthy). Sends are
  // held in the outbox meanwhile so they go out on whichever socket wins.
  private stalledSince = 0;
  private candidate: WebSocket | null = null;
  private candidateTimer: ReturnType<typeof setTimeout> | undefined;
  private lastHedgeAt = 0;

  constructor(private opts: WsClientOpts) {}

  start(token: string | null): void {
    this.token = token;
    this.closedByUs = false;
    if (!token) {
      this.opts.onState('need-token');
      return;
    }
    this.connect();
  }

  setToken(token: string): void {
    clearReconnect(this);
    this.token = token;
    storeToken(token);
    this.attempts = 0;
    this.closeSocket();
    this.connect();
  }

  private connect(): void {
    if (!this.token) {
      this.opts.onState('need-token');
      return;
    }
    this.opts.onState(this.attempts === 0 ? 'connecting' : 'reconnecting');
    const ws = this.newSocket();
    if (!ws) {
      this.scheduleReconnect();
      return;
    }
    this.ws = ws;
    this.snapshots.clear();
    this.wire(ws);
    ws.onopen = () => {
      if (this.ws !== ws) return;
      this.opened();
    };
  }

  private newSocket(): WebSocket | null {
    try {
      return new WebSocket(`${wsBase()}/?token=${encodeURIComponent(this.token ?? '')}`);
    } catch {
      return null;
    }
  }

  private opened(): void {
    this.attempts = 0;
    this.lastRecvAt = Date.now();
    this.opts.onState('connected');
    this.startRtt();
    // Flush anything queued while offline, then let the store subscribe.
    this.flushOutbox();
    this.opts.onOpen();
  }

  private flushOutbox(): void {
    const pending = this.outbox;
    this.outbox = [];
    const now = Date.now();
    for (const entry of pending) this.rawSend(entry.m, now - entry.queuedAt);
  }

  private wire(ws: WebSocket): void {
    ws.onmessage = (e) => {
      if (this.ws !== ws) return;
      this.lastRecvAt = Date.now();
      let msg: ServerMsg;
      try {
        msg = JSON.parse(e.data as string);
      } catch {
        return;
      }
      if (msg.t === 'pong') {
        if (msg.corrId === this.probeId) {
          if (this.probeTimer) clearTimeout(this.probeTimer);
          this.probeTimer = null;
          this.probeId = null;
        }
        if (msg.corrId === this.rttPingId) {
          this.lastRttMs = Date.now() - this.rttSentAt;
          this.rttPingId = null;
          this.linkAnswered();
        }
        return;
      }
      if ('corrId' in msg) this.noteReply(msg.corrId);
      if (msg.t === 'snapshot_start') {
        this.snapshots.set(`${msg.sessionId}/${msg.replayId}`, []);
        return;
      }
      if (msg.t === 'snapshot_chunk') {
        this.snapshots.get(`${msg.sessionId}/${msg.replayId}`)?.push(msg.data);
        return;
      }
      if (msg.t === 'snapshot_end') {
        const key = `${msg.sessionId}/${msg.replayId}`;
        const chunks = this.snapshots.get(key);
        this.snapshots.delete(key);
        if (chunks) {
          try {
            const snapshot = JSON.parse(chunks.join('')) as Extract<ServerMsg, { t: 'snapshot' }>;
            // Federation rewrites the envelope; the opaque JSON chunks still
            // contain the child's local ID. Use the routed envelope's ID.
            snapshot.sessionId = msg.sessionId;
            this.opts.onMessage(snapshot);
          } catch { this.forceReconnect(); }
        }
        return;
      }
      this.opts.onMessage(msg);
    };

    ws.onclose = (e) => {
      if (this.ws !== ws) return;
      console.info('Tandem WebSocket closed', { code: e.code, reason: e.reason, clean: e.wasClean });
      this.ws = null;
      this.closeSocket(); // Clear this generation's pending probe and snapshot fragments.
      if (this.closedByUs) return;
      if (e.code === 4401) {
        // Token rejected — no amount of reconnecting helps.
        this.opts.onState('rejected');
        return;
      }
      this.scheduleReconnect();
    };

    ws.onerror = () => {
      // onclose will follow; nothing to do here (avoids double-scheduling).
    };
  }

  // The current socket answered a probe: it won any hedge in progress.
  private linkAnswered(): void {
    if (this.stalledSince) {
      console.info('Tandem WebSocket stall ended on the existing socket', { staleMs: Date.now() - this.stalledSince, hedging: this.candidate !== null });
      this.stalledSince = 0;
      this.dropCandidate();
      this.flushOutbox();
    }
    this.emitHealth();
  }

  private startHedge(now: number): void {
    if (this.candidate || now - this.lastHedgeAt < HEDGE_RETRY_MS) return;
    const ws = this.newSocket();
    if (!ws) return;
    this.lastHedgeAt = now;
    this.candidate = ws;
    console.info('Tandem WebSocket stalled; opening a parallel socket', { staleMs: now - this.stalledSince, bufferedBytes: this.ws?.bufferedAmount ?? 0 });
    ws.onclose = () => {
      if (this.candidate === ws) this.dropCandidate();
    };
    ws.onopen = () => {
      if (this.candidate === ws) this.adoptCandidate(ws, now);
    };
    this.candidateTimer = setTimeout(() => {
      if (this.candidate === ws) this.dropCandidate();
    }, CANDIDATE_TIMEOUT_MS);
  }

  private dropCandidate(): void {
    clearTimeout(this.candidateTimer);
    this.candidateTimer = undefined;
    const ws = this.candidate;
    this.candidate = null;
    if (!ws) return;
    ws.onopen = ws.onmessage = ws.onclose = ws.onerror = null;
    try {
      ws.close();
    } catch {
      /* ignore */
    }
  }

  // The parallel socket opened before the stalled one answered. Retire the old
  // socket and run the ordinary reconnect path on the new one: the store
  // resubscribes from its last seq, replays prompts by their durable request
  // IDs, and fails other commands whose replies were in flight, exactly as
  // after any reconnect. Sends held during the stall go out on the new socket.
  private adoptCandidate(ws: WebSocket, startedAt: number): void {
    const now = Date.now();
    const report = { staleMs: now - this.stalledSince, connectMs: now - startedAt };
    clearTimeout(this.candidateTimer);
    this.candidateTimer = undefined;
    this.candidate = null;
    console.info('Tandem WebSocket switched to the parallel socket', report);
    this.opts.onState('reconnecting');
    this.closeSocket();
    this.ws = ws;
    this.wire(ws);
    this.opened();
    this.opts.onLinkSwitched?.(report);
  }

  private scheduleReconnect(): void {
    this.opts.onState('reconnecting');
    this.attempts++;
    const base = Math.min(15000, 300 * 2 ** Math.min(this.attempts, 6));
    const delay = base / 2 + Math.random() * (base / 2);
    clearReconnect(this);
    this.reconnectTimer = setTimeout(() => this.connect(), delay);
  }

  private rawSend(m: ClientMsg, queuedMs = 0): void {
    if (!this.ws || this.ws.readyState !== WebSocket.OPEN) return;
    const corrId = 'corrId' in m ? m.corrId : undefined;
    const sentAt = Date.now();
    if (typeof corrId !== 'string') {
      this.ws.send(JSON.stringify(m));
    } else {
      // Commands carry the browser's send time so the daemon log can say how
      // long each one spent in transit, and are timed until their first reply.
      if (m.t !== 'ping') {
        const oldest = this.inflight.keys().next();
        if (this.inflight.size >= MAX_TRACKED_COMMANDS && !oldest.done) this.inflight.delete(oldest.value);
        this.inflight.set(corrId, { command: m.t, sentAt, queuedMs, bufferedBytes: this.ws.bufferedAmount ?? 0 });
      }
      this.ws.send(JSON.stringify({ ...m, clientTs: sentAt }));
    }
    if (m.t !== 'ping' && m.t !== 'client_diag' && this.rttPingId === null && sentAt - this.rttSentAt >= PROBE_KICK_GAP_MS && this.rttTimer !== undefined && document.visibilityState !== 'hidden') this.sendProbe(sentAt);
  }

  private sendProbe(now: number): void {
    this.rttPingId = `rtt-${++this.rttSequence}`;
    this.rttSentAt = now;
    this.rawSend({ t: 'ping', corrId: this.rttPingId });
  }

  private noteReply(corrId: unknown): void {
    if (typeof corrId !== 'string') return;
    const tracked = this.inflight.get(corrId);
    if (!tracked) return;
    this.inflight.delete(corrId);
    const latencyMs = Date.now() - tracked.sentAt;
    if (latencyMs < SLOW_COMMAND_MS && tracked.queuedMs < SLOW_COMMAND_MS) return;
    this.opts.onSlowCommand?.({ command: tracked.command, corrId, latencyMs, queuedMs: tracked.queuedMs, bufferedBytes: tracked.bufferedBytes });
  }

  private startRtt(): void {
    this.stopRtt();
    // The socket has just opened, which is as good as an answered probe.
    this.rttSentAt = Date.now();
    this.rttTimer = setTimeout(() => this.tickRtt(), RTT_TICK_MS);
  }

  private stopRtt(): void {
    clearTimeout(this.rttTimer);
    this.rttTimer = undefined;
    this.rttPingId = null;
    this.lastRttMs = null;
    this.stalledSince = 0;
  }

  private tickRtt(): void {
    this.rttTimer = undefined;
    const ws = this.ws;
    if (!ws || ws.readyState !== WebSocket.OPEN) return;
    this.rttTimer = setTimeout(() => this.tickRtt(), RTT_TICK_MS);
    if (typeof document !== 'undefined' && document.visibilityState === 'hidden') {
      this.rttPingId = null;
      return;
    }
    const now = Date.now();
    if (this.rttPingId !== null) {
      // Re-evaluate on every tick so a stalled link is reported and hedged
      // without waiting for a pong that may never come.
      if (!this.stalledSince && now - this.rttSentAt >= HEDGE_AFTER_MS && now - this.lastRecvAt >= HEDGE_AFTER_MS) {
        this.stalledSince = now;
        console.warn('Tandem WebSocket stalled: probe unanswered', { probeAgeMs: now - this.rttSentAt, silentMs: now - this.lastRecvAt, bufferedBytes: ws.bufferedAmount ?? 0 });
      }
      if (this.stalledSince) this.startHedge(now);
      this.emitHealth();
      return;
    }
    if (now - this.rttSentAt < RTT_INTERVAL_MS) return;
    this.sendProbe(now);
  }

  private emitHealth(): void {
    this.opts.onHealth?.({ rttMs: this.lastRttMs, stale: this.stalledSince !== 0, bufferedBytes: this.ws?.bufferedAmount ?? 0 });
  }

  // Public send: queues while offline or stalled so intent isn't lost across a
  // blip. Returns true when written to an open, live socket, false when
  // queued/dropped.
  // A written message can still be lost if that socket dies before the
  // daemon reads it; it is not replayed on reconnect.
  send(m: ClientMsg): boolean {
    if (this.ws && this.ws.readyState === WebSocket.OPEN && !this.stalledSince) {
      this.rawSend(m);
      return true;
    }
    // Input and diagnostics describe the moment they were produced; dashboard
    // and inference usage requests are scoped to an open view.
    // Never queue Telegram or people commands: they can change who has access
    // or carry a BotFather token. Nor a secret the user typed.
    if (m.t !== 'browser_input' && m.t !== 'client_diag' && m.t !== 'dashboard_read' && m.t !== 'dashboard_write' && m.t !== 'dashboard_spawn' && m.t !== 'inference_usage' && m.t !== 'telegram_admin' && m.t !== 'people_admin' && m.t !== 'dashboard_access' && m.t !== 'resolve_secret') this.outbox.push({ m, queuedAt: Date.now() });
    return false;
  }

  private closeSocket(): void {
    if (this.probeTimer) {
      clearTimeout(this.probeTimer);
      this.probeTimer = null;
    }
    this.probeId = null;
    this.stopRtt();
    this.dropCandidate();
    this.inflight.clear();
    this.snapshots.clear();
    if (this.ws) {
      this.closedByUs = true;
      const retiring = this.ws;
      this.ws = null;
      retiring.onopen = retiring.onmessage = retiring.onclose = retiring.onerror = null;
      try {
        retiring.close();
      } catch {
        /* ignore */
      }
      this.closedByUs = false;
    }
  }

  reconnectTimerRef(): ReturnType<typeof setTimeout> | null {
    return this.reconnectTimer;
  }
  clearReconnectTimer(): void {
    this.reconnectTimer = null;
  }

  // Called on resume-from-hidden (visibilitychange -> visible, pageshow) to
  // recover promptly from a socket the mobile OS silently killed while the
  // page was frozen.
  //
  // readyState alone can't answer "is this dead": a half-open socket keeps
  // reporting OPEN until some future write notices. But unconditionally
  // reconnecting is worse — every ordinary tab switch would drop a healthy
  // connection and force a full replay. So probe instead: ask the daemon for
  // a dedicated ping it always answers, and reconnect if its pong never comes
  // back. Healthy sockets survive; dead ones are replaced in ~3s instead of
  // waiting out scheduleReconnect's backoff, which stays as-is for genuine
  // network failures.
  wake(): void {
    if (this.closedByUs) return; // stop()/not started yet
    if (!this.token) return; // need-token state — nothing to reconnect
    const ws = this.ws;
    if (ws && ws.readyState === WebSocket.CONNECTING) return; // already mid-connect
    if (!ws || ws.readyState !== WebSocket.OPEN) {
      this.forceReconnect();
      return;
    }
    if (this.probeTimer) return; // a probe is already outstanding
    const probeId = `wake-${++this.probeSequence}`;
    this.probeId = probeId;
    this.rawSend({ t: 'ping', corrId: probeId });
    this.probeTimer = setTimeout(() => {
      this.probeTimer = null;
      if (this.probeId === probeId) this.forceReconnect();
    }, WAKE_PROBE_TIMEOUT_MS);
  }

  private forceReconnect(): void {
    console.info('Tandem WebSocket recovery requested', { readyState: this.ws?.readyState, probePending: this.probeId !== null });
    clearReconnect(this);
    this.attempts = 0;
    this.closeSocket();
    this.connect();
  }
}

function clearReconnect(c: WsClient): void {
  const t = c.reconnectTimerRef();
  if (t) {
    clearTimeout(t);
    c.clearReconnectTimer();
  }
}
