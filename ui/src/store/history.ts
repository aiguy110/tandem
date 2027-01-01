import type { HostCatalog, HostSearchResult, HostSession } from '../resume';
import type { FederationHost, ResumeCatalog, SessionSearchResult } from '../wire';
import { type StoreContext, type MessageHandlers, type AckResult, LOCAL_HOST_ID, isLocalHost } from './shared';

// A session search's results so far, across hosts.
export interface SessionSearchProgress {
  results: HostSearchResult[];
  // Names of hosts yet to answer in full.
  pendingHosts: string[];
  failures: { host: string; error: string }[];
}

function catalogForHost(catalog: ResumeCatalog, hostId: string, hosts: FederationHost[]): HostCatalog {
  const host = hosts.find((entry) => entry.id === hostId);
  return {
    ...catalog,
    sessions: catalog.sessions.map((session) => isLocalHost(hostId)
      ? session
      : { ...session, hostId, hostName: host?.name ?? hostId }),
  };
}

function combinedCatalog(catalogs: Record<string, HostCatalog>): HostCatalog | null {
  const values = Object.values(catalogs);
  if (!values.length) return null;
  return {
    sessions: values.flatMap((catalog) => catalog.sessions),
    adapters: values.flatMap((catalog) => catalog.adapters),
  };
}

export interface HistoryStore {
  // Resume palette: the resumable-session catalog (null until first fetched) and
  // a loading flag while the daemon probes sessions for external sessions.
  resumeCatalog: HostCatalog | null;
  resumeCatalogByHost: Record<string, HostCatalog>;
  resumePendingHostIds: Record<string, boolean>;
  resumeLoading: boolean;
  // What the Resume palette searches for when it opens.
  resumeQuery: string;
  // Bumped by each history_updated broadcast so an open Resume palette can
  // re-list the host whose history index changed.
  historyUpdate: { revision: number; hostId: string };
  openResume: (query: string) => void;
  refreshSessions: (hostId?: string) => void;
  // Re-lists one host's catalog in place: rows stay visible while it loads.
  reloadSessions: (hostId: string) => void;
  // Searches one host or all connected ones. onUpdate receives the growing
  // results as hosts answer; the promise resolves with the final ones, or
  // never once signal aborts the search.
  searchSessions: (query: string, hostId?: string, options?: { signal?: AbortSignal; onUpdate?: (progress: SessionSearchProgress) => void }) => Promise<SessionSearchProgress>;
  resumeSession: (s: HostSession) => Promise<AckResult>;
}

