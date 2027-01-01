import { loadSpawnCache, saveSpawnCache, type DirsStatus, type HostProfiles } from '../spawnCache';
import type {
  ClosePreview,
  CleanupDiskUsage,
  CleanupReport,
  GitRefInfo,
  Profile,
  NewRepoSessionTargets,
  RepoInfo,
  SpawnOptions,
  WorkspaceDiff,
  WorkspaceEntry,
} from '../wire';
import { type StoreContext, type MessageHandlers, type AckMessage, type AckResult, LOCAL_HOST_ID, isLocalHost } from './shared';

export interface WorkspaceStore {
  dirs: RepoInfo[];
  dirsByHost: Record<string, RepoInfo[]>;
  // Whether each host's repo list is known, being scanned, or failed, so the
  // spawn palette never presents "not scanned yet" as "no repos".
  dirsStatusByHost: Record<string, DirsStatus>;
  dirsErrorByHost: Record<string, string>;
  // Every profile plus each project's recency, per host, kept current by
  // daemon broadcasts so the palette renders recent profiles immediately.
  profilesByHost: Record<string, HostProfiles>;
  refreshHostDirs: (hostId: string) => void;
  refreshProfiles: (hostId: string) => void;
  getSpawnOptions: (agent: string, cwd: string, harness?: string, hostId?: string) => Promise<SpawnOptions>;
  listGitRefs: (repo: string, hostId?: string) => Promise<GitRefInfo[]>;
  listWorkspaceEntries: (sessionId: string, path: string) => Promise<WorkspaceEntry[]>;
  listPaddlerEntries: (hostId: string, slug: string, path: string) => Promise<WorkspaceEntry[]>;
  listProfiles: (project?: string, hostId?: string) => Promise<{ profiles: Profile[]; recent: string[] }>;
  // What `@new-repo-session:` references may name on a host (hostId omitted: this daemon).
  listNewRepoSessionTargets: (hostId?: string) => Promise<NewRepoSessionTargets>;
  renameProfile: (id: string, name: string, project?: string) => Promise<{ profiles: Profile[]; recent: string[] }>;
  deleteProfile: (id: string, project?: string) => Promise<{ profiles: Profile[]; recent: string[] }>;
  // Drops a profile from one repo's recency list; the profile itself survives.
  forgetProfile: (id: string, project: string, hostId?: string) => Promise<{ profiles: Profile[]; recent: string[] }>;
  getClosePreview: (sessionId: string) => Promise<ClosePreview>;
  getDiff: (sessionId: string) => Promise<WorkspaceDiff>;
  closeAgent: (sessionId: string, force?: boolean, deleteWorktree?: boolean, deinitSubmodules?: boolean) => Promise<AckResult>;
  // Stale sessions and worktrees on one host (docs/orchestration.md, cleanup).
  listCleanup: (idleHours: number, hostId?: string) => Promise<CleanupReport>;
  cleanupDiskUsage: (path: string, hostId?: string) => Promise<CleanupDiskUsage>;
  // acceptLoss must be the item's current git.lossDigest when deleting would lose work.
  cleanupAction: (action: 'archive' | 'delete', target: { sessionId?: string; path?: string }, acceptLoss?: string, hostId?: string) => Promise<AckResult>;
}

