import { sessionRoute } from '../messaging';
import type {
  HostMetric,
  EmbeddingStatus,
  InferenceSettings,
  InferenceUsageDays,
  InferenceUsageGrouping,
  InferenceUsageReport,
  GalleryArtifact,
  ArtifactRevisionInfo,
} from '../wire';
import { type StoreContext, type MessageHandlers, type AckMessage, isLocalHost } from './shared';

export interface ObservabilityStore {
  hostMetricsHostId: string | null;
  openHostMetrics: (hostId: string) => void;
  fetchHostMetrics: (hostId: string, since?: number, maxPoints?: number) => Promise<HostMetric[]>;
  fetchEmbeddingStatus: (hostId: string) => Promise<EmbeddingStatus>;
  fetchInferenceSettings: (hostId: string) => Promise<InferenceSettings>;
  fetchInferenceUsage: (hostId: string, days: InferenceUsageDays, groupBy: InferenceUsageGrouping, signal: AbortSignal) => Promise<InferenceUsageReport>;
  // One artifact's revisions, newest first, from the host owning the session.
  listArtifactRevisions: (sessionId: string, artifactId: string) => Promise<ArtifactRevisionInfo[]>;
  // One host's published artifacts, newest first (the artifacts gallery).
  listArtifacts: (hostId: string) => Promise<GalleryArtifact[]>;
}