export function createHistoryStore({ get, set, send, nextCorr, pendingAcks }: StoreContext) {
  const pendingSessionSearches = new Map<string, { resolve: (reply: { results: SessionSearchResult[]; semanticPending: boolean }) => void; reject: (error: Error) => void }>();

  const messages = {
    sessions(msg) {
      set((st) => {
        const hostId = msg.hostId ?? LOCAL_HOST_ID;
        const tagged = catalogForHost(msg.catalog, hostId, st.hosts);
        const resumeCatalogByHost = { ...st.resumeCatalogByHost, [hostId]: tagged };
        const resumePendingHostIds = { ...st.resumePendingHostIds };
        delete resumePendingHostIds[hostId];
        return {
          resumeCatalogByHost,
          resumeCatalog: combinedCatalog(resumeCatalogByHost),
          resumePendingHostIds,
          resumeLoading: Object.keys(resumePendingHostIds).length > 0,
        };
      });
    },
    history_updated(msg) {
      set((st) => ({ historyUpdate: { revision: st.historyUpdate.revision + 1, hostId: msg.hostId ?? LOCAL_HOST_ID } }));
    },
    session_search(msg) {
      const pending = msg.corrId ? pendingSessionSearches.get(msg.corrId) : undefined;
      if (pending && msg.corrId) {
        pendingSessionSearches.delete(msg.corrId);
        if (msg.error) pending.reject(new Error(msg.error));
        else pending.resolve({ results: msg.results ?? [], semanticPending: !!msg.semanticPending });
      }
    },
  } satisfies MessageHandlers;

  const state: HistoryStore = {
    resumeCatalog: null,
    resumeCatalogByHost: {},
    resumePendingHostIds: {},
    resumeLoading: false,
    resumeQuery: '',
    historyUpdate: { revision: 0, hostId: LOCAL_HOST_ID },
    openResume: (query) => {
      get().setModal('resume');
      set({ resumeQuery: query });
    },
    refreshSessions: (hostId) => {
      const targets = get().hosts.filter((host) => (hostId ? host.id === hostId : host.local || host.status === 'connected' || host.status === 'accepted'));
      set({
        resumeLoading: targets.length > 0,
        resumeCatalogByHost: {},
        resumeCatalog: null,
        resumePendingHostIds: Object.fromEntries(targets.map((host) => [host.id, true])),
      });
      for (const host of targets) send(isLocalHost(host.id) ? { t: 'list_sessions' } : { t: 'list_sessions', hostId: host.id });
    },
    reloadSessions: (hostId) => send(isLocalHost(hostId) ? { t: 'list_sessions' } : { t: 'list_sessions', hostId }),
    searchSessions: (query, hostId, { signal, onUpdate } = {}) => {
      const targets = get().hosts.filter((host) => (hostId ? host.id === hostId : host.local || host.status === 'connected' || host.status === 'accepted'));
      const results = new Map<string, HostSearchResult[]>();
      const pending = new Map(targets.map((host) => [host.id, host.name ?? host.id]));
      const failures: SessionSearchProgress['failures'] = [];
      const progress = (): SessionSearchProgress => ({
        results: targets.flatMap((host) => results.get(host.id) ?? []),
        pendingHosts: [...pending.values()],
        failures: [...failures],
      });
      // Not crypto.randomUUID: it is missing on plain-HTTP origins.
      const searchId = `${Date.now().toString(36)}-${Math.random().toString(36).slice(2)}`;
      const inFlight = new Map<string, string>(); // host ID → corrId
      const request = (host: FederationHost, textOnly: boolean) => new Promise<boolean>((resolve, reject) => {
        const corrId = nextCorr();
        const remote = isLocalHost(host.id) ? {} : { hostId: host.id };
        inFlight.set(host.id, corrId);
        pendingSessionSearches.set(corrId, {
          resolve: (reply) => {
            inFlight.delete(host.id);
            results.set(host.id, isLocalHost(host.id) ? reply.results : reply.results.map((result) => ({
              ...result,
              session: { ...result.session, hostId: host.id, hostName: host.name ?? host.id },
            })));
            resolve(reply.semanticPending);
          },
          reject: (error) => {
            inFlight.delete(host.id);
            reject(error);
          },
        });
        send({ t: 'search_sessions', query, limit: 30, maxHitsPerSession: 3, ...(textOnly ? { textOnly } : {}), searchId, ...remote, corrId });
      });
      const searchHost = async (host: FederationHost) => {
        try {
          // Text matches come first, since matching by meaning can wait on a
          // model. An older host ignores textOnly and answers in full at once.
          if (await request(host, true)) {
            onUpdate?.(progress());
            if (signal?.aborted) return;
            await request(host, false);
          }
        } catch (cause) {
          const error = cause instanceof Error ? cause.message : String(cause);
          console.warn('session search failed', { hostId: host.id, error });
          // A failed second pass still leaves the text matches.
          if (!results.has(host.id)) failures.push({ host: host.name ?? host.id, error });
        }
        pending.delete(host.id);
        onUpdate?.(progress());
      };
      return new Promise((resolve) => {
        signal?.addEventListener('abort', () => {
          for (const [host, corrId] of inFlight) {
            pendingSessionSearches.delete(corrId);
            send({ t: 'cancel_search', searchId, ...(isLocalHost(host) ? {} : { hostId: host }), corrId: nextCorr() });
          }
          inFlight.clear();
        }, { once: true });
        void Promise.all(targets.map(searchHost)).then(() => {
          if (!signal?.aborted) resolve(progress());
        });
      });
    },
    resumeSession: (session) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, (r) => {
          if (r.sessionId && !r.error) {
            get().refreshAgents();
            set({ focusedId: r.sessionId, modal: 'none', pane: 'chat' });
          }
          resolve(r);
        });
        send({
          t: 'resume_session',
          // A Tandem row has two paddlers: its durable Tandem ID and the
          // upstream agent's opaque session ID.  Use the durable ID when it
          // is available so the daemon can recover its saved workspace even
          // if the upstream ID is no longer discoverable.
          externalSessionId: session.source === 'tandem' && session.agentId
            ? session.agentId
            : session.sessionId,
          source: session.source,
          agent: session.agent,
          cwd: session.cwd || undefined,
          ...(isLocalHost(session.hostId) ? {} : { hostId: session.hostId }),
          corrId,
        });
      }),
  };

  return {
    state,
    messages,
    fallback: [pendingSessionSearches],
  };
}
