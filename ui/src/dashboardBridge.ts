// The parent side of the `dashboard/v1` bridge (docs/artifacts.md, "Dashboards"),
// shared by the Tandem UI and the Telegram dashboard page (dashboardHost.ts).
// Keep it free of UI imports: the Telegram page must stay small.

import { artifactDocument } from './artifactDocument';
import type { AttentionAnswer, AttentionQuestion, DashboardCollectionRead, DashboardCollectionWrite } from './wire';

const PROTOCOL = 'dashboard/v1';
const MAX_IN_FLIGHT = 8;
const BUSY = 'Too many dashboard requests in progress';
export const CONFIRMING = 'Another request is awaiting confirmation';
// Mirrors the daemon's 64 KB document limit (internal/orchestration); the
// daemon enforces it on the stored document.
const MAX_WRITE_JSON = 64 << 10;
// Mirrors the daemon's dashboard_spawn limits (internal/wsserver/dashboard.go).
export const MAX_SPAWN_PROMPT_BYTES = 32 << 10;
const MAX_SPAWN_TITLE = 200;
const MAX_ANSWERS = 100;
export const MAX_SESSION_NAME = 80;

export interface DashboardSpawnInput {
  prompt: string;
  name: string;
  autoOpen: boolean;
}

export type DashboardReply<T> = (message: { result: T } | { error: string }) => void;
export type DashboardSpawnReply = DashboardReply<{ sessionId: string; ref: string }>;

// An open request_attention card or tool permission on the dashboard's host.
export interface DashboardAsk {
  id: string;
  kind: 'attention' | 'permission';
  // Changes with the content, so answers can't go to a form that replaced the
  // one the user saw.
  version: number;
  sessionId: string;
  sessionName: string;
  title: string;
  message?: string;
  raisedAt: number;
  questions?: AttentionQuestion[];
}

export interface DashboardAsks {
  list(): DashboardAsk[];
  answer(id: string, version: number, answers: AttentionAnswer[]): Promise<void>;
  // Shows Tandem's own confirmation for a permission. Returns why it can't.
  confirmPermission(id: string, reply: DashboardReply<object>): string | undefined;
}

export interface DashboardBridgeHost {
  // Whether the dashboard is the one on screen; a hidden one gets no answers.
  current(): boolean;
  // Changes whenever dashboard data may have changed, to spot stale reads.
  version(): number;
  read(request: DashboardCollectionRead, signal: AbortSignal): Promise<unknown>;
  write(request: DashboardCollectionWrite, signal: AbortSignal): Promise<unknown>;
  // Opens a known session of the dashboard's host without leaving the app.
  openSession?(sessionId: string): boolean;
  // What waits on the user. Absent where only the owner's data is served.
  asks?: DashboardAsks;
  // Offers a session start to the user; false when another one is waiting.
  // Absent where dashboards may not start sessions.
  spawn?(request: DashboardSpawnInput, reply: DashboardSpawnReply, signal: AbortSignal): boolean;
}

export interface DashboardBridge {
  // Tells a watching dashboard to read its data again.
  changed(): void;
  // Tells a watching dashboard that has listed asks to list them again.
  asksChanged(): void;
  // Passes on the parameters of a link followed while the dashboard is open.
  setParams(params: string): void;
  dispose(): void;
}

// params is the query string of the dashboard's link. Anyone can write a link,
// so it must not be able to end the script it is embedded in.
export function dashboardDocument(html: string, token: string, params = '', canOpenSession = false): string {
  const bootstrap = `<script>{const token=${JSON.stringify(token)};Object.defineProperty(window,'tandemDashboardToken',{value:token});Object.defineProperty(window,'tandemDashboardParams',{value:${JSON.stringify(params).replace(/</g, '\\u003c')}});Object.defineProperty(window,'tandemDashboardCanOpenSession',{value:${canOpenSession}});addEventListener('pagehide',()=>parent.postMessage({tandem:'${PROTOCOL}',token,type:'unloaded'},'*'),{once:true});}</script>`;
  return artifactDocument(html, bootstrap);
}

function validString(value: unknown): value is string {
  return typeof value === 'string' && value.length <= 8_192;
}

function collectionRead(message: Record<string, unknown>): DashboardCollectionRead | undefined {
  const { op, paddler, collection, id, where, orderBy, limit, cursor } = message;
  if (paddler !== undefined && !validString(paddler)) return;
  if (op === 'list') return { op, paddler };
  if (!validString(collection) || !collection) return;
  if (op === 'get' && validString(id) && id) return { op, paddler, collection, id };
  if (op !== 'query' || (orderBy !== undefined && !validString(orderBy)) || (cursor !== undefined && !validString(cursor))) return;
  if (limit !== undefined && (typeof limit !== 'number' || !Number.isSafeInteger(limit))) return;
  let filters: Record<string, unknown> | undefined;
  if (where !== undefined) {
    if (where === null || typeof where !== 'object' || Array.isArray(where)) return;
    try {
      if (JSON.stringify(where).length > 32_768) return;
      filters = where as Record<string, unknown>;
    } catch {
      // A window message can carry cyclic values and BigInts; JSON can't.
      return;
    }
  }
  return { op, paddler, collection, where: filters, orderBy, limit, cursor };
}

