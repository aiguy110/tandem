import type { AgentCatalog, AgentDistributions, McpServerStatus } from '../wire';
import { type StoreContext, type MessageHandlers, LOCAL_HOST_ID, isLocalHost } from './shared';

export interface AdapterStore {
  agentCatalog: AgentCatalog | null;
  agentCatalogByHost: Record<string, AgentCatalog | null>;
  adaptersHostId: string | null;
  // HTTP MCP servers' sign-in states; null until first listed.
  mcpServers: McpServerStatus[] | null;
  // Opens the ACP adapter manager scoped to a host (omitted/local = this host).
  openAdapters: (hostId?: string) => void;
  refreshAgentCatalog: (hostId: string) => void;
  listAgentDistributions: (hostId?: string) => Promise<AgentDistributions>;
  installAgentDistribution: (agent: string, version: string, hostId?: string) => Promise<void>;
  setAcpForkRebaseProfile: (profile: string, hostId?: string) => Promise<void>;
  listMcpServers: () => Promise<McpServerStatus[]>;
  // Must be called from the click handler: it opens the sign-in tab before
  // the daemon round trip so popup blockers allow it.
  authorizeMcpServer: (key: string) => Promise<void>;
  signOutMcpServer: (key: string) => Promise<void>;
  recheckMcpServer: (key: string) => Promise<void>;
}

export function createAdaptersStore({ get, set, send, nextCorr, pendingAcks }: StoreContext) {
  const pendingAgentDistributions = new Map<string, { resolve: (result: AgentDistributions) => void; reject: (error: Error) => void }>();
  const pendingMcpServers = new Map<string, { resolve: (servers: McpServerStatus[]) => void; reject: (error: Error) => void }>();
  const pendingMcpAuth = new Map<string, { resolve: (url: string) => void; reject: (error: Error) => void }>();

  const messages = {
    agent_catalog(msg) {
      set((st) => {
        const hostId = msg.hostId ?? LOCAL_HOST_ID;
        return {
          agentCatalog: isLocalHost(hostId) ? msg.catalog : st.agentCatalog,
          agentCatalogByHost: { ...st.agentCatalogByHost, [hostId]: msg.catalog },
        };
      });
    },
    mcp_servers(msg) {
      const pending = msg.corrId ? pendingMcpServers.get(msg.corrId) : undefined;
      if (msg.corrId) pendingMcpServers.delete(msg.corrId);
      if (msg.servers) set({ mcpServers: msg.servers });
      if (pending) {
        if (msg.error) pending.reject(new Error(msg.error));
        else pending.resolve(msg.servers ?? []);
      }
    },
    mcp_auth_url(msg) {
      const pending = msg.corrId ? pendingMcpAuth.get(msg.corrId) : undefined;
      if (!pending || !msg.corrId) return;
      pendingMcpAuth.delete(msg.corrId);
      if (msg.error || !msg.url) pending.reject(new Error(msg.error ?? 'no authorization URL'));
      else pending.resolve(msg.url);
    },
    agent_distributions(msg) {
      const pending = msg.corrId ? pendingAgentDistributions.get(msg.corrId) : undefined;
      if (pending && msg.corrId) {
        pendingAgentDistributions.delete(msg.corrId);
        if (msg.error) pending.reject(new Error(msg.error));
        else pending.resolve({ adapters: msg.adapters ?? [], rebaseProfile: msg.rebaseProfile });
      }
    },
  } satisfies MessageHandlers;

  const state: AdapterStore = {
    agentCatalog: null,
    agentCatalogByHost: {},
    adaptersHostId: null,
    mcpServers: null,
    openAdapters: (hostId) => {
      get().refreshHosts();
      set({ modal: 'adapters', adaptersHostId: isLocalHost(hostId) ? null : hostId! });
    },
    refreshAgentCatalog: (hostId) => send(isLocalHost(hostId) ? { t: 'list_agent_catalog' } : { t: 'list_agent_catalog', hostId }),
    listAgentDistributions: (hostId) => new Promise<AgentDistributions>((resolve,reject) => {
      const corrId=nextCorr(); pendingAgentDistributions.set(corrId,{resolve,reject});
      send(isLocalHost(hostId) ? {t:'list_agent_distributions',corrId} : {t:'list_agent_distributions',hostId,corrId});
    }),
    installAgentDistribution: (agent,version,hostId) => new Promise<void>((resolve,reject) => {
      const corrId=nextCorr();pendingAcks.set(corrId,(result)=>result.error?reject(new Error(result.error)):resolve());
      send(isLocalHost(hostId) ? {t:'install_agent_distribution',agent,version,corrId} : {t:'install_agent_distribution',agent,version,hostId,corrId});
    }),
    setAcpForkRebaseProfile: (profile, hostId) => new Promise<void>((resolve, reject) => {
      const corrId = nextCorr();
      pendingAcks.set(corrId, (result) => (result.error ? reject(new Error(result.error)) : resolve()));
      send(isLocalHost(hostId) ? { t: 'set_acp_fork_rebase_profile', profile, corrId } : { t: 'set_acp_fork_rebase_profile', profile, hostId, corrId });
    }),
    listMcpServers: () => new Promise<McpServerStatus[]>((resolve, reject) => {
      const corrId = nextCorr();
      pendingMcpServers.set(corrId, { resolve, reject });
      send({ t: 'list_mcp_servers', corrId });
    }),
    authorizeMcpServer: (key) => {
      // The sign-in URL needs a daemon round trip (OAuth discovery, client
      // registration). Opening the tab first, inside the user's click, keeps
      // popup blockers from swallowing it; it is pointed at the URL once known.
      const tab = window.open('', '_blank');
      if (!tab) return Promise.reject(new Error('The browser blocked the sign-in tab. Allow pop-ups for Tandem and try again.'));
      // The tab hosts a third-party sign-in page; cut its handle back to Tandem.
      tab.opener = null;
      tab.document.title = 'Signing in…';
      tab.document.body.textContent = 'Contacting the MCP server…';
      return new Promise<void>((resolve, reject) => {
        const corrId = nextCorr();
        pendingMcpAuth.set(corrId, {
          resolve: (url) => {
            tab.location.href = url;
            resolve();
          },
          reject: (error) => {
            tab.close();
            reject(error);
          },
        });
        send({ t: 'begin_mcp_auth', id: key, origin: window.location.origin, corrId });
      });
    },
    signOutMcpServer: (key) => new Promise<void>((resolve, reject) => {
      const corrId = nextCorr();
      pendingAcks.set(corrId, (result) => (result.error ? reject(new Error(result.error)) : resolve()));
      send({ t: 'sign_out_mcp_server', id: key, corrId });
    }),
    recheckMcpServer: (key) => new Promise<void>((resolve, reject) => {
      const corrId = nextCorr();
      pendingAcks.set(corrId, (result) => (result.error ? reject(new Error(result.error)) : resolve()));
      send({ t: 'recheck_mcp_server', id: key, corrId });
    }),
  };

  return {
    state,
    messages,
    fallback: [pendingAgentDistributions, pendingMcpServers, pendingMcpAuth],
  };
}
