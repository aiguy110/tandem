import { Fragment, useEffect, useMemo, useRef, useState } from 'react';
import { buildResumeGroups, flattenGroups, sessionKey, sessionName } from '../resume';
import type { ResumeEntry } from '../resume';
import { useStore } from '../store';
import type { SessionSearchProgress } from '../store';
import type { HistoryExcerpt, SessionSearchHit } from '../wire';

// Coalesces history_updated bursts (several agents finishing scans together)
// into one re-list while the palette is open.
const HISTORY_REFRESH_DEBOUNCE_MS = 400;

const NO_SEARCH: SessionSearchProgress = { results: [], pendingHosts: [], failures: [] };

function displayDate(value?: string): string {
  if (!value) return '';
  const date = new Date(value);
  return Number.isNaN(date.getTime()) ? '' : date.toLocaleString();
}

// Server offsets count Unicode code points. Array.from makes those offsets safe
// for React even when the excerpt contains surrogate pairs.
function Highlighted({ excerpt }: { excerpt: HistoryExcerpt }) {
  const chars = Array.from(excerpt.text);
  const ranges = [...(excerpt.highlights ?? [])]
    .map((range) => ({ start: Math.max(0, range.start), end: Math.min(chars.length, range.end) }))
    .filter((range) => range.end > range.start)
    .sort((a, b) => a.start - b.start);
  const nodes: React.ReactNode[] = [];
  let cursor = 0;
  for (const [index, range] of ranges.entries()) {
    if (range.start > cursor) nodes.push(<Fragment key={`t${index}`}>{chars.slice(cursor, range.start).join('')}</Fragment>);
    nodes.push(<mark key={`m${index}`}>{chars.slice(Math.max(cursor, range.start), range.end).join('')}</mark>);
    cursor = Math.max(cursor, range.end);
  }
  if (cursor < chars.length) nodes.push(<Fragment key="tail">{chars.slice(cursor).join('')}</Fragment>);
  return <>{nodes}</>;
}

function Hit({ hit }: { hit: SessionSearchHit }) {
  return (
    <div className="history-hit">
      <div className="history-match">
        {hit.subagent && <span className="history-kind">in subagent {hit.subagent}</span>}
        {hit.phrase === 'exact' && <span className="history-kind history-exact" title="Contains your text word for word">exact match</span>}
        {hit.phrase === 'passage' && <span className="history-kind history-exact" title="Contains part of your text word for word">partial exact match</span>}
        {hit.semantic && <span className="history-kind" title="Matched by meaning, not by the words you typed">similar meaning</span>}
        {(hit.role || hit.kind) && <span className="history-kind">{hit.role || hit.kind}</span>}
        <Highlighted excerpt={hit.match} />
      </div>
    </div>
  );
}

function sourceLabel(entry: ResumeEntry): string {
  const { session } = entry;
  if (session.source === 'tandem') return 'Tandem';
  if (session.source === 'acp') return 'ACP';
  return session.historyOnly ? 'history only' : 'history';
}

