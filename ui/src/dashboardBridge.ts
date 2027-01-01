// The parent side of the `dashboard/v1` bridge (docs/artifacts.md, "Dashboards"),
// shared by the Tandem UI and the Telegram dashboard page (dashboardHost.ts).
// Keep it free of UI imports: the Telegram page must stay small.

import { artifactDocument } from './artifactDocument';

const PROTOCOL = 'dashboard/v1';
const MAX_IN_FLIGHT = 8;
const MAX_WATCHES = 8;
const BUSY = 'Too many dashboard requests in progress';
export const CONFIRMING = 'Another request is awaiting confirmation';
// Mirrors the daemon's 64 KB document limit (internal/orchestration); the
// daemon enforces it on the stored document.
const MAX_WRITE_JSON = 64 << 10;
// Mirrors the daemon's dashboard_spawn limits (internal/wsserver/dashboard.go).
export const MAX_SPAWN_PROMPT_BYTES = 32 << 10;
const MAX_SPAWN_TITLE = 200;
export const MAX_SESSION_NAME = 80;

// What a dashboard may ask of its collections, as validated below. Each goes
// out as part of a dashboard_read or dashboard_write command.
export type DashboardCollectionRead = { paddler?: string } & (
  | { op: 'list' }
  | { op: 'get'; collection: string; id: string }
  | { op: 'query'; collection: string; where?: Record<string, unknown>; orderBy?: string; limit?: number; cursor?: string }
);

export type DashboardCollectionWrite = { collection: string; ifRevision?: number } & (
  | { op: 'put'; id?: string; data: Record<string, unknown> }
  | { op: 'patch'; id: string; merge: Record<string, unknown> }
  | { op: 'delete'; id: string }
);

export interface DashboardSpawnInput {
  prompt: string;
  name: string;
  autoOpen: boolean;
}

export type DashboardReply<T> = (message: { result: T } | { error: string }) => void;
export type DashboardSpawnReply = DashboardReply<{ sessionId: string; ref: string }>;

// An open request_attention card, tool permission or form on the dashboard's host.
export interface DashboardAsk {
  id: string;
  kind: 'attention' | 'permission' | 'form';
  // Changes with the content.
  version: number;
  sessionId: string;
  sessionName: string;
  title: string;
  message?: string;
  raisedAt: number;
}

export interface DashboardAsks {
  list(): DashboardAsk[];
  // Sessions with a finished turn the user has not read, answered or dismissed.
  openTurns(): string[];
  // Shows Tandem's own dialog for a permission or form. Returns why it can't.
  confirm(id: string, kind: 'permission' | 'form', reply: DashboardReply<object>): string | undefined;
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
  // Tells a watching dashboard that has listed asks to list them again. Both
  // do nothing while the dashboard is hidden: repeat them when it is back.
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

// attachDashboardBridge answers the dashboard document in iframe, which was
// built by dashboardDocument with the same token and params.
export function attachDashboardBridge(iframe: HTMLIFrameElement, token: string, host: DashboardBridgeHost, params = ''): DashboardBridge {
  const controller = new AbortController();
  const { signal } = controller;
  const ports = new Set<MessagePort>();
  // Each with the params it has. Separate parts of one page may each watch.
  const watches = new Map<MessagePort, string>();
  // The request waiting in one of Tandem's own dialogs, one at a time.
  let confirmPort: MessagePort | undefined;
  let listedAsks = false;
  const initialParams = params;
  const sendParams = () => {
    for (const [watch, sent] of watches) {
      if (params === sent) continue;
      watches.set(watch, params);
      watch.postMessage({ tandem: PROTOCOL, type: 'params', params });
    }
  };
  const notify = (type: 'changed' | 'asks') => {
    if (!host.current()) return;
    for (const watch of watches.keys()) watch.postMessage({ tandem: PROTOCOL, type });
  };
  const dispose = () => {
    window.removeEventListener('message', onMessage);
    controller.abort();
    for (const watch of watches.keys()) watch.close();
    watches.clear();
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
      if (watches.size >= MAX_WATCHES) {
        const [oldest] = watches.keys();
        oldest.close();
        watches.delete(oldest);
      }
      watches.set(port, initialParams);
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
    if (message.op === 'asks' || message.op === 'respond_permission' || message.op === 'respond_form') {
      const { asks } = host;
      if (!asks) {
        refuse(port, 'Open this dashboard in Tandem to answer requests');
        return;
      }
      if (message.op === 'asks') {
        listedAsks = true;
        settle(port, { result: { asks: asks.list(), openTurns: asks.openTurns() } });
        return;
      }
      const { id } = message;
      if (!validString(id) || !id) {
        refuse(port, 'Invalid dashboard answer');
        return;
      }
      // The page only names the request; the user answers in Tandem's dialog.
      const error = confirmPort ? CONFIRMING : asks.confirm(id, message.op === 'respond_form' ? 'form' : 'permission', confirmReply(port));
      if (error) refuse(port, error);
      else confirmPort = port;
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
    changed: () => notify('changed'),
    asksChanged: () => { if (listedAsks) notify('asks'); },
    setParams: (next) => {
      params = next;
      sendParams();
    },
    dispose,
  };
}
