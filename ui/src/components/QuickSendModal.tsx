import { useEffect, useMemo, useRef, useState } from 'react';
import { LOCAL_HOST_ID, isLocalHost, useStore } from '../store';
import { adminHosts, readableHosts, sessionRef } from '../messaging';
import { waitsForInvite } from '../adHocPeer';
import type { QuickSendAttachment } from '../wire';
import { prettyBinding, loadBindings } from '../commands/keymap';
import { useMentionCompletion } from './panes/TranscriptMentionCompletion';
import { AttachmentMenu } from './AttachmentMenu';
import { HeldMessages, useHeldMessages } from './HeldMessages';
import { PaddlerSettingsForm } from './PaddlerSettings';
import {
  expandCurrentSession,
  filterQuickSendTargets,
  isPromptImage,
  launchSummary,
  orderQuickSendTargets,
  quickSendFilesError,
  quickSendKey,
  quickSendTargets,
  readQuickSendDraft,
  uploadQuickSendFile,
  writeQuickSendDraft,
  writeQuickSendDraftFiles,
  type QuickSendDraft,
  type QuickSendLaunch,
  type QuickSendStatus,
} from '../quickSend';

// The unsent draft outlives the modal, so an accidental Escape loses nothing,
// and is saved in localStorage, so a reload loses nothing either. Read once,
// then kept here so reopening keeps the same File objects.
let draft: QuickSendDraft | null = null;
const loadDraft = () => (draft ??= readQuickSendDraft());

// Test seam: forgets the in-memory draft, as a page reload does.
export function __testForgetQuickSendDraft() {
  draft = null;
}