export function ResumePalette() {
  const catalog = useStore((s) => s.resumeCatalog);
  const loading = useStore((s) => s.resumeLoading);
  const hosts = useStore((s) => s.hosts);
  const refreshSessions = useStore((s) => s.refreshSessions);
  const reloadSessions = useStore((s) => s.reloadSessions);
  const historyUpdate = useStore((s) => s.historyUpdate);
  const agents = useStore((s) => s.sessions);
  const order = useStore((s) => s.order);
  const searchSessions = useStore((s) => s.searchSessions);
  const resumeSession = useStore((s) => s.resumeSession);
  const focus = useStore((s) => s.focus);
  const setModal = useStore((s) => s.setModal);
  const setPane = useStore((s) => s.setPane);
  const [query, setQuery] = useState(() => useStore.getState().resumeQuery);
  const [hostScope, setHostScope] = useState('');
  const [search, setSearch] = useState<SessionSearchProgress>(NO_SEARCH);
  const [searching, setSearching] = useState(false);
  const [sel, setSel] = useState(0);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const activeSearch = useRef<AbortController | null>(null);
  const initialHostScope = useRef(true);
  const rowsRef = useRef<HTMLDivElement | null>(null);
  // history_updated handling: hosts awaiting a debounced re-list, the last
  // revision acted on (so an update from before the palette opened is
  // ignored), and the row to keep selected while refreshed rows reorder.
  const staleHosts = useRef(new Set<string>());
  const handledRevision = useRef(historyUpdate.revision);
  const preservedKey = useRef<string | null>(null);
  const latest = useRef({ query, flat: [] as ResumeEntry[], sel });

  const sessions = useMemo(() => (catalog?.sessions ?? []).filter((session) => !hostScope || (session.hostId ?? 'local') === hostScope), [catalog, hostScope]);
  const liveAgents = useMemo(
    () => order.map((id) => agents[id]).filter((agent): agent is NonNullable<typeof agent> => !!agent)
      .filter((agent) => !hostScope || (agent.hostId ?? 'local') === hostScope),
    [order, agents, hostScope],
  );
  const groups = useMemo(
    () => buildResumeGroups(query, sessions, liveAgents, search.results),
    [query, sessions, liveAgents, search.results],
  );
  const flat = useMemo(() => flattenGroups(groups), [groups]);

  useEffect(() => {
    latest.current = { query, flat, sel };
  }, [query, flat, sel]);

  // Explicit navigation ends any selection kept across a background refresh.
  const select = (update: number | ((index: number) => number)) => {
    preservedKey.current = null;
    setSel(update);
  };

  // Keeps a row the user moved to selected while arriving results reorder the
  // list. An untouched selection stays on the best match instead.
  const preserveSelection = () => {
    const { flat: rows, sel: index } = latest.current;
    const selected = rows[index];
    if (index > 0 && selected && preservedKey.current === null) preservedKey.current = sessionKey(selected.session);
  };

  useEffect(() => {
    const trimmed = query.trim();
    preservedKey.current = null;
    setSel(0);
    setError(null);
    setSearch(NO_SEARCH);
    setSearching(!!trimmed);
    if (!trimmed) return;
    const timer = window.setTimeout(() => {
      const controller = new AbortController();
      activeSearch.current = controller;
      const show = (next: SessionSearchProgress) => {
        if (controller.signal.aborted) return;
        preserveSelection();
        setSearch(next);
      };
      void searchSessions(trimmed, hostScope || undefined, { signal: controller.signal, onUpdate: show }).then((next) => {
        if (controller.signal.aborted) return;
        show(next);
        setSearching(false);
      });
    }, 125);
    return () => {
      window.clearTimeout(timer);
      activeSearch.current?.abort();
    };
  }, [query, searchSessions, hostScope]);

  useEffect(() => {
    // App.setModal('resume') already starts the all-host refresh. Avoid a
    // duplicate request on mount (and keep the palette render-only in tests).
    if (initialHostScope.current) {
      initialHostScope.current = false;
      return;
    }
    refreshSessions(hostScope || undefined);
  }, [hostScope, refreshSessions]);

  // A host's history index changed while the palette is open: re-list it (and
  // re-run an active search) in place, coalescing bursts across agents.
  useEffect(() => {
    if (historyUpdate.revision === handledRevision.current) return;
    handledRevision.current = historyUpdate.revision;
    if (hostScope && historyUpdate.hostId !== hostScope) return;
    staleHosts.current.add(historyUpdate.hostId);
    const timer = window.setTimeout(() => {
      const { query: current, flat: rows, sel: index } = latest.current;
      const selected = rows[index];
      if (selected && preservedKey.current === null) preservedKey.current = sessionKey(selected.session);
      for (const hostId of staleHosts.current) reloadSessions(hostId);
      staleHosts.current.clear();
      const trimmed = current.trim();
      if (!trimmed) return;
      activeSearch.current?.abort();
      const controller = new AbortController();
      activeSearch.current = controller;
      // Swapped in only once complete, so results already shown do not vanish.
      void searchSessions(trimmed, hostScope || undefined, { signal: controller.signal }).then((next) => {
        if (controller.signal.aborted) return;
        setSearch(next);
        setSearching(false);
      });
    }, HISTORY_REFRESH_DEBOUNCE_MS);
    return () => window.clearTimeout(timer);
  }, [historyUpdate, hostScope, reloadSessions, searchSessions]);

  useEffect(() => {
    const key = preservedKey.current;
    if (key === null) return;
    const index = flat.findIndex((entry) => sessionKey(entry.session) === key);
    if (index >= 0) setSel(index);
  }, [flat]);

  useEffect(() => {
    if (sel >= flat.length) setSel(Math.max(0, flat.length - 1));
  }, [flat.length, sel]);

  useEffect(() => {
    rowsRef.current?.querySelector('.resume-row.sel')?.scrollIntoView({ block: 'nearest' });
  }, [sel, flat.length]);

  // Reviving an active session must not spawn a second agent against the same
  // transcript — it is already open, so Resume just focuses it.
  const open = async (entry: ResumeEntry | undefined) => {
    if (!entry || busy) return;
    if (entry.liveAgentId) {
      focus(entry.liveAgentId);
      setPane('chat');
      setModal('none');
      return;
    }
    if (!entry.session.resumable) {
      setError(entry.session.resumeError ?? 'This transcript is searchable but cannot be resumed.');
      return;
    }
    setBusy(true);
    setError(null);
    const result = await resumeSession(entry.session);
    if (result.error) {
      setError(result.error);
      setBusy(false);
    }
  };

  // The catalog concatenates every host's adapters, so one agent can repeat.
  const unsupported = [...new Set(catalog?.adapters.filter((a) => !a.supportsList).map((a) => a.agent))];
  let rowIndex = -1;

  return (
    <div className="modal-scrim" onMouseDown={(event) => event.target === event.currentTarget && setModal('none')}>
      <div
        className="modal resume-modal"
        onKeyDown={(event) => {
          if (event.key === 'Escape') return setModal('none');
          if (event.key === 'ArrowDown') {
            event.preventDefault();
            select((index) => (flat.length === 0 ? 0 : Math.min(flat.length - 1, index + 1)));
          } else if (event.key === 'ArrowUp') {
            event.preventDefault();
            select((index) => Math.max(0, index - 1));
          } else if (event.key === 'Enter') {
            event.preventDefault();
            // A result is a session, even when it contains several transcript hits.
            void open(flat[sel]);
          }
        }}
      >
        <input
          className="q"
          autoFocus
          placeholder="Resume a session — name, repo, or transcript…"
          value={query}
          onChange={(event) => setQuery(event.target.value)}
        />
        {hosts.length > 1 && (
          <label className="resume-host">
            Host
            <select value={hostScope} onChange={(event) => setHostScope(event.target.value)}>
              <option value="">All connected hosts</option>
              {hosts.filter((host) => host.local || host.status === 'connected' || host.status === 'accepted').map((host) => (
                <option key={host.id} value={host.id}>{host.name || host.id}{host.local ? ' (local)' : ''}</option>
              ))}
            </select>
          </label>
        )}
        <div className="rows" ref={rowsRef}>
          {loading && sessions.length === 0 && <div className="empty">Discovering sessions…</div>}
          {!loading && !searching && flat.length === 0 && <div className="empty">No matching sessions found.</div>}
          {searching && flat.length === 0 && <div className="empty">Searching conversation history…</div>}
          {searching && flat.length > 0 && search.pendingHosts.length > 0 && (
            <div className="resume-searching">Still searching {search.pendingHosts.join(', ')}…</div>
          )}
          {groups.map((group) => (
            <div className="resume-group" key={`${group.loose}\0${group.repoKey}`}>
              <div className="resume-group-head" title={group.repoKey}>
                <span className="resume-repo">{group.repo}</span>
                <span className="resume-count">{group.entries.length}</span>
              </div>
              {group.entries.map((entry) => {
                rowIndex += 1;
                const index = rowIndex;
                const { session } = entry;
                const disabled = !entry.liveAgentId && !session.resumable;
                return (
                  <div
                    key={sessionKey(session)}
                    className={`row resume-row${index === sel ? ' sel' : ''}${disabled ? ' disabled' : ''}`}
                    style={busy ? { opacity: 0.6 } : undefined}
                    aria-disabled={disabled}
                    title={disabled ? session.resumeError : undefined}
                    onMouseEnter={() => select(index)}
                    onClick={() => void open(entry)}
                  >
                    <div className="resume-content">
                      <div className="resume-heading">
                        <div className="resume-title">
                          <div className="primary">
                            {sessionName(session)}
                            {entry.liveAgentId && <span className="resume-badge">active</span>}
                            {session.hostId && <span className="resume-host-badge">{session.hostName || session.hostId}</span>}
                          </div>
                          <div className="sub">{session.cwd}{session.branch ? ` · ${session.branch}` : ''}</div>
                        </div>
                        <div className="meta">
                          <span>{session.agent}</span>
                          <span>{entry.liveAgentId ? session.status ?? 'live' : sourceLabel(entry)}</span>
                          {session.updatedAt && <span>{displayDate(session.updatedAt)}</span>}
                        </div>
                      </div>
                      {entry.hits.map((hit) => <Hit key={hit.entryId} hit={hit} />)}
                      {disabled && session.resumeError && <div className="resume-disabled-reason">{session.resumeError}</div>}
                    </div>
                  </div>
                );
              })}
            </div>
          ))}
        </div>
        {error && <div className="modal-err">{error}</div>}
        {search.failures.length > 0 && (
          <div className="modal-warn">Conversations not searched on {search.failures.map(({ host, error: reason }) => `${host} (${reason})`).join(', ')}.</div>
        )}
        {unsupported.length > 0 && (
          <div className="modal-warn">Configured agents without ACP session listing: {unsupported.join(', ')}. Imported and Tandem-owned sessions still appear.</div>
        )}
        <div className="foot">
          <span><span className="kbd">↵</span> {flat[sel]?.liveAgentId ? 'focus' : 'resume'}</span>
          <span><span className="kbd">↑↓</span> navigate</span>
          <span><span className="kbd">Esc</span> close</span>
        </div>
      </div>
    </div>
  );
}