export function createObservabilityStore({ get, set, send, nextCorr }: StoreContext) {
  const pendingHostMetrics = new Map<string, { resolve: (metrics: HostMetric[]) => void; reject: (error: Error) => void }>();
  const pendingEmbeddingStatus = new Map<string, { resolve: (status: EmbeddingStatus) => void; reject: (error: Error) => void }>();
  const pendingInferenceSettings = new Map<string, { resolve: (settings: InferenceSettings) => void; reject: (error: Error) => void }>();
  const pendingInferenceUsage = new Map<string, { resolve: (usage: InferenceUsageReport) => void; reject: (error: Error) => void }>();
  const pendingArtifactRevisions = new Map<string, { resolve: (revisions: ArtifactRevisionInfo[]) => void; reject: (error: Error) => void }>();
  const pendingArtifacts = new Map<string, { resolve: (artifacts: GalleryArtifact[]) => void; reject: (error: Error) => void }>();

  const messages = {
    host_metrics(msg) {
      const pending = msg.corrId ? pendingHostMetrics.get(msg.corrId) : undefined;
      if (pending && msg.corrId) {
        pendingHostMetrics.delete(msg.corrId);
        pending.resolve(msg.metrics ?? []);
      }
    },
    embedding_status(msg) {
      const pending = msg.corrId ? pendingEmbeddingStatus.get(msg.corrId) : undefined;
      if (pending && msg.corrId) {
        pendingEmbeddingStatus.delete(msg.corrId);
        pending.resolve(msg.status);
      }
    },
    inference_settings(msg) {
      const pending = msg.corrId ? pendingInferenceSettings.get(msg.corrId) : undefined;
      if (pending && msg.corrId) {
        pendingInferenceSettings.delete(msg.corrId);
        pending.resolve(msg.settings);
      }
    },
    inference_usage(msg) {
      if (msg.corrId) pendingInferenceUsage.get(msg.corrId)?.resolve(msg.usage);
    },
    artifact_revisions(msg) {
      const pending = msg.corrId ? pendingArtifactRevisions.get(msg.corrId) : undefined;
      if (pending && msg.corrId) {
        pendingArtifactRevisions.delete(msg.corrId);
        if (msg.error) pending.reject(new Error(msg.error)); else pending.resolve(msg.revisions ?? []);
      }
    },
    artifacts(msg) {
      const pending = msg.corrId ? pendingArtifacts.get(msg.corrId) : undefined;
      if (pending && msg.corrId) {
        pendingArtifacts.delete(msg.corrId);
        if (msg.error) pending.reject(new Error(msg.error)); else pending.resolve(msg.artifacts ?? []);
      }
    },
  } satisfies MessageHandlers;

  function onSettingsAck(msg: AckMessage): boolean {
    const embeddingPending = msg.corrId ? pendingEmbeddingStatus.get(msg.corrId) : undefined;
    if (embeddingPending && msg.corrId) {
      pendingEmbeddingStatus.delete(msg.corrId);
      embeddingPending.reject(new Error(msg.error ?? 'embedding status unavailable'));
      return true;
    }
    const inferencePending = msg.corrId ? pendingInferenceSettings.get(msg.corrId) : undefined;
    if (inferencePending && msg.corrId) {
      pendingInferenceSettings.delete(msg.corrId);
      inferencePending.reject(new Error(msg.error ?? 'inference settings unavailable'));
      return true;
    }
    return false;
  }

  function onListAck(msg: AckMessage): boolean {
    const metricsPending = msg.corrId ? pendingHostMetrics.get(msg.corrId) : undefined;
    if (metricsPending && msg.corrId) {
      pendingHostMetrics.delete(msg.corrId);
      metricsPending.reject(new Error(msg.error ?? 'host metrics unavailable'));
      return true;
    }
    const revisionsPending = msg.corrId ? pendingArtifactRevisions.get(msg.corrId) : undefined;
    if (revisionsPending && msg.corrId) {
      pendingArtifactRevisions.delete(msg.corrId);
      revisionsPending.reject(new Error(msg.error ?? 'artifact revisions unavailable'));
      return true;
    }
    const artifactsPending = msg.corrId ? pendingArtifacts.get(msg.corrId) : undefined;
    if (artifactsPending && msg.corrId) {
      pendingArtifacts.delete(msg.corrId);
      artifactsPending.reject(new Error(msg.error ?? 'artifacts unavailable'));
      return true;
    }
    return false;
  }

  function disconnectInferenceUsage(): void {
    for (const pending of pendingInferenceUsage.values()) pending.reject(new Error('Disconnected from Tandem'));
  }

  const state: ObservabilityStore = {
    hostMetricsHostId: null,
    openHostMetrics: (hostId) => {
      get().refreshHosts();
      set({ modal: 'host-metrics', hostMetricsHostId: hostId });
    },
    fetchHostMetrics: (hostId, since = Date.now() - 24 * 60 * 60 * 1000, maxPoints) => new Promise((resolve, reject) => {
      const corrId = nextCorr();
      pendingHostMetrics.set(corrId, { resolve, reject });
      send(isLocalHost(hostId)
        ? { t: 'list_host_metrics', sinceSeq: since, limit: 20000, maxPoints, corrId }
        : { t: 'list_host_metrics', hostId, sinceSeq: since, limit: 20000, maxPoints, corrId });
    }),
    fetchEmbeddingStatus: (hostId) => new Promise((resolve, reject) => {
      const corrId = nextCorr();
      pendingEmbeddingStatus.set(corrId, { resolve, reject });
      send(isLocalHost(hostId) ? { t: 'embedding_status', corrId } : { t: 'embedding_status', hostId, corrId });
    }),
    fetchInferenceSettings: (hostId) => new Promise((resolve, reject) => {
      const corrId = nextCorr();
      pendingInferenceSettings.set(corrId, { resolve, reject });
      send(isLocalHost(hostId) ? { t: 'inference_settings', corrId } : { t: 'inference_settings', hostId, corrId });
    }),
    fetchInferenceUsage: (hostId, days, groupBy, signal) => new Promise((resolve, reject) => {
      signal.throwIfAborted();
      const corrId = nextCorr();
      const cleanup = () => {
        pendingInferenceUsage.delete(corrId);
        clearTimeout(timeout);
        signal.removeEventListener('abort', abort);
      };
      const fail = (error: Error) => { cleanup(); reject(error); };
      const abort = () => fail(new Error('Inference usage request cancelled'));
      const timeout = setTimeout(() => fail(new Error('Inference usage request timed out')), 30_000);
      signal.addEventListener('abort', abort, { once: true });
      pendingInferenceUsage.set(corrId, { resolve: (usage) => { cleanup(); resolve(usage); }, reject: fail });
      if (!send({ t: 'inference_usage', days, groupBy, corrId, ...(isLocalHost(hostId) ? {} : { hostId }) })) {
        fail(new Error('Not connected to Tandem'));
      }
    }),
    listArtifactRevisions: (sessionId, artifactId) => new Promise((resolve, reject) => {
      const corrId = nextCorr();
      pendingArtifactRevisions.set(corrId, { resolve, reject });
      const { hostId } = sessionRoute({ id: sessionId });
      send(hostId ? { t: 'list_artifact_revisions', artifactId, hostId, corrId } : { t: 'list_artifact_revisions', artifactId, corrId });
    }),
    listArtifacts: (hostId) => new Promise((resolve, reject) => {
      const corrId = nextCorr();
      pendingArtifacts.set(corrId, { resolve, reject });
      send(isLocalHost(hostId) ? { t: 'list_artifacts', corrId } : { t: 'list_artifacts', hostId, corrId });
    }),
  };

  return {
    state,
    messages,
    onSettingsAck,
    onListAck,
    disconnectInferenceUsage,
    fallback: [pendingInferenceUsage],
  };
}