function jsonObject(value: unknown): Record<string, unknown> | undefined {
  if (value === null || typeof value !== 'object' || Array.isArray(value)) return;
  try {
    if (JSON.stringify(value).length > MAX_WRITE_JSON) return;
  } catch {
    return;
  }
  return value as Record<string, unknown>;
}

// Writes only ever target the dashboard paddler's own collections, so a
// frame-supplied paddler is refused rather than ignored.
function collectionWrite(message: Record<string, unknown>): DashboardCollectionWrite | undefined {
  const { op, paddler, collection, id, data, merge, ifRevision } = message;
  if (paddler !== undefined || !validString(collection) || !collection) return;
  if (ifRevision !== undefined && (typeof ifRevision !== 'number' || !Number.isSafeInteger(ifRevision) || ifRevision < 0)) return;
  const guard = ifRevision === undefined ? {} : { ifRevision };
  if (op === 'put') {
    const doc = jsonObject(data);
    if (!doc || (id !== undefined && (!validString(id) || !id))) return;
    return { op, collection, ...(id === undefined ? {} : { id }), data: doc, ...guard };
  }
  if (!validString(id) || !id) return;
  if (op === 'delete') return { op, collection, id, ...guard };
  const fields = op === 'patch' ? jsonObject(merge) : undefined;
  return fields && { op: 'patch', collection, id, merge: fields, ...guard };
}

function spawnRequest(message: Record<string, unknown>): DashboardSpawnInput | undefined {
  const { prompt, title, autoOpen } = message;
  if (typeof prompt !== 'string' || prompt.length > MAX_SPAWN_PROMPT_BYTES || !prompt.trim() || new TextEncoder().encode(prompt).length > MAX_SPAWN_PROMPT_BYTES) return;
  if (title !== undefined && (typeof title !== 'string' || title.length > MAX_SPAWN_TITLE * 2 || Array.from(title).length > MAX_SPAWN_TITLE)) return;
  if (autoOpen !== undefined && typeof autoOpen !== 'boolean') return;
  const name = (title ?? '').normalize('NFKD').replace(/\p{M}/gu, '').toLowerCase()
    .replace(/[^a-z0-9]+/g, '-').replace(/^-+/, '').slice(0, MAX_SESSION_NAME).replace(/-+$/, '');
  return { prompt, name, autoOpen: autoOpen === true };
}

// The daemon checks answers against the form; this only bounds their shape.
function attentionAnswers(value: unknown): AttentionAnswer[] | undefined {
  if (!Array.isArray(value) || value.length > MAX_ANSWERS) return;
  const answers: AttentionAnswer[] = [];
  for (const answer of value as unknown[]) {
    if (answer === null || typeof answer !== 'object') return;
    const { id, choices, text } = answer as Record<string, unknown>;
    if (!validString(id) || (text !== undefined && !validString(text))) return;
    if (choices !== undefined && (!Array.isArray(choices) || choices.length > MAX_ANSWERS || !choices.every(validString))) return;
    answers.push({ id, ...(choices === undefined ? {} : { choices }), ...(text === undefined ? {} : { text }) });
  }
  return answers;
}

