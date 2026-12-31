import { useEffect, useMemo, useRef, useState } from 'react';
import type { CSSProperties } from 'react';
import { dashboardSessionOrigin, useLocationHash } from '../artifacts';
import { LOCAL_HOST_ID, useStore, PANES, agentBlockedOn, buildExplanation, sessionPaddlers } from '../store';
import type { PaneId } from '../store';
import { ChatPane } from './panes/ChatPane';
import { ShellPane } from './panes/ShellPane';
import { DiffPane } from './panes/DiffPane';
import { BrowserPane } from './panes/BrowserPane';

const LABEL: Record<PaneId, string> = { chat: 'Chat', shell: 'Terminal', diff: 'Diff', browser: 'Browser' };

function ThreadAudioIcon({ enabled }: { enabled: boolean }) {
  return (
    <svg className="audio-toggle-icon" viewBox="0 0 24 24" aria-hidden="true">
      <path d="M4 10v4h4l5 4V6l-5 4H4Z" />
      {enabled && <><path d="M16 9.5a4 4 0 0 1 0 5" /><path d="M19 7a7.5 7.5 0 0 1 0 10" /></>}
    </svg>
  );
}

// Ticks once a second so a spawn that is slow to be acknowledged shows how
// long it has been waiting instead of looking frozen.
function SpawnElapsed({ since }: { since: number }) {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const timer = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(timer);
  }, []);
  const seconds = Math.floor((now - since) / 1000);
  if (seconds < 3) return null;
  return <div className="loading-sub">Waiting {seconds} s</div>;
}