export function createWorkspaceStore({ get, set, send, nextCorr, pendingAcks }: StoreContext) {
  const pendingSpawnOptions = new Map<string, { resolve: (options: SpawnOptions) => void; reject: (error: Error) => void }>();
  const pendingGitRefs = new Map<string, { resolve: (refs: GitRefInfo[]) => void; reject: (error: Error) => void }>();
  const pendingWorkspaceEntries = new Map<string, { resolve: (entries: WorkspaceEntry[]) => void; reject: (error: Error) => void }>();
  const pendingClosePreviews = new Map<string, { resolve: (preview: ClosePreview) => void; reject: (error: Error) => void }>();
  const pendingDiffs = new Map<string, { resolve: (diff: WorkspaceDiff) => void; reject: (error: Error) => void }>();
  const pendingCleanupLists = new Map<string, { resolve: (report: CleanupReport) => void; reject: (error: Error) => void }>();
  const pendingCleanupDiskUsage = new Map<string, { resolve: (usage: CleanupDiskUsage) => void; reject: (error: Error) => void }>();

  // list_dirs / batch list_profiles requests in flight, by corrId → host.
  const pendingDirs = new Map<string, string>();
  const pendingAllProfiles = new Map<string, string>();
  // A 'refreshing' list whose confirming broadcast never arrives (dropped relay
  // event, failed rescan) stops claiming to refresh after this long.
  const DIRS_REFRESH_GIVE_UP_MS = 60_000;
  const dirsRefreshTimers = new Map<string, ReturnType<typeof setTimeout>>();
  const pendingProfiles = new Map<string, { resolve: (r: { profiles: Profile[]; recent: string[] }) => void; reject: (error: Error) => void }>();
  const pendingNewRepoSessionTargets = new Map<string, { resolve: (targets: NewRepoSessionTargets) => void; reject: (error: Error) => void }>();

  const spawnCache = loadSpawnCache();

  const messages = {
    dirs(msg) {
      const requested = msg.corrId ? pendingDirs.get(msg.corrId) : undefined;
      if (msg.corrId) pendingDirs.delete(msg.corrId);
      // A forwarded reply carries the remote hostId; a local one carries
      // none, so fall back to the host this corrId was sent for.
      const hostId = msg.hostId ?? requested ?? LOCAL_HOST_ID;
      clearTimeout(dirsRefreshTimers.get(hostId));
      dirsRefreshTimers.delete(hostId);
      if (msg.refreshing) {
        dirsRefreshTimers.set(hostId, setTimeout(() => {
          dirsRefreshTimers.delete(hostId);
          set((st) => (st.dirsStatusByHost[hostId] === 'refreshing'
            ? { dirsStatusByHost: { ...st.dirsStatusByHost, [hostId]: 'ready' } }
            : st));
        }, DIRS_REFRESH_GIVE_UP_MS));
      }
      set((st) => {
        const dirsByHost = { ...st.dirsByHost, [hostId]: msg.dirs };
        saveSpawnCache(dirsByHost, st.profilesByHost);
        const dirsErrorByHost = { ...st.dirsErrorByHost };
        delete dirsErrorByHost[hostId];
        return {
          dirs: isLocalHost(hostId) ? msg.dirs : st.dirs,
          dirsByHost,
          dirsStatusByHost: { ...st.dirsStatusByHost, [hostId]: msg.refreshing ? 'refreshing' : 'ready' },
          dirsErrorByHost,
        };
      });
    },
    git_refs(msg) {
      const pending = msg.corrId ? pendingGitRefs.get(msg.corrId) : undefined;
      if (pending && msg.corrId) {
        pendingGitRefs.delete(msg.corrId);
        if (msg.error || !msg.refs) pending.reject(new Error(msg.error ?? 'Git refs unavailable'));
        else pending.resolve(msg.refs);
      }
    },
    workspace_entries(msg) {
      const pending = msg.corrId ? pendingWorkspaceEntries.get(msg.corrId) : undefined;
      if (pending && msg.corrId) {
        pendingWorkspaceEntries.delete(msg.corrId);
        if (msg.error || !msg.entries) pending.reject(new Error(msg.error ?? 'Workspace entries unavailable'));
        else pending.resolve(msg.entries);
      }
    },
    spawn_options(msg) {
      const pending = msg.corrId ? pendingSpawnOptions.get(msg.corrId) : undefined;
      if (pending) {
        pendingSpawnOptions.delete(msg.corrId!);
        if (msg.error || !msg.options) pending.reject(new Error(msg.error ?? 'ACP server returned no spawn options'));
        else pending.resolve(msg.options);
      }
    },
    new_repo_session_targets(msg) {
      const pending = msg.corrId ? pendingNewRepoSessionTargets.get(msg.corrId) : undefined;
      if (!pending || !msg.corrId) return;
      pendingNewRepoSessionTargets.delete(msg.corrId);
      if (msg.error || !msg.repos || !msg.profiles) pending.reject(new Error(msg.error ?? 'new-repo-session targets unavailable'));
      else pending.resolve({ repos: msg.repos, profiles: msg.profiles, recentByProject: msg.recentByProject ?? {} });
    },
    profiles(msg) {
      const requestedAll = msg.corrId ? pendingAllProfiles.get(msg.corrId) : undefined;
      if (msg.corrId) pendingAllProfiles.delete(msg.corrId);
      const hostId = msg.hostId ?? requestedAll ?? LOCAL_HOST_ID;
      const pending = msg.corrId ? pendingProfiles.get(msg.corrId) : undefined;
      if (pending && msg.corrId) {
        pendingProfiles.delete(msg.corrId);
        if (msg.error || !msg.profiles) pending.reject(new Error(msg.error ?? 'profiles unavailable'));
        else pending.resolve({ profiles: msg.profiles, recent: msg.recent ?? [] });
      }
      if (msg.error || !msg.profiles) return;
      const profiles = msg.profiles;
      let next: HostProfiles | undefined;
      if (msg.recentByProject) {
        // A batch snapshot: a reply to refreshProfiles or a daemon broadcast
        // after a spawn or profile edit (relayed with hostId by a parent).
        next = { profiles, recentByProject: msg.recentByProject };
      } else if (requestedAll !== undefined) {
        // An older daemon ignored `all`; the palette asks per repo instead.
        next = { profiles, recentByProject: get().profilesByHost[hostId]?.recentByProject ?? {}, legacy: true };
      } else if (pending && msg.project) {
        // A per-project reply (forget/rename/delete) patches that project.
        const current = get().profilesByHost[hostId];
        if (current) next = { ...current, profiles, recentByProject: { ...current.recentByProject, [msg.project]: msg.recent ?? [] } };
      }
      if (next) {
        const entry = next;
        set((st) => {
          const profilesByHost = { ...st.profilesByHost, [hostId]: entry };
          saveSpawnCache(st.dirsByHost, profilesByHost);
          return { profilesByHost };
        });
      }
    },
    close_preview(msg) {
      const pending = msg.corrId ? pendingClosePreviews.get(msg.corrId) : undefined;
      if (pending && msg.corrId) {
        pendingClosePreviews.delete(msg.corrId);
        if (msg.error || !msg.preview) pending.reject(new Error(msg.error || 'close preview unavailable'));
        else pending.resolve(msg.preview);
      }
    },
    cleanup_list(msg) {
      const pending = msg.corrId ? pendingCleanupLists.get(msg.corrId) : undefined;
      if (pending && msg.corrId) {
        pendingCleanupLists.delete(msg.corrId);
        if (msg.error || !msg.report) pending.reject(new Error(msg.error || 'cleanup list unavailable'));
        // Daemons up to v0.51.5 encode an empty report's items as null.
        else pending.resolve({ ...msg.report, items: msg.report.items ?? [] });
      }
    },
    cleanup_disk_usage(msg) {
      const pending = msg.corrId ? pendingCleanupDiskUsage.get(msg.corrId) : undefined;
      if (pending && msg.corrId) {
        pendingCleanupDiskUsage.delete(msg.corrId);
        if (msg.error || !msg.usage) pending.reject(new Error(msg.error || 'disk usage unavailable'));
        else pending.resolve(msg.usage);
      }
    },
    diff(msg) {
      const pending = msg.corrId ? pendingDiffs.get(msg.corrId) : undefined;
      if (pending && msg.corrId) {
        pendingDiffs.delete(msg.corrId);
        if (msg.error || !msg.diff) pending.reject(new Error(msg.error || 'diff unavailable'));
        else pending.resolve(msg.diff);
      }
    },
  } satisfies MessageHandlers;

  function onRepoTargetsAck(msg: AckMessage): boolean {
    const repoTargetsPending = msg.corrId ? pendingNewRepoSessionTargets.get(msg.corrId) : undefined;
    if (repoTargetsPending && msg.corrId) {
      pendingNewRepoSessionTargets.delete(msg.corrId);
      repoTargetsPending.reject(new Error(msg.error ?? 'new-repo-session targets unavailable'));
      return true;
    }
    return false;
  }

  function onCleanupAck(msg: AckMessage): boolean {
    // An older host answers unknown cleanup requests with an error ack.
    const cleanupPending = msg.corrId ? (pendingCleanupLists.get(msg.corrId) ?? pendingCleanupDiskUsage.get(msg.corrId)) : undefined;
    if (cleanupPending && msg.corrId) {
      pendingCleanupLists.delete(msg.corrId);
      pendingCleanupDiskUsage.delete(msg.corrId);
      cleanupPending.reject(new Error(msg.error ?? 'cleanup unavailable'));
      return true;
    }
    return false;
  }

  function onDirectoryAck(msg: AckMessage): boolean {
    const dirsHost = msg.corrId ? pendingDirs.get(msg.corrId) : undefined;
    if (msg.corrId && dirsHost !== undefined) {
      pendingDirs.delete(msg.corrId);
      const error = msg.error ?? 'repository list unavailable';
      set((st) => ({
        dirsStatusByHost: { ...st.dirsStatusByHost, [dirsHost]: 'error' },
        dirsErrorByHost: { ...st.dirsErrorByHost, [dirsHost]: error },
      }));
      return true;
    }
    if (msg.corrId && pendingAllProfiles.has(msg.corrId)) {
      // An unreachable host: keep whatever profiles are cached.
      pendingAllProfiles.delete(msg.corrId);
      return true;
    }
    return false;
  }

  function disconnectRepoTargets(): void {
    for (const pending of pendingNewRepoSessionTargets.values()) pending.reject(new Error('Disconnected from Tandem'));
    pendingNewRepoSessionTargets.clear();
  }

  const state: WorkspaceStore = {
    dirs: spawnCache.dirsByHost[LOCAL_HOST_ID] ?? [],
    dirsByHost: spawnCache.dirsByHost,
    dirsStatusByHost: Object.fromEntries(Object.keys(spawnCache.dirsByHost).map((hostId) => [hostId, 'cached' as DirsStatus])),
    dirsErrorByHost: {},
    profilesByHost: spawnCache.profilesByHost,
    refreshHostDirs: (hostId) => {
      const corrId = nextCorr();
      pendingDirs.set(corrId, hostId);
      set((st) => {
        const status = st.dirsStatusByHost[hostId];
        // A shown list stays visible (marked refreshing) while the daemon answers.
        const next: DirsStatus = !st.dirsByHost[hostId] ? 'loading' : status === 'cached' || status === 'refreshing' ? status : 'ready';
        return { dirsStatusByHost: { ...st.dirsStatusByHost, [hostId]: next } };
      });
      send(isLocalHost(hostId) ? { t: 'list_dirs', corrId } : { t: 'list_dirs', hostId, corrId });
    },
    refreshProfiles: (hostId) => {
      const corrId = nextCorr();
      pendingAllProfiles.set(corrId, hostId);
      send(isLocalHost(hostId) ? { t: 'list_profiles', all: true, corrId } : { t: 'list_profiles', all: true, hostId, corrId });
    },
    getSpawnOptions: (agent, cwd, harness, hostId) =>
      new Promise<SpawnOptions>((resolve, reject) => {
        const corrId = nextCorr();
        pendingSpawnOptions.set(corrId, { resolve, reject });
        send(isLocalHost(hostId)
          ? { t: 'get_spawn_options', agent, harness, cwd, corrId }
          : { t: 'get_spawn_options', agent, harness, cwd, hostId, corrId });
      }),
    listGitRefs: (repo, hostId) =>
      new Promise<GitRefInfo[]>((resolve, reject) => {
        const corrId = nextCorr();
        pendingGitRefs.set(corrId, { resolve, reject });
        send(isLocalHost(hostId)
          ? { t: 'list_git_refs', repo, corrId }
          : { t: 'list_git_refs', repo, hostId, corrId });
      }),
    listWorkspaceEntries: (sessionId, path) =>
      new Promise<WorkspaceEntry[]>((resolve, reject) => {
        const corrId = nextCorr();
        pendingWorkspaceEntries.set(corrId, { resolve, reject });
        send({ t: 'list_workspace_entries', sessionId, path, corrId });
      }),
    listPaddlerEntries: (hostId, slug, path) =>
      new Promise<WorkspaceEntry[]>((resolve, reject) => {
        const corrId = nextCorr();
        pendingWorkspaceEntries.set(corrId, { resolve, reject });
        send(isLocalHost(hostId)
          ? { t: 'list_workspace_entries', paddler: slug, path, corrId }
          : { t: 'list_workspace_entries', paddler: slug, hostId, path, corrId });
      }),
    listProfiles: (project, hostId) =>
      new Promise<{ profiles: Profile[]; recent: string[] }>((resolve, reject) => {
        const corrId = nextCorr();
        pendingProfiles.set(corrId, { resolve, reject });
        send(isLocalHost(hostId) ? { t: 'list_profiles', project, corrId } : { t: 'list_profiles', project, hostId, corrId });
      }),
    listNewRepoSessionTargets: (hostId) =>
      new Promise<NewRepoSessionTargets>((resolve, reject) => {
        if (get().conn !== 'connected') {
          reject(new Error('Disconnected from Tandem'));
          return;
        }
        const corrId = nextCorr();
        pendingNewRepoSessionTargets.set(corrId, { resolve, reject });
        send(isLocalHost(hostId) ? { t: 'new_repo_session_targets', corrId } : { t: 'new_repo_session_targets', hostId, corrId });
      }),
    renameProfile: (id, name, project) =>
      new Promise<{ profiles: Profile[]; recent: string[] }>((resolve, reject) => {
        const corrId = nextCorr();
        pendingProfiles.set(corrId, { resolve, reject });
        send({ t: 'rename_profile', id, name, project, corrId });
      }),
    deleteProfile: (id, project) =>
      new Promise<{ profiles: Profile[]; recent: string[] }>((resolve, reject) => {
        const corrId = nextCorr();
        pendingProfiles.set(corrId, { resolve, reject });
        send({ t: 'delete_profile', id, project, corrId });
      }),
    forgetProfile: (id, project, hostId) =>
      new Promise<{ profiles: Profile[]; recent: string[] }>((resolve, reject) => {
        const corrId = nextCorr();
        pendingProfiles.set(corrId, { resolve, reject });
        send(isLocalHost(hostId) ? { t: 'forget_profile', id, project, corrId } : { t: 'forget_profile', id, project, hostId, corrId });
      }),
    getClosePreview: (sessionId) =>
      new Promise<ClosePreview>((resolve, reject) => {
        const corrId = nextCorr();
        pendingClosePreviews.set(corrId, { resolve, reject });
        send({ t: 'get_close_preview', sessionId, corrId });
      }),
    getDiff: (sessionId) =>
      new Promise<WorkspaceDiff>((resolve, reject) => {
        const corrId = nextCorr();
        pendingDiffs.set(corrId, { resolve, reject });
        send({ t: 'get_diff', sessionId, corrId });
      }),
    closeAgent: (sessionId, force, deleteWorktree, deinitSubmodules) =>
      new Promise<AckResult>((resolve) => {
        const corrId = nextCorr();
        pendingAcks.set(corrId, resolve);
        send({ t: 'close_agent', sessionId, force, deleteWorktree, deinitSubmodules, corrId });
      }),
    listCleanup: (idleHours, hostId) => new Promise<CleanupReport>((resolve, reject) => {
      const corrId = nextCorr();
      pendingCleanupLists.set(corrId, { resolve, reject });
      send(isLocalHost(hostId) ? { t: 'list_cleanup', idleHours, corrId } : { t: 'list_cleanup', idleHours, hostId, corrId });
    }),
    cleanupDiskUsage: (path, hostId) => new Promise<CleanupDiskUsage>((resolve, reject) => {
      const corrId = nextCorr();
      pendingCleanupDiskUsage.set(corrId, { resolve, reject });
      send(isLocalHost(hostId) ? { t: 'cleanup_disk_usage', path, corrId } : { t: 'cleanup_disk_usage', path, hostId, corrId });
    }),
    cleanupAction: (action, target, acceptLoss, hostId) => new Promise<AckResult>((resolve) => {
      const corrId = nextCorr();
      pendingAcks.set(corrId, resolve);
      const msg = { t: 'cleanup_action' as const, action, ...target, ...(acceptLoss ? { acceptLoss } : {}), corrId };
      send(isLocalHost(hostId) ? msg : { ...msg, hostId });
    }),
  };

  return {
    state,
    messages,
    onRepoTargetsAck,
    onCleanupAck,
    onDirectoryAck,
    disconnectRepoTargets,
    fallback: [pendingSpawnOptions, pendingGitRefs, pendingWorkspaceEntries, pendingClosePreviews, pendingDiffs],
    profileReplies: pendingProfiles,
  };
}