function formatSize(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${Math.round(bytes / 1024)} KB`;
  return `${(bytes / (1024 * 1024)).toFixed(1)} MB`;
}

// Image thumbnails for attached files, revoked when the list changes.
function usePreviews(files: File[]): Map<File, string> {
  const previews = useMemo(() => {
    const map = new Map<File, string>();
    if (typeof URL.createObjectURL !== 'function') return map;
    for (const file of files) if (isPromptImage(file)) map.set(file, URL.createObjectURL(file));
    return map;
  }, [files]);
  useEffect(() => () => previews.forEach((url) => URL.revokeObjectURL(url)), [previews]);
  return previews;
}

const STATUS_CHIP: Record<QuickSendStatus, string> = { waiting: 'pending', sending: 'pending', queued: 'pending', pending: 'running', delivered: 'done', failed: 'error', removed: 'cancelled' };
// Recent sends listed before “Show more”.
const RECENT_SENDS_SHOWN = 3;

function sentAgo(at: number): string {
  const s = Math.max(0, Math.round((Date.now() - at) / 1000));
  if (s < 60) return `${s}s ago`;
  if (s < 3600) return `${Math.floor(s / 60)}m ago`;
  if (s < 86400) return `${Math.floor(s / 3600)}h ago`;
  return new Date(at).toLocaleDateString();
}

// A host's quick sends that wait for an invite to be redeemed.
function HeldQuickSends({ hostId, editing }: {
  hostId: string;
  editing: { blocked: () => string | null; fill: (text: string, key: string) => void };
}) {
  const route = isLocalHost(hostId) ? undefined : hostId;
  const { messages, now, reload } = useHeldMessages(route, true);
  const own = messages.filter((message) => message.slug);
  const count = own.length;
  // One that left the list may have entered the inbox.
  useEffect(() => useStore.getState().reconcileQuickSends(), [count]);
  return <HeldMessages
    hostId={route}
    messages={own}
    now={now}
    reload={reload}
    targetOf={({ slug = '' }) => ({ hostId: route, agent: { slug }, name: slug })}
    editing={{ blocked: editing.blocked, fill: (text, { slug = '' }) => editing.fill(text, quickSendKey(hostId, slug)) }}
  />;
}

// Queues a user message in a standing paddler's inbox (docs/orchestration.md,
// "Quick send"). The paddler's session policy picks the session it reaches.
export function QuickSendModal() {
  const setModal = useStore((s) => s.setModal);
  const hosts = useStore((s) => s.hosts);
  const paddlersByHost = useStore((s) => s.paddlersByHost);
  const prefs = useStore((s) => s.quickSendPrefs);
  const allQuickSends = useStore((s) => s.quickSends);
  const quickSends = useMemo(() => allQuickSends.filter((record) => record.status !== 'waiting'), [allQuickSends]);
  const quickSend = useStore((s) => s.quickSend);
  const holdQuickSend = useStore((s) => s.holdQuickSend);
  const setQuickSendDefault = useStore((s) => s.setQuickSendDefault);
  const refreshPaddlers = useStore((s) => s.refreshPaddlers);
  const showToast = useStore((s) => s.showToast);
  const focused = useStore((s) => (s.focusedId ? s.sessions[s.focusedId] : undefined));
  const [text, setTextState] = useState(() => loadDraft().text);
  const [files, setFilesState] = useState<File[]>(() => loadDraft().files);
  const [dragging, setDragging] = useState(false);
  const [showAllSends, setShowAllSends] = useState(false);
  const previews = usePreviews(files);
  // The target picker is closed until Tab (or a click on the target) opens
  // it; while open, typing filters it instead of writing the message.
  const [pickerOpen, setPickerOpen] = useState(false);
  const [query, setQuery] = useState('');
  const [highlightKey, setHighlightKey] = useState<string | null>(null);
  const [selectedKey, setSelectedKeyState] = useState<string | null>(() => loadDraft().target);
  const [launch, setLaunchState] = useState<QuickSendLaunch | null>(() => loadDraft().launch);
  const [settingsOpen, setSettingsOpen] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [sending, setSending] = useState(false);
  // Percent of the attachments uploaded while a send uploads them.
  const [uploaded, setUploaded] = useState<number | null>(null);
  const inputRef = useRef<HTMLTextAreaElement>(null);
  const close = () => setModal('none');
  const setText = (next: string) => {
    const saved = loadDraft();
    saved.text = next;
    writeQuickSendDraft(saved);
    setTextState(next);
    setError(null);
  };
  const setSelectedKey = (next: string | null) => {
    const saved = loadDraft();
    saved.target = next;
    writeQuickSendDraft(saved);
    setSelectedKeyState(next);
  };
  const setLaunch = (next: QuickSendLaunch | null) => {
    const saved = loadDraft();
    saved.launch = next;
    writeQuickSendDraft(saved);
    setLaunchState(next);
    setError(null);
  };
  const setFiles = (next: File[]) => {
    loadDraft().files = next;
    setFilesState(next);
    void writeQuickSendDraftFiles(next).then((fits) => {
      if (!fits && loadDraft().files === next) setError('The attachments are too large to keep across a page reload.');
    });
  };
  const addFiles = (added: File[]) => {
    if (added.length === 0) return;
    const next = [...files, ...added];
    const problem = quickSendFilesError(next);
    if (problem) {
      setError(problem);
      return;
    }
    setFiles(next);
    setError(null);
  };
  const removeFile = (file: File) => {
    setFiles(files.filter((candidate) => candidate !== file));
    setError(null);
  };
  useEffect(() => {
    inputRef.current?.focus();
    useStore.getState().reconcileQuickSends();
    // The local list arrives on connect; federated hosts' are read on open.
    for (const host of readableHosts(useStore.getState().hosts)) {
      if (!host.local && !isLocalHost(host.id)) refreshPaddlers(host.id);
    }
  }, [refreshPaddlers]);

  const recent = prefs?.recent;
  const ordered = useMemo(() => orderQuickSendTargets(quickSendTargets(hosts, paddlersByHost), recent), [hosts, paddlersByHost, recent]);
  const targets = useMemo(() => filterQuickSendTargets(query, ordered), [query, ordered]);
  const target = ordered.find((candidate) => candidate.key === selectedKey)
    ?? ordered.find((candidate) => candidate.key === prefs?.default)
    ?? ordered[0];
  const targetPaddler = target && paddlersByHost[target.hostId]?.paddlers.find((paddler) => paddler.slug === target.slug);
  // Choosing a session's settings needs admin access on another host.
  const access = target && !isLocalHost(target.hostId) ? hosts.find((host) => host.id === target.hostId)?.access : undefined;
  const canConfigure = !!targetPaddler && (!access || access === 'admin');
  // Chosen settings belong to the paddler they were chosen for.
  const launchSettings = canConfigure && launch?.key === target?.key ? launch?.settings : undefined;
  const highlighted = targets.find((candidate) => candidate.key === highlightKey) ?? targets[0];
  const canSend = !!target && (text.trim() !== '' || files.length > 0) && !sending;
  const currentSession = useMemo(() => (focused ? { ref: sessionRef(focused, hosts), name: focused.name || focused.id } : null), [focused, hosts]);
  const fileTarget = useMemo(() => (target ? { hostId: target.hostId, slug: target.slug } : null), [target?.hostId, target?.slug]);
  const mention = useMentionCompletion({
    sessionId: '',
    text,
    setText,
    inputRef,
    popupClassName: 'slash-popup mention-popup',
    quickSend: { currentSession, target: fileTarget },
  });
  const remoteErrors = Object.entries(paddlersByHost).filter(([hostId, listed]) => listed.error && hostId !== LOCAL_HOST_ID);

  const openPicker = () => {
    setQuery('');
    setHighlightKey(target?.key ?? null);
    setSettingsOpen(false);
    setPickerOpen(true);
  };
  // Closes the picker, choosing key when given, and returns to the message.
  const closePicker = (key?: string) => {
    if (key) setSelectedKey(key);
    setPickerOpen(false);
    setQuery('');
    inputRef.current?.focus();
  };
  const closeSettings = () => {
    setSettingsOpen(false);
    inputRef.current?.focus();
  };
  const moveHighlight = (step: 1 | -1) => {
    if (targets.length === 0) return;
    const index = highlighted ? targets.indexOf(highlighted) : -1;
    setHighlightKey(targets[(index + step + targets.length) % targets.length].key);
  };

  const send = async (message = text) => {
    if (!target || !canSend || mention.redeemPending(message, (next) => void sendRef.current(next))) return;
    let body: string;
    try {
      // `@current-session` means the session focused now, not at opening.
      const st = useStore.getState();
      const now = st.focusedId ? st.sessions[st.focusedId] : undefined;
      body = expandCurrentSession(message, now ? sessionRef(now, st.hosts) : null);
    } catch (err) {
      setError((err as Error).message);
      return;
    }
    setSending(true);
    const attachments: QuickSendAttachment[] = [];
    if (files.length > 0) {
      const hostId = isLocalHost(target.hostId) ? undefined : target.hostId;
      const total = files.reduce((sum, file) => sum + file.size, 0) || 1;
      let done = 0;
      setUploaded(0);
      try {
        for (const file of files) {
          attachments.push(await uploadQuickSendFile(file, hostId, (loaded) => setUploaded(Math.floor(((done + loaded) / total) * 100))));
          done += file.size;
        }
      } catch (err) {
        setSending(false);
        setError((err as Error).message);
        return;
      } finally {
        setUploaded(null);
      }
    }
    const waits = waitsForInvite(body);
    const result = await (waits ? holdQuickSend : quickSend)(target, body, attachments, launchSettings);
    if (result.error) {
      setSending(false);
      setError(result.error);
      return;
    }
    // `sending` stays set: the modal stays mounted, text and all, through its
    // exit animation, and an Enter there must not queue the message again.
    draft = { text: '', target: null, launch: null, files: [] };
    writeQuickSendDraft(draft);
    void writeQuickSendDraftFiles([]);
    showToast(waits ? `Goes to ${target.name} when the invite is redeemed` : `Queued for ${target.name}`);
    close();
  };
  // A send that an invite dialog interrupted continues with the current state.
  const sendRef = useRef(send);
  sendRef.current = send;

  const pickerKeys = (e: React.KeyboardEvent) => {
    switch (e.key) {
      case 'Tab':
      case 'ArrowDown':
      case 'ArrowUp':
        e.preventDefault();
        moveHighlight(e.key === 'ArrowUp' || (e.key === 'Tab' && e.shiftKey) ? -1 : 1);
        return;
      case 'Enter':
        e.preventDefault();
        closePicker(highlighted?.key);
        return;
      case 'Escape':
        // Leaves the picker, not the modal.
        e.preventDefault();
        e.stopPropagation();
        closePicker();
    }
  };

  return (
    <div className="modal-scrim" onMouseDown={(e) => e.target === e.currentTarget && close()}>
      <div
        className={`modal quick-send-modal${dragging ? ' dragging' : ''}`}
        role="dialog"
        aria-modal="true"
        aria-labelledby="quick-send-title"
        onKeyDown={(e) => {
          if (e.key === 'Escape' && !e.defaultPrevented) close();
        }}
        onDragEnter={(e) => { if (e.dataTransfer.types.includes('Files')) { e.preventDefault(); setDragging(true); } }}
        onDragOver={(e) => { if (e.dataTransfer.types.includes('Files')) e.preventDefault(); }}
        onDragLeave={(e) => { if (!e.currentTarget.contains(e.relatedTarget as Node | null)) setDragging(false); }}
        onDrop={(e) => {
          if (!e.dataTransfer.types.includes('Files')) return;
          e.preventDefault();
          setDragging(false);
          addFiles(Array.from(e.dataTransfer.files));
        }}
      >
        <div className="quick-send-head">
          <span id="quick-send-title" className="primary">Quick send to</span>
          <button
            type="button"
            className="quick-send-target"
            aria-haspopup="listbox"
            aria-expanded={pickerOpen}
            title="Change paddler (Tab)"
            onMouseDown={(e) => e.preventDefault()}
            onClick={() => (pickerOpen ? closePicker() : openPicker())}
          >
            {target ? (
              <>
                <span className="quick-send-target-name">{target.name}</span>
                <span className="sub">{target.hostLabel}/{target.slug}</span>
                {target.paused && <span className="chip pending" title="Messages wait in its inbox until it is resumed">paused</span>}
              </>
            ) : (
              <span className="sub">{ordered.length === 0 ? 'No paddlers yet' : 'Pick a paddler'}</span>
            )}
            <span className="quick-send-caret" aria-hidden="true">▾</span>
          </button>
          {canConfigure && (
            <button
              type="button"
              className={`quick-send-settings-toggle${launchSettings ? ' on' : ''}`}
              aria-label="Session settings for this message"
              aria-haspopup="dialog"
              aria-expanded={settingsOpen}
              title={launchSettings ? 'This message starts a session with its own settings' : 'Harness, model and browser for this message'}
              onClick={() => (settingsOpen ? closeSettings() : setSettingsOpen(true))}
            >
              {launchSettings && <span className="quick-send-settings-summary">{launchSummary(launchSettings)}</span>}
              <span aria-hidden="true">⋯</span>
            </button>
          )}
          {settingsOpen && canConfigure && (
            <div
              className="quick-send-settings"
              role="dialog"
              aria-label="Session settings for this message"
              onKeyDown={(e) => {
                if (e.key !== 'Escape') return;
                // Leaves the settings (or their open model menu), not the modal.
                e.stopPropagation();
                if ((e.target as HTMLElement).getAttribute('aria-expanded') !== 'true') closeSettings();
              }}
            >
              <PaddlerSettingsForm
                key={target.key}
                hostId={target.hostId}
                paddler={targetPaddler}
                oneSession={{
                  settings: launchSettings,
                  onApply: (settings) => {
                    setLaunch(settings && { key: target.key, settings });
                    closeSettings();
                  },
                }}
              />
            </div>
          )}
          {pickerOpen && (
            <div className="quick-send-picker">
              <input
                className="quick-send-filter"
                placeholder="Filter paddlers…"
                aria-label="Filter paddlers"
                autoFocus
                value={query}
                onChange={(e) => {
                  setQuery(e.target.value);
                  setHighlightKey(null);
                }}
                onKeyDown={pickerKeys}
                onBlur={() => {
                  setPickerOpen(false);
                  setQuery('');
                }}
              />
              <div className="rows quick-send-targets" role="listbox" aria-label="Paddlers">
                {targets.map((candidate) => {
                  const isDefault = prefs?.default === candidate.key;
                  return (
                    <div
                      key={candidate.key}
                      role="option"
                      aria-selected={candidate === highlighted}
                      className={`row${candidate === highlighted ? ' sel' : ''}`}
                      onMouseDown={(e) => {
                        e.preventDefault();
                        closePicker(candidate.key);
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
                          onMouseDown={(e) => {
                            // Keeps the picker open and focused.
                            e.preventDefault();
                            e.stopPropagation();
                          }}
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
            </div>
          )}
        </div>
        <div className="mention-textarea quick-send-input">
          <textarea
            ref={inputRef}
            rows={4}
            value={text}
            placeholder={target ? `Message ${target.name}… (@ to mention a session or paddler; paste or drop files to attach)` : 'Pick a paddler first'}
            aria-label="Message"
            onPaste={(e) => {
              const pasted = Array.from(e.clipboardData.files);
              if (pasted.length === 0) {
                mention.handlePaste(e);
                return;
              }
              e.preventDefault();
              addFiles(pasted);
            }}
            onChange={(e) => {
              setText(e.target.value);
              mention.updateCaret(e.target);
            }}
            onClick={(e) => mention.updateCaret(e.currentTarget)}
            onKeyUp={(e) => mention.updateCaret(e.currentTarget)}
            onKeyDown={(e) => {
              if (mention.handleKeyDown(e)) return;
              if (e.key === 'Tab' && !e.shiftKey) {
                e.preventDefault();
                openPicker();
                return;
              }
              if (e.key === 'Enter' && !e.shiftKey && !e.nativeEvent.isComposing) {
                e.preventDefault();
                void send();
              }
            }}
          />
          {mention.popup}
        </div>
        {files.length > 0 && (
          <div className="prompt-attachments quick-send-attachments" aria-label="Attachments">
            {files.map((file, index) => (
              <div className="prompt-attachment" key={`${index}-${file.name}`}>
                {previews.get(file) ? <img src={previews.get(file)} alt="" /> : <span className="attachment-file-icon" aria-hidden="true">▤</span>}
                <div className="attachment-meta">
                  <span title={file.name}>{file.name}</span>
                  <small>{formatSize(file.size)}</small>
                </div>
                <button type="button" onClick={() => removeFile(file)} title={`Remove ${file.name}`} aria-label={`Remove ${file.name}`}>×</button>
              </div>
            ))}
          </div>
        )}
        {error && <div className="quick-send-error" role="alert">{error}</div>}
        <div className="foot">
          <span><span className="kbd">↵</span>send</span>
          <span><span className="kbd">⇧↵</span>newline</span>
          <span><span className="kbd">Tab</span>change paddler</span>
          <span><span className="kbd">{prettyBinding(loadBindings()['quick.send'])}</span>open quick send</span>
          <AttachmentMenu onFiles={addFiles} className="quick-send-attach" />
          <button type="button" className="btn primary quick-send-submit" disabled={!canSend} onClick={() => void send()}>
            {uploaded !== null ? `Uploading ${uploaded}%…` : sending ? 'Sending…' : 'Send'}
          </button>
        </div>
        {adminHosts(hosts).map((host) => (
          <HeldQuickSends
            key={host.id}
            hostId={host.local ? LOCAL_HOST_ID : host.id}
            editing={{
              blocked: () => (text.trim() || files.length > 0 ? 'Send or clear the current message before editing a waiting one.' : null),
              fill: (next, key) => {
                setText(next);
                setSelectedKey(key);
                inputRef.current?.focus();
              },
            }}
          />
        ))}
        {quickSends.length > 0 && (
          <div className="quick-send-recent" aria-label="Recent sends">
            {(showAllSends ? quickSends : quickSends.slice(0, RECENT_SENDS_SHOWN)).map((record) => (
              <div key={record.id} className="quick-send-record" title={record.error ?? record.preview}>
                <span className={`chip ${STATUS_CHIP[record.status]}`}>{record.status}</span>
                <span className="quick-send-record-target">{record.name}</span>
                <span className="quick-send-record-text">{record.preview}</span>
                <span className="sub">{sentAgo(record.at)}</span>
              </div>
            ))}
            {quickSends.length > RECENT_SENDS_SHOWN && (
              <button type="button" className="btn ghost quick-send-more" onClick={() => setShowAllSends((all) => !all)}>
                {showAllSends ? 'Show less' : `Show ${quickSends.length - RECENT_SENDS_SHOWN} more`}
              </button>
            )}
          </div>
        )}
      </div>
    </div>
  );
}