export function FocusArea() {
  const focusedId = useStore((s) => s.focusedId);
  const dashboardSession = dashboardSessionOrigin(useLocationHash());
  const agent = useStore((s) => (s.focusedId ? s.sessions[s.focusedId] : undefined));
  const pane = useStore((s) => s.pane);
  const setPane = useStore((s) => s.setPane);
  const enterTerminal = useStore((s) => s.enterTerminal);
  const leaveTerminal = useStore((s) => s.leaveTerminal);
  const toggleThreadAudio = useStore((s) => s.toggleThreadAudio);
  const pendingSpawn = useStore((s) => s.pendingSpawns.find((p) => p.corrId === s.focusedSpawnId));
  const dismissPendingSpawn = useStore((s) => s.dismissPendingSpawn);
  const setModal = useStore((s) => s.setModal);
  const openSpawnForPaddler = useStore((s) => s.openSpawnForPaddler);
  const [confirm, setConfirm] = useState<null | 'to-cli-busy' | 'to-acp'>(null);
  const [handoffError, setHandoffError] = useState<string | null>(null);
  const restartHarness = useStore((s) => s.restartHarness);
  const [restartingBuild, setRestartingBuild] = useState(false);
  const [buildError, setBuildError] = useState<string | null>(null);
  const paddlersByHost = useStore((s) => s.paddlersByHost);
  const openPaddlerModal = useStore((s) => s.openPaddlerModal);
  const paddler = useMemo(
    () => (agent ? sessionPaddlers({ [agent.id]: agent }, paddlersByHost).get(agent.id) : undefined),
    [agent, paddlersByHost],
  );
  // In a narrow header the tabs fold into a menu behind one button (styles.css,
  // .focus-head). Wide headers show them inline and ignore this state.
  const [viewsOpen, setViewsOpen] = useState(false);
  const viewsRef = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!viewsOpen) return;
    const onPointerDown = (event: PointerEvent) => {
      if (!viewsRef.current?.contains(event.target as Node)) setViewsOpen(false);
    };
    // Captured so that this Escape does not also interrupt the agent.
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key !== 'Escape') return;
      event.stopPropagation();
      setViewsOpen(false);
    };
    window.addEventListener('pointerdown', onPointerDown, true);
    window.addEventListener('keydown', onKeyDown, true);
    return () => {
      window.removeEventListener('pointerdown', onPointerDown, true);
      window.removeEventListener('keydown', onKeyDown, true);
    };
  }, [viewsOpen]);

  // These were previously local to the mounted ChatPane. Keep the same reset
  // behavior now that the switch lives in the persistent focus header.
  useEffect(() => {
    setConfirm(null);
    setHandoffError(null);
    setBuildError(null);
    setViewsOpen(false);
  }, [focusedId, pane]);

  if (!agent && pendingSpawn) {
    return (
      <div className="focus">
        {pendingSpawn.error ? (
          <div className="pane-placeholder">
            <div>Spawn failed{pendingSpawn.label ? ` (${pendingSpawn.label})` : ''}</div>
            <div className="modal-err spawn-error">{pendingSpawn.error}</div>
            <div className="spawn-error-actions">
              <button className="btn ghost" type="button" onClick={() => dismissPendingSpawn(pendingSpawn.corrId)}>Dismiss</button>
              <button className="btn" type="button" onClick={() => { dismissPendingSpawn(pendingSpawn.corrId); if (pendingSpawn.paddler) openSpawnForPaddler(pendingSpawn.hostId ?? LOCAL_HOST_ID, pendingSpawn.paddler); else setModal('spawn'); }}>Back to spawn</button>
            </div>
          </div>
        ) : (
          <div className="loading-state" role="status">
            <span className="spinner" aria-hidden="true" />
            <div>{pendingSpawn.phase}</div>
            {pendingSpawn.label && <div className="loading-sub">{pendingSpawn.label}</div>}
            <SpawnElapsed since={pendingSpawn.startedAt} />
            <div className="spawn-error-actions">
              <button className="btn ghost" type="button" title="Stop tracking this spawn; it appears in the rail if it finishes" onClick={() => dismissPendingSpawn(pendingSpawn.corrId)}>Dismiss</button>
            </div>
          </div>
        )}
      </div>
    );
  }

  if (!agent) {
    return (
      <div className="focus">
        <div className="pane-placeholder">
          <div className="big">◐</div>
          <div>Select or spawn a session to begin.</div>
        </div>
      </div>
    );
  }

  const goCli = () => {
    setHandoffError(null);
    if (agent.status === 'working' || agent.status === 'blocked') {
      setConfirm('to-cli-busy');
      return;
    }
    void enterTerminal(agent.id, false).then((r) => r.error && setHandoffError(r.error));
  };

  const goAcp = () => {
    setHandoffError(null);
    setConfirm('to-acp');
  };
  const browserAttn = agent.takeovers.length > 0 || Object.values(agent.browserStates).some(agentBlockedOn);
  const audioLabel = `${agent.audioOnTurnEnd ? 'Disable' : 'Enable'} completed-reply audio`;
  const viewLabel = pane === 'chat' && agent.controlMode === 'terminal' ? 'CLI' : LABEL[pane];
  return (
    <div className="focus">
      <div className={`focus-head${viewsOpen ? ' views-open' : ''}`}>
        <div className="focus-head-row">
          {dashboardSession?.sessionId === agent.id && (
            <button type="button" className="btn ghost" onClick={() => history.back()}>← Back to dashboard</button>
          )}
          <div className="focus-title">
            <button
              type="button"
              className="focus-title-name"
              title={`${agent.name}\n\nShow in sessions rail`}
              onClick={() => useStore.getState().revealInRail(agent.id, true)}
            >
              {agent.name}
            </button>
            <div className="focus-meta">
              {paddler && (
                <button
                  type="button"
                  className={`focus-paddler${paddler.primary ? '' : ' thread'}`}
                  style={{ '--paddler-color': paddler.color } as CSSProperties}
                  title={`${paddler.name} paddler (${paddler.primary ? 'primary' : 'thread'} session)\n\nShow paddler details`}
                  onClick={() => openPaddlerModal('paddler-details', { hostId: paddler.hostId, slug: paddler.slug })}
                >
                  <span className="focus-paddler-name">{paddler.name}</span>
                </button>
              )}
              <span className="sub">
                {agent.workspace.repo}
                {agent.workspace.branch ? ` · ${agent.workspace.branch}` : ''}
                {agent.workspace.targetRef ? ` → ${agent.workspace.targetRef.replace(/^refs\/heads\//, '').replace(/^refs\/remotes\//, '')}` : ''}
              </span>
            </div>
          </div>
          {agent.build?.outdated && !agent.subagent && (
            // Only the open session flags an outdated build; the rail stays quiet.
            <button
              type="button"
              className="session-build-badge"
              disabled={restartingBuild}
              title={`${buildError ? `${buildError}\n\n` : ''}${buildExplanation(agent.build)}\n\nClick to restart on the current build.`}
              onClick={() => {
                setRestartingBuild(true);
                setBuildError(null);
                void restartHarness(agent.id).then((r) => r.error && setBuildError(r.error)).finally(() => setRestartingBuild(false));
              }}
            >
              {restartingBuild ? 'restarting…' : buildError ? 'restart failed' : 'old build'}
            </button>
          )}
          {agent.controlMode === 'switching' && pane === 'chat' && (
            <span className="chat-switch-note">switching…</span>
          )}
          {handoffError && pane === 'chat' && (
            <span className="chat-switch-note err">{handoffError}</span>
          )}
          <div className="focus-views" ref={viewsRef}>
            <button
              type="button"
              className={`btn views-btn${browserAttn && pane !== 'browser' ? ' attn' : ''}`}
              aria-expanded={viewsOpen}
              aria-label={`Switch view (${viewLabel})`}
              title="Switch view"
              onClick={() => setViewsOpen((was) => !was)}
            >
              {viewLabel}
              <span className="views-caret" aria-hidden="true">▾</span>
            </button>
            <div className="tabs">
              <button
                type="button"
                className={`audio-toggle${agent.audioOnTurnEnd ? ' active' : ''}`}
                aria-pressed={agent.audioOnTurnEnd}
                aria-label={audioLabel}
                onClick={() => toggleThreadAudio(agent.id)}
                title={agent.audioOnTurnEnd ? 'Speak this thread’s replies as they finish — on' : 'Speak this thread’s latest reply and new ones as they finish — off'}
              >
                <ThreadAudioIcon enabled={agent.audioOnTurnEnd} />
                <span className="audio-toggle-label" aria-hidden="true">Reply audio {agent.audioOnTurnEnd ? 'on' : 'off'}</span>
              </button>
              {PANES.map((p, i) => {
                // The Browser tab is enabled only once a browser exists for the agent
                // (docs/browser.md: the pane appears/enables when browser_state active).
                const disabled = p === 'browser' && !agent.browserAnyActive;
                if (p === 'chat' && pane === 'chat' && agent.canHandoff) {
                  const mode = agent.controlMode;
                  return (
                    <div
                      key={p}
                      className="seg chat-tab-switch"
                      role="tablist"
                      aria-label="Chat interface"
                      title={handoffError || 'Chat interface · 1'}
                    >
                      <button
                        role="tab"
                        aria-selected={mode === 'transcript'}
                        className={`seg-btn${mode === 'transcript' ? ' active' : ''}`}
                        disabled={mode === 'switching'}
                        onClick={() => {
                          setViewsOpen(false);
                          if (mode === 'terminal') goAcp();
                        }}
                      >
                        ACP
                      </button>
                      <button
                        role="tab"
                        aria-selected={mode === 'terminal'}
                        className={`seg-btn${mode === 'terminal' ? ' active' : ''}`}
                        disabled={mode === 'switching'}
                        onClick={() => {
                          setViewsOpen(false);
                          if (mode === 'transcript') goCli();
                        }}
                      >
                        CLI
                      </button>
                    </div>
                  );
                }
                return (
                  <button
                    key={p}
                    className={`tab${pane === p ? ' active' : ''}${disabled ? ' disabled' : ''}${p === 'browser' && browserAttn ? ' attn' : ''}`}
                    onClick={() => {
                      setViewsOpen(false);
                      setPane(p);
                    }}
                    title={disabled ? 'No browser yet — spins up on first agent browser use' : undefined}
                  >
                    {LABEL[p]}
                    <span className="n">{i + 1}</span>
                  </button>
                );
              })}
            </div>
          </div>
        </div>
      </div>
      {/* key on focusedId so panes remount per agent (fresh terminal, scroll) */}
      {pane === 'chat' && (
        <ChatPane
          key={focusedId}
          confirm={confirm}
          onCancelConfirm={() => setConfirm(null)}
          onConfirmCli={() => {
            setConfirm(null);
            void enterTerminal(agent.id, true).then((r) => r.error && setHandoffError(r.error));
          }}
          onConfirmAcp={() => {
            setConfirm(null);
            void leaveTerminal(agent.id).then((r) => r.error && setHandoffError(r.error));
          }}
        />
      )}
      {pane === 'shell' && <ShellPane key={focusedId} />}
      {pane === 'diff' && <DiffPane key={focusedId} />}
      {pane === 'browser' && <BrowserPane key={focusedId} />}
    </div>
  );
}
