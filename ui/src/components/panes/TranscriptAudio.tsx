import { useEffect, useMemo, useRef, useState } from 'react';
import type { SessionView } from '../../store';
import { getRenderedSeqs, getState, play, prefetchClip, reconcileDaemonPosition, renderClip, restoreLocalPosition, seedDurations, setPlaylist, useEngineState } from '../../audio/engine';
import { InlineAudioBar } from '../audio/InlineAudioBar';

import type { TranscriptItem } from './transcriptProjection';

export function useTranscriptAudio(agent: SessionView | undefined, items: TranscriptItem[]) {
  // The playlist is every message row with audio, in transcript order: rows
  // the daemon has confirmed cached/ready, plus ones rendered locally this
  // session via "Listen" (engine.renderClip) that the daemon snapshot hasn't
  // caught up to yet. Subscribing to the engine here (rather than just
  // reading it once) lets a fresh "Listen" render extend the playlist without
  // a page reload.
  const engineAudio = useEngineState();
  const audioPlaylist = useMemo(() => {
    if (!agent) return [];
    const renderedSet = new Set(engineAudio.sessionId === agent.id ? engineAudio.renderedSeqs : getRenderedSeqs(agent.id));
    const seqs: number[] = [];
    for (const it of items) {
      if (it.kind !== 'message') continue;
      const hasAudio = agent.audioReadySeqs.includes(it.seq) || (agent.audioState === 'ready' && agent.audioSeq === it.seq) || renderedSet.has(it.seq);
      if (hasAudio) seqs.push(it.seq);
    }
    return seqs;
  }, [agent, items, engineAudio]);
  useEffect(() => {
    if (agent) {
      setPlaylist(agent.id, audioPlaylist);
      seedDurations(
        agent.id,
        Object.fromEntries(
          Object.entries(agent.audioDurations)
            .filter(([, durationMs]) => Number.isFinite(durationMs) && durationMs > 0)
            .map(([seq, durationMs]) => [Number(seq), durationMs / 1000]),
        ),
      );
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [agent?.id, agent?.audioDurations, audioPlaylist]);
  // Position restore: paint instantly from localStorage on focus (declared
  // after the setPlaylist effect above so the engine already has this
  // chat's playlist active — see engine.ts's applyRestoredPosition), then
  // reconcile against the daemon-durable value once the snapshot has it.
  // Depends on the playlist's *length*, not its identity: audioPlaylist is a
  // fresh array every time the engine's own state changes (useEngineState
  // above), and restoring calls back into the engine — depending on the
  // array itself would re-run this effect on every engine tick and loop.
  const audioPlaylistLength = audioPlaylist.length;
  useEffect(() => {
    if (agent && audioPlaylistLength > 0) restoreLocalPosition(agent.id);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [agent?.id, audioPlaylistLength]);
  useEffect(() => {
    if (agent) reconcileDaemonPosition(agent.id, agent.audioPosition);
  }, [agent?.id, agent?.audioPosition]);
  useLiveAudioAutoplay(agent?.id ?? '', agent?.audioOnTurnEnd ?? false, agent?.audioSeq ?? null, agent?.audioReadyRevision ?? 0);
  return audioPlaylist;
}

// A focused chat receives live ready events in message order. The engine's
// playlist already advances through completed clips sequentially on `ended`
// (see setPlaylist/activateSection in ui/src/audio/engine.ts), so this only
// needs to kick off playback for a freshly-arrived clip when nothing is
// already mid-playback — anything already playing will reach the new clip on
// its own once it's appended to the playlist.
//
// `revision` only advances on a live audio_state ready event (store.ts), not
// on snapshot replay/backfill — that's what keeps a reconnect or chat switch
// from re-triggering autoplay for old history. `seen` additionally guards
// against a duplicate revision bump for the same seq. A clip that finishes
// rendering after live audio was turned off stays silent.
function useLiveAudioAutoplay(sessionId: string, enabled: boolean, seq: number | null, revision: number) {
  const baseline = useRef({ sessionId, revision });
  const seen = useRef(new Set<number>());

  useEffect(() => {
    if (baseline.current.sessionId !== sessionId) {
      baseline.current = { sessionId, revision };
      seen.current = new Set();
      return;
    }
    if (baseline.current.revision === revision) return;
    baseline.current.revision = revision;
    if (!enabled || seq === null || seen.current.has(seq)) return;
    seen.current.add(seq);
    if (getState().status === 'playing') return;
    play(sessionId, seq);
  }, [sessionId, enabled, revision, seq]);
}

// Rows are pure presentation: no media element, no local playback state.
// `cachedAudio`/`renderingAudio` come from the daemon-owned audio state
// (store.ts); this component's own state is just "have I fetched/kicked off
// a clip for this seq" bookkeeping, delegated to the shared engine
// (ui/src/audio/engine.ts) for everything about actually playing it.
export function MessageAudio({ sessionId, seq, enabled, cachedAudio, renderingAudio }: { sessionId: string; seq: number; enabled: boolean; cachedAudio: boolean; renderingAudio: boolean }) {
  const [prefetching, setPrefetching] = useState(false);
  const [prefetched, setPrefetched] = useState(false);
  const [pending, setPending] = useState(false);
  const [manuallyRendered, setManuallyRendered] = useState(false);
  const [error, setError] = useState<string | null>(null);

  // A cached clip is daemon-confirmed ready; prefetch its bytes eagerly
  // (batched newest-first by the engine) so the InlineAudioBar it renders can
  // start playback without a fetch delay the first time it's tapped.
  useEffect(() => {
    if (!cachedAudio || prefetched || prefetching || error) return;
    setPrefetching(true);
    void prefetchClip(sessionId, seq)
      .then(() => setPrefetched(true))
      .catch((cause: unknown) => setError(cause instanceof Error ? cause.message : String(cause)))
      .finally(() => setPrefetching(false));
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [cachedAudio]);

  const onListen = async () => {
    setPending(true);
    setError(null);
    try {
      await renderClip(sessionId, seq);
      setManuallyRendered(true);
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : String(cause));
    } finally {
      setPending(false);
    }
  };

  const ready = prefetched || manuallyRendered;
  // A cached clip is known to become a player, so render its full in-flow
  // placeholder immediately. This keeps its row at the final player height
  // while the browser fetches the retained daemon bytes.
  const playerPending = renderingAudio || pending || prefetching || (cachedAudio && !ready && !error);

  return (
    <div className={`message-audio${ready || playerPending ? '' : ' message-listen'}`}>
      {ready ? <InlineAudioBar sessionId={sessionId} seq={seq} /> : playerPending ? (
        <div className="message-audio-placeholder" role="status">{renderingAudio || pending ? 'Rendering speech…' : 'Loading speech…'}</div>
      ) : (
        <button type="button" onClick={() => void onListen()} disabled={!enabled || pending} title={enabled ? 'Render this response as speech' : 'Available when the response is complete'}>
          Listen
        </button>
      )}
      {error && <span className="message-audio-error" role="alert">{error}</span>}
    </div>
  );
}