// attachDashboardBridge answers the dashboard document in iframe, which was
// built by dashboardDocument with the same token and params.
export function attachDashboardBridge(iframe: HTMLIFrameElement, token: string, host: DashboardBridgeHost, params = ''): DashboardBridge {
  const controller = new AbortController();
  const { signal } = controller;
  const ports = new Set<MessagePort>();
  let watch: MessagePort | undefined;
  // The request waiting in one of Tandem's own dialogs, one at a time.
  let confirmPort: MessagePort | undefined;
  let listedAsks = false;
  let sentParams = params;
  const sendParams = () => {
    if (!watch || params === sentParams) return;
    sentParams = params;
    watch.postMessage({ tandem: PROTOCOL, type: 'params', params });
  };
  const dispose = () => {
    window.removeEventListener('message', onMessage);
    controller.abort();
    watch?.close();
    watch = undefined;
    confirmPort?.close();
    confirmPort = undefined;
    for (const port of ports) port.close();
    ports.clear();
  };
  const refuse = (port: MessagePort, error: string) => {
    port.postMessage({ tandem: PROTOCOL, error });
    port.close();
  };
  const settle = (port: MessagePort, message: { result: unknown } | { error: string }) => {
    if (signal.aborted) return;
    port.postMessage({ tandem: PROTOCOL, ...message });
    port.close();
  };
  // Replies once to the request a dialog was opened for.
  const confirmReply = (port: MessagePort) => (message: { result: unknown } | { error: string }) => {
    if (confirmPort !== port) return;
    confirmPort = undefined;
    settle(port, message);
  };
  const onMessage = (event: MessageEvent<unknown>) => {
    if (signal.aborted || !iframe.contentWindow || event.source !== iframe.contentWindow || event.origin !== 'null') return;
    if (event.data === null || typeof event.data !== 'object') return;
    const message = event.data as Record<string, unknown>;
    if (message.tandem !== PROTOCOL || message.token !== token) return;
    if (message.type === 'unloaded') {
      dispose();
      return;
    }
    if (event.ports.length !== 1 || !host.current()) return;
    const [port] = event.ports;
    if (message.op === 'watch') {
      watch?.close();
      watch = port;
      sendParams();
      return;
    }
    if (message.op === 'open_session') {
      if (!host.openSession) {
        refuse(port, 'Open this dashboard in Tandem to use in-app session links');
        return;
      }
      const { sessionId } = message;
      if (!validString(sessionId) || !sessionId || !host.openSession(sessionId)) {
        refuse(port, 'Invalid dashboard session link');
        return;
      }
      port.postMessage({ tandem: PROTOCOL, result: {} });
      port.close();
      return;
    }
    if (message.op === 'asks' || message.op === 'answer_attention' || message.op === 'respond_permission') {
      const { asks } = host;
      if (!asks) {
        refuse(port, 'Open this dashboard in Tandem to answer requests');
        return;
      }
      if (message.op === 'asks') {
        listedAsks = true;
        settle(port, { result: { asks: asks.list() } });
        return;
      }
      const { id, version } = message;
      if (!validString(id) || !id) {
        refuse(port, 'Invalid dashboard answer');
        return;
      }
      if (message.op === 'respond_permission') {
        // The page only names the request; the user decides in Tandem's dialog.
        const error = confirmPort ? CONFIRMING : asks.confirmPermission(id, confirmReply(port));
        if (error) refuse(port, error);
        else confirmPort = port;
        return;
      }
      const answers = attentionAnswers(message.answers);
      if (!answers || typeof version !== 'number') {
        refuse(port, 'Invalid dashboard answer');
        return;
      }
      if (ports.size >= MAX_IN_FLIGHT) {
        refuse(port, BUSY);
        return;
      }
      ports.add(port);
      void asks.answer(id, version, answers).then(
        () => settle(port, { result: {} }),
        (error: Error) => settle(port, { error: error.message }),
      ).finally(() => ports.delete(port));
      return;
    }
    if (message.op === 'spawn') {
      if (!host.spawn) {
        refuse(port, 'This dashboard cannot start sessions here; open it in Tandem');
        return;
      }
      // Nothing starts without the user confirming in Tandem's own dialog.
      const request = spawnRequest(message);
      if (request && !confirmPort && host.spawn(request, confirmReply(port), signal)) {
        confirmPort = port;
        return;
      }
      refuse(port, request ? CONFIRMING : 'Invalid dashboard session request');
      return;
    }
    const write = message.op === 'put' || message.op === 'patch' || message.op === 'delete';
    const busy = ports.size >= MAX_IN_FLIGHT;
    const request = busy ? undefined : write ? collectionWrite(message) : collectionRead(message);
    if (!request) {
      refuse(port, busy ? BUSY : write ? 'Invalid dashboard write' : 'Invalid dashboard read');
      return;
    }
    const version = host.version();
    ports.add(port);
    if (write) {
      // The write's own change notification bumps the version, so its result
      // is final rather than subject to the stale-read check.
      void host.write(request as DashboardCollectionWrite, signal).then(
        (result) => { if (!signal.aborted) port.postMessage({ tandem: PROTOCOL, result }); },
        (error: Error) => { if (!signal.aborted) port.postMessage({ tandem: PROTOCOL, error: error.message }); },
      ).finally(() => { if (ports.delete(port)) port.close(); });
      return;
    }
    // Reply on the transferred channel, never to the WindowProxy: a new
    // opaque document may occupy the same iframe by the time this resolves.
    void host.read(request as DashboardCollectionRead, signal).then(
      (result) => {
        if (signal.aborted || !host.current()) return;
        if (version !== host.version()) {
          port.postMessage({ tandem: PROTOCOL, error: 'Dashboard data changed; retry the read' });
        } else {
          port.postMessage({ tandem: PROTOCOL, result });
        }
      },
      (error: Error) => {
        if (!signal.aborted && host.current()) port.postMessage({ tandem: PROTOCOL, error: error.message });
      },
    ).finally(() => { if (ports.delete(port)) port.close(); });
  };
  window.addEventListener('message', onMessage);
  return {
    changed: () => { if (host.current()) watch?.postMessage({ tandem: PROTOCOL, type: 'changed' }); },
    asksChanged: () => { if (listedAsks && host.current()) watch?.postMessage({ tandem: PROTOCOL, type: 'asks' }); },
    setParams: (next) => {
      params = next;
      sendParams();
    },
    dispose,
  };
}
