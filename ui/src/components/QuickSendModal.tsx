import { useEffect, useMemo, useRef, useState } from 'react';
import { LOCAL_HOST_ID, isLocalHost, useStore } from '../store';
import { readableHosts, sessionRef } from '../messaging';
import { prettyBinding, loadBindings } from '../commands/keymap';
import { useMentionCompletion } from './panes/TranscriptPane';
import {
  expandCurrentSession,
  filterQuickSendTargets,
  orderQuickSendTargets,
  quickSendTargets,
  type QuickSendStatus,
} from '../quickSend';

// The unsent draft outlives the modal, so an accidental Escape loses nothing.
let draft = '';

const STATUS_CHIP: Record<QuickSendStatus, string> = { sending: 'pending', queued: 'running', delivered: 'done', failed: 'error' };

function sentAgo(at: number): string {
  const s = Math.max(0, Math.round((Date.now() - at) / 1000));
  if (s < 60) return `${s}s ago`;
  if (s < 3600) return `${Math.floor(s / 60)}m ago`;
  if (s < 86400) return `${Math.floor(s / 3600)}h ago`;
  return new Date(at).toLocaleDateString();
}

// Queues a user message in a standing paddler's inbox (docs/orchestration.md,
// "Quick send"). The paddler's session policy picks the session it reaches.
export function QuickSendModal() {
  const setModal = useStore((s) => s.setModal);
  const hosts = useStore((s) => s.hosts);
  const paddlersByHost = useStore((s) => s.paddlersByHost);
  const prefs = useStore((s) => s.quickSendPrefs);
  const quickSends = useStore((s) => s.quickSends);
  const quickSend = useStore((s) => s.quickSend);
  const setQuickSendDefault = useStore((s) => s.setQuickSendDefault);
  const refreshPaddlers = useStore((s) => s.refreshPaddlers);
  const showToast = useStore((s) => s.showToast);
  const focused = useStore((s) => (s.focusedId ? s.sessions[s.focusedId] : undefined));
  const [text, setTextState] = useState(draft);
  const [query, setQuery] = useState('');
  const [selectedKey, setSelectedKey] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [sending, setSending] = useState(false);
  const inputRef = useRef<HTMLTextAreaElement>(null);
  const close = () => setModal('none');
  const setText = (next: string) => {
    draft = next;
    setTextState(next);
    setError(null);
  };

  useEffect(() => {
    inputRef.current?.focus();
    // The local list arrives on connect; federated hosts' are read on open.
    for (const host of readableHosts(useStore.getState().hosts)) {
      if (!host.local && !isLocalHost(host.id)) refreshPaddlers(host.id);
    }
  }, [refreshPaddlers]);

  const ordered = useMemo(() => orderQuickSendTargets(quickSendTargets(hosts, paddlersByHost), prefs), [hosts, paddlersByHost, prefs]);
  const targets = useMemo(() => filterQuickSendTargets(query, ordered), [query, ordered]);
  const target = targets.find((candidate) => candidate.key === selectedKey) ?? targets[0];
  const currentSession = useMemo(() => (focused ? { ref: sessionRef(focused, hosts), name: focused.name || focused.id } : null), [focused, hosts]);
  const mention = useMentionCompletion({
    sessionId: '',
    text,
    setText,
    inputRef,
    popupClassName: 'slash-popup mention-popup',
    quickSend: { currentSession },
  });
  const remoteErrors = Object.entries(paddlersByHost).filter(([hostId, listed]) => listed.error && hostId !== LOCAL_HOST_ID);

  const cycle = (step: 1 | -1) => {
    if (targets.length === 0) return;
    const index = target ? targets.indexOf(target) : -1;
    setSelectedKey(targets[(index + step + targets.length) % targets.length].key);
  };

  const send = async () => {
    if (!target || !text.trim() || sending) return;
    let body: string;
    try {
      // `@current-session` means the session focused now, not at opening.
      const st = useStore.getState();
      const now = st.focusedId ? st.sessions[st.focusedId] : undefined;
      body = expandCurrentSession(text, now ? sessionRef(now, st.hosts) : null);
    } catch (err) {
      setError((err as Error).message);
      return;
    }
    setSending(true);
    const result = await quickSend(target, body);
    setSending(false);
    if (result.error) {
      setError(result.error);
      return;
    }
    draft = '';
    showToast(`Queued for ${target.name}`);
    close();
  };

  const navKeys = (e: React.KeyboardEvent) => {
    if (e.key !== 'Tab') return false;
    e.preventDefault();
    cycle(e.shiftKey ? -1 : 1);
    return true;
  };

  return (
    <div className="modal-scrim" onMouseDown={(e) => e.target === e.currentTarget && close()}>
      <div
        className="modal quick-send-modal"
        role="dialog"
        aria-modal="true"
        aria-labelledby="quick-send-title"
        onKeyDown={(e) => {
          if (e.key === 'Escape' && !e.defaultPrevented) close();
        }}
      >
        <div className="quick-send-head">
          <span id="quick-send-title" className="primary">Quick send to</span>
          <input
            className="quick-send-filter"
            placeholder="Filter paddlers…"
            aria-label="Filter paddlers"
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            onKeyDown={(e) => {
              if (navKeys(e)) return;
              if (e.key === 'Enter') {
                e.preventDefault();
                inputRef.current?.focus();
              }
            }}
          />
        </div>
        <div className="rows quick-send-targets" role="listbox" aria-label="Paddlers">
          {targets.map((candidate) => {
            const isDefault = prefs?.default === candidate.key;
            return (
              <div
                key={candidate.key}
                role="option"
                aria-selected={candidate === target}
                className={`row${candidate === target ? ' sel' : ''}`}
                onMouseDown={(e) => {
                  e.preventDefault();
                  setSelectedKey(candidate.key);
                }}
              >
                <span className="primary">{candidate.name}</span>
                <span className="sub">{candidate.hostLabel}/{candidate.slug}</span>
                {candidate.paused && <span className="chip pending" title="Messages wait in its inbox until it is resumed">paused</span>}
                <span className="meta">
                  <button
                    type="button"
                    className={`btn ghost quick-send-default${isDefault ? ' on' : ''}`}
                    title={isDefault ? 'Clear the default' : 'Preselect this paddler whenever quick send opens'}
                    onMouseDown={(e) => e.stopPropagation()}
                    onClick={() => void setQuickSendDefault(isDefault ? '' : candidate.key).then((r) => r.error && setError(r.error))}
                  >
                    {isDefault ? '★ Default' : 'Set as default'}
                  </button>
                </span>
              </div>
            );
          })}
          {targets.length === 0 && (
            <div className="row sub">{ordered.length === 0 ? 'No paddlers yet. Create one with “New paddler…” in the command palette.' : 'No paddler matches.'}</div>
          )}
        </div>
        {remoteErrors.map(([hostId, listed]) => (
          <div key={hostId} className="quick-send-note">{hosts.find((host) => host.id === hostId)?.name ?? hostId}: {listed.error}</div>
        ))}
        <div className="mention-textarea quick-send-input">
          <textarea
            ref={inputRef}
            rows={4}
            value={text}
            placeholder={target ? `Message ${target.name}… (@ to mention a session or paddler)` : 'Pick a paddler first'}
            aria-label="Message"
            onChange={(e) => {
              setText(e.target.value);
              mention.updateCaret(e.target);
            }}
            onClick={(e) => mention.updateCaret(e.currentTarget)}
            onKeyUp={(e) => mention.updateCaret(e.currentTarget)}
            onKeyDown={(e) => {
              if (mention.handleKeyDown(e) || navKeys(e)) return;
              if (e.key === 'Enter' && !e.shiftKey && !e.nativeEvent.isComposing) {
                e.preventDefault();
                void send();
              }
            }}
          />
          {mention.popup}
        </div>
        {error && <div className="quick-send-error" role="alert">{error}</div>}
        {quickSends.length > 0 && (
          <div className="quick-send-recent" aria-label="Recent sends">
            {quickSends.map((record) => (
              <div key={record.id} className="quick-send-record" title={record.error ?? record.preview}>
                <span className={`chip ${STATUS_CHIP[record.status]}`}>{record.status}</span>
                <span className="quick-send-record-target">{record.name}</span>
                <span className="quick-send-record-text">{record.preview}</span>
                <span className="sub">{sentAgo(record.at)}</span>
              </div>
            ))}
          </div>
        )}
        <div className="foot">
          <span><span className="kbd">↵</span>send</span>
          <span><span className="kbd">⇧↵</span>newline</span>
          <span><span className="kbd">Tab</span>next paddler</span>
          <span><span className="kbd">{prettyBinding(loadBindings()['quick.send'])}</span>open from anywhere</span>
          <button type="button" className="btn primary quick-send-submit" disabled={!target || !text.trim() || sending} onClick={() => void send()}>
            {sending ? 'Sending…' : 'Send'}
          </button>
        </div>
      </div>
    </div>
  );
}
