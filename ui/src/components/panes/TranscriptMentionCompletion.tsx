import { useEffect, useMemo, useRef, useState } from 'react';
import { LOCAL_HOST_ID, isLocalHost, useStore } from '../../store';
import type { PaddlerView, NewRepoSessionTargets, SlashCommand, WorkspaceEntry } from '../../wire';
import { adminHosts, agentHostLabel, canAdminHost, sessionRef, sessionRoute, hostRefLabel, readableHosts } from '../../messaging';
import { parseNewRepoSessionQuery, profileSettings, NEW_REPO_SESSION_PREFIX } from '../../newRepoSession';
import { parseNewPaddlerSessionQuery, NEW_PADDLER_SESSION_PREFIX } from '../../newPaddlerSession';
import { fuzzyFilter, fuzzyFilterFields } from '../../fuzzy';
import { CURRENT_SESSION_TOKEN } from '../../quickSend';
import { AD_HOC_PEER_TOKEN, findBareAdHocPeer, inviteMention } from '../../adHocPeer';
import { CreateInviteDialog, pastedInviteTicket, RedeemInviteDialog } from '../Invites';
import type { InviteTarget } from '../Invites';
import { findSlashToken, findFileToken, findSessionToken, findPaddlerToken, findNewPaddlerSessionToken, SESSION_MENTION_PREFIX, PADDLER_MENTION_PREFIX, findNewRepoSessionToken, fileCompletionRequest } from './transcriptMentionTokens';

// A paddler completion row's details: its display name, card and pause state.
function paddlerDetail(paddler: PaddlerView): string {
  return [paddler.name !== paddler.slug ? paddler.name : '', paddler.card ?? '', paddler.status === 'paused' ? 'paused' : ''].filter(Boolean).join(' · ');
}

// Completion for a text field's `/command`, `@file`, `@session:`, `@paddler:`,
// `@new-repo-session:` and `@new-paddler-session:` tokens. Choosing
// `@ad-hoc-peer` opens a dialog instead: one creates an invite to the agent the
// text is for and leaves a mention tied to it, the other redeems one and puts
// the linked agent's mention in the text. Pasting an invite ticket also opens
// the latter. The prompt composer and
// annotation comments share it; comments omit `commands`, since a slash
// command only runs from the prompt. The quick-send composer (`quickSend`) has
// no session of its own: it completes `@file`s against the selected paddler's
// workspace on that paddler's host, and adds an `@current-session` row naming
// the focused session.
export function useMentionCompletion({ sessionId, text, setText, inputRef, commands, popupClassName = 'slash-popup', quickSend }: {
  sessionId: string;
  text: string;
  setText: (text: string) => void;
  inputRef: React.RefObject<HTMLTextAreaElement | null>;
  commands?: SlashCommand[];
  popupClassName?: string;
  quickSend?: { currentSession: { ref: string; name: string } | null; target: { hostId: string; slug: string } | null };
}) {
  const restricted = quickSend !== undefined;
  const quickSendTarget = quickSend?.target ?? null;
  const listWorkspaceEntries = useStore((s) => s.listWorkspaceEntries);
  const listPaddlerEntries = useStore((s) => s.listPaddlerEntries);
  const listNewRepoSessionTargets = useStore((s) => s.listNewRepoSessionTargets);
  const refreshPaddlers = useStore((s) => s.refreshPaddlers);
  const [caret, setCaret] = useState(0);
  const [sel, setSel] = useState(0);
  const [dismissed, setDismissed] = useState(false);
  const [fileEntries, setFileEntries] = useState<WorkspaceEntry[]>([]);
  const [fileEntriesDir, setFileEntriesDir] = useState<string | null>(null);
  const slashEnabled = commands !== undefined;
  const slash = useMemo(() => (slashEnabled ? findSlashToken(text, caret) : null), [slashEnabled, text, caret]);
  const file = useMemo(() => findFileToken(text, caret), [text, caret]);
  // Quick send has no session: its files are relative to the target paddler's workspace.
  const fileRequest = useMemo(() => file && (!restricted || quickSendTarget) ? fileCompletionRequest(file.query) : null, [file, restricted, quickSendTarget]);
  const fileTargetHost = quickSendTarget?.hostId;
  const fileTargetSlug = quickSendTarget?.slug;
  const commandMatches = useMemo(() => (slash && commands ? fuzzyFilter(slash.query, commands, (c) => c.name).slice(0, 8) : []), [slash, commands]);
  const fileMatches = useMemo(() => (fileRequest && fileEntriesDir === fileRequest.dir
    ? fuzzyFilter(fileRequest.filter, fileEntries, (entry) => entry.path).slice(0, 8)
    : []), [fileEntries, fileEntriesDir, fileRequest]);
  const agentToken = useMemo(() => findSessionToken(text, caret), [text, caret]);
  const newRepoSessionToken = useMemo(() => findNewRepoSessionToken(text, caret), [text, caret]);
  const paddlerToken = useMemo(() => findPaddlerToken(text, caret), [text, caret]);
  const newPaddlerSessionToken = useMemo(() => findNewPaddlerSessionToken(text, caret), [text, caret]);
  // `@`, `@a`, `@ag`, `@r`… also offers the reference prefixes, so each is
  // discoverable from the file picker.
  const agentHint = !!file && !agentToken && SESSION_MENTION_PREFIX.slice(1).startsWith(file.query);
  const newRepoSessionHint = !!file && NEW_REPO_SESSION_PREFIX.slice(1).startsWith(file.query);
  const paddlerHint = !!file && PADDLER_MENTION_PREFIX.slice(1).startsWith(file.query);
  const newPaddlerSessionHint = !!file && NEW_PADDLER_SESSION_PREFIX.slice(1).startsWith(file.query);
  // `resume` continues a send that the dialog interrupted, with the new text.
  const [inviteDialog, setInviteDialog] = useState<{ kind: 'create' | 'redeem'; target: InviteTarget; token: { start: number; end: number }; ticket?: string; resume?: (text: string) => void } | null>(null);
  // Who an invite created or redeemed from here would link: the agent the text
  // is for, on a host this browser may administer.
  const inviteTarget = (): InviteTarget | null => {
    const { sessions, hosts } = useStore.getState();
    if (quickSend) {
      if (!quickSendTarget || !canAdminHost(hosts, quickSendTarget.hostId)) return null;
      const { hostId, slug } = quickSendTarget;
      return { ...(isLocalHost(hostId) ? {} : { hostId }), agent: { slug }, name: slug };
    }
    const session = sessions[sessionId];
    if (!session) return null;
    const route = sessionRoute(session);
    return canAdminHost(hosts, route.hostId) ? { hostId: route.hostId, agent: { sessionId: route.sessionId }, name: session.name || route.sessionId } : null;
  };
  const adHocPeerTarget = file && AD_HOC_PEER_TOKEN.slice(1).startsWith(file.query) ? inviteTarget() : null;
  const currentSession = quickSend?.currentSession;
  const currentSessionMatch = !!file && !!currentSession && CURRENT_SESSION_TOKEN.slice(1).startsWith(file.query)
    ? [{ kind: 'reference' as const, key: 'current-session', insertion: `${currentSession.ref} `, name: `${CURRENT_SESSION_TOKEN} — ${currentSession.name}`, hint: '', desc: 'the focused session' }]
    : [];
  // Read straight from the store (like the peer-card navigation) so the
  // field does not re-render on every other agent's events.
  const agentCandidates = useMemo(() => {
    if (!agentToken && !agentHint) return [];
    const { sessions, hosts } = useStore.getState();
    return Object.values(sessions)
      .filter((candidate) => candidate.id !== sessionId && !candidate.unlisted)
      .map((candidate) => ({ session: candidate, ref: sessionRef(candidate, hosts), host: agentHostLabel(candidate, hosts) }));
  }, [agentToken, agentHint, sessionId]);
  const agentMatches = useMemo(() => (agentToken
    ? fuzzyFilterFields(agentToken.query, agentCandidates, (c) => [
      [c.session.name, 3],
      [`${c.host}/${c.session.name}`, 3],
      [c.host, 2],
      [c.session.workspace.repo, 1],
    ]).slice(0, 8)
    : []), [agentToken, agentCandidates]);
  const newRepoSessionQuery = useMemo(() => (newRepoSessionToken ? parseNewRepoSessionQuery(newRepoSessionToken.query) : null), [newRepoSessionToken]);
  const spawnToken = newRepoSessionToken ?? newPaddlerSessionToken;
  // Hosts a reference may spawn on: reachable, with admin access (absent
  // access is a daemon predating access control: full access).
  const spawnHosts = useMemo(() => {
    if (!spawnToken) return [];
    const { hosts } = useStore.getState();
    return adminHosts(hosts)
      .map((host) => ({ host, label: hostRefLabel(hosts, host) }));
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [spawnToken?.start]);
  const newRepoSessionHost = newRepoSessionQuery?.repo !== undefined && newRepoSessionQuery.name === undefined
    ? spawnHosts.find((candidate) => candidate.label.toLowerCase() === newRepoSessionQuery.host.toLowerCase())
    : undefined;
  const newRepoSessionHostRoute = newRepoSessionHost ? (newRepoSessionHost.host.local ? '' : newRepoSessionHost.host.id) : undefined;
  const [repoTargets, setRepoTargets] = useState<{ host: string; targets: NewRepoSessionTargets } | null>(null);
  const [loadingRepoTargetsHost, setLoadingRepoTargetsHost] = useState<string | null>(null);
  useEffect(() => {
    if (newRepoSessionHostRoute === undefined || repoTargets?.host === newRepoSessionHostRoute) return;
    let current = true;
    setLoadingRepoTargetsHost(newRepoSessionHostRoute);
    void listNewRepoSessionTargets(newRepoSessionHostRoute || undefined).then(
      (targets) => { if (current) setRepoTargets({ host: newRepoSessionHostRoute, targets }); },
      () => { /* the reference still resolves on send; it just has no completion */ },
    ).finally(() => { if (current) setLoadingRepoTargetsHost(null); });
    return () => {
      current = false;
      setLoadingRepoTargetsHost(null);
    };
  }, [newRepoSessionHostRoute, repoTargets?.host, listNewRepoSessionTargets]);
  const newRepoSessionMatches = useMemo(() => {
    if (!newRepoSessionToken || !newRepoSessionQuery) return [];
    const prefix = `${NEW_REPO_SESSION_PREFIX}${newRepoSessionQuery.host}/`;
    if (newRepoSessionQuery.repo === undefined) {
      return fuzzyFilter(newRepoSessionQuery.host, spawnHosts, (c) => c.label).slice(0, 8)
        .map((c) => ({ kind: 'reference' as const, key: `host:${c.host.id}`, insertion: `${NEW_REPO_SESSION_PREFIX}${c.label}/`, name: c.label, hint: c.host.local ? 'this host' : '', desc: 'host to spawn on' }));
    }
    const targets = repoTargets && repoTargets.host === newRepoSessionHostRoute ? repoTargets.targets : null;
    if (!targets || newRepoSessionQuery.name !== undefined) return [];
    if (newRepoSessionQuery.profile === undefined) {
      return fuzzyFilter(newRepoSessionQuery.repo, targets.repos, (repo) => repo.slug).slice(0, 8)
        .map((repo) => ({ kind: 'reference' as const, key: `repo:${repo.path}`, insertion: `${prefix}${repo.slug}:`, name: repo.slug, hint: '', desc: repo.path }));
    }
    const repo = targets.repos.find((candidate) => candidate.slug === newRepoSessionQuery.repo);
    if (!repo) return [];
    const recent = targets.recentByProject[repo.path] ?? [];
    const rank = (id: string) => { const i = recent.indexOf(id); return i < 0 ? recent.length : i; };
    const ordered = [...targets.profiles].sort((a, b) => rank(a.profile.id) - rank(b.profile.id));
    const profiles = fuzzyFilterFields(newRepoSessionQuery.profile, ordered, (p) => [[p.slug, 3], [p.profile.name, 2]])
      .map((p) => ({ kind: 'reference' as const, key: `profile:${p.profile.id}`, insertion: `${prefix}${repo.slug}:${p.slug} `, name: p.slug, hint: recent.includes(p.profile.id) ? 'recent' : '', desc: [p.profile.name !== p.slug ? p.profile.name : '', profileSettings(p.profile)].filter(Boolean).join(' · ') }));
    const fallback = recent.length > 0 ? 'most recent profile for this repo' : 'default agent settings';
    return [
      ...(newRepoSessionQuery.profile === '' ? [{ kind: 'reference' as const, key: 'profile:', insertion: `${prefix}${repo.slug} `, name: '(no profile)', hint: '', desc: fallback }] : []),
      ...profiles,
    ].slice(0, 8);
  }, [newRepoSessionToken, newRepoSessionQuery, spawnHosts, repoTargets, newRepoSessionHostRoute]);
  // Paddler lists: the local host's arrives on connect; a remote host's is
  // listed once per field, the first time a paddler reference is completed.
  const paddlerCompleting = !!paddlerToken || !!newPaddlerSessionToken;
  const refreshedPaddlerHosts = useRef(new Set<string>());
  useEffect(() => {
    if (!paddlerCompleting) return;
    for (const host of readableHosts(useStore.getState().hosts)) {
      if (host.local || isLocalHost(host.id) || refreshedPaddlerHosts.current.has(host.id)) continue;
      refreshedPaddlerHosts.current.add(host.id);
      refreshPaddlers(host.id);
    }
  }, [paddlerCompleting, refreshPaddlers]);
  // Subscribed only while completing, so other edits do not re-render on
  // paddler broadcasts.
  const paddlersByHost = useStore((s) => (paddlerCompleting ? s.paddlersByHost : null));
  // Paddlers a reference may name, on every readable host: listed, valid and
  // not archived. `own` marks the paddler this session belongs to.
  const paddlerCandidates = useMemo(() => {
    if (!paddlersByHost) return [];
    const { hosts, sessions } = useStore.getState();
    const self = sessions[sessionId];
    const selfRoute = self ? sessionRoute(self) : null;
    return readableHosts(hosts).flatMap((host) => {
      const hostId = host.local || isLocalHost(host.id) ? LOCAL_HOST_ID : host.id;
      const label = hostRefLabel(hosts, host);
      const selfId = selfRoute && (selfRoute.hostId ?? LOCAL_HOST_ID) === hostId ? selfRoute.sessionId : undefined;
      return (paddlersByHost[hostId]?.paddlers ?? [])
        .filter((paddler) => !paddler.error && paddler.status !== 'archived')
        .map((paddler) => ({ paddler, hostId, label, own: !!selfId && (paddler.primarySessionId === selfId || paddler.sessionIds.includes(selfId)) }));
    });
  }, [paddlersByHost, sessionId]);
  const paddlerMatches = useMemo(() => (paddlerToken
    ? fuzzyFilterFields(paddlerToken.query, paddlerCandidates.filter((c) => !c.own), (c) => [
      [c.paddler.slug, 3],
      [`${c.label}/${c.paddler.slug}`, 3],
      [c.paddler.name, 2],
      [c.label, 2],
      [c.paddler.card ?? '', 1],
    ]).slice(0, 8)
      .map((c) => ({ kind: 'reference' as const, key: `${c.hostId}/${c.paddler.slug}`, insertion: `${c.paddler.ref} `, name: `@${c.paddler.slug}`, hint: c.label, desc: paddlerDetail(c.paddler) }))
    : []), [paddlerToken, paddlerCandidates]);
  const newPaddlerSessionMatches = useMemo(() => {
    if (!newPaddlerSessionToken) return [];
    const query = parseNewPaddlerSessionQuery(newPaddlerSessionToken.query);
    if (query.slug === undefined) {
      return fuzzyFilter(query.host, spawnHosts, (c) => c.label).slice(0, 8)
        .map((c) => ({ kind: 'reference' as const, key: `host:${c.host.id}`, insertion: `${NEW_PADDLER_SESSION_PREFIX}${c.label}/`, name: c.label, hint: c.host.local ? 'this host' : '', desc: 'host to spawn on' }));
    }
    const host = query.name === undefined
      ? spawnHosts.find((candidate) => candidate.label.toLowerCase() === query.host.toLowerCase())
      : undefined;
    if (!host) return [];
    const hostId = host.host.local || isLocalHost(host.host.id) ? LOCAL_HOST_ID : host.host.id;
    return fuzzyFilterFields(query.slug, paddlerCandidates.filter((c) => c.hostId === hostId), (c) => [
      [c.paddler.slug, 3],
      [c.paddler.name, 2],
      [c.paddler.card ?? '', 1],
    ]).slice(0, 8)
      .map((c) => ({ kind: 'reference' as const, key: `paddler:${c.paddler.slug}`, insertion: `${NEW_PADDLER_SESSION_PREFIX}${query.host}/${c.paddler.slug} `, name: c.paddler.slug, hint: '', desc: paddlerDetail(c.paddler) }));
  }, [newPaddlerSessionToken, spawnHosts, paddlerCandidates]);
  const mentionHints = [
    ...(agentHint && agentCandidates.length > 0 ? [{ kind: 'agent-hint' as const, prefix: SESSION_MENTION_PREFIX, desc: 'mention another agent' }] : []),
    ...(paddlerHint ? [{ kind: 'agent-hint' as const, prefix: PADDLER_MENTION_PREFIX, desc: 'message a standing paddler' }] : []),
    ...(newRepoSessionHint ? [{ kind: 'agent-hint' as const, prefix: NEW_REPO_SESSION_PREFIX, desc: 'spawn a new agent in a repo and mention it' }] : []),
    ...(newPaddlerSessionHint ? [{ kind: 'agent-hint' as const, prefix: NEW_PADDLER_SESSION_PREFIX, desc: 'start a fresh session of a paddler and mention it' }] : []),
    ...(adHocPeerTarget ? [
      { kind: 'invite' as const, action: 'create' as const, target: adHocPeerTarget, hint: 'create invite', desc: `get a ticket that links @${adHocPeerTarget.name} with an agent outside your fleet` },
      { kind: 'invite' as const, action: 'redeem' as const, target: adHocPeerTarget, hint: 'redeem invite', desc: `use a ticket you were given to link @${adHocPeerTarget.name}` },
    ] : []),
  ];
  const completionMatches = slash
    ? commandMatches.map((command) => ({ kind: 'command' as const, command }))
    : newRepoSessionToken
      ? newRepoSessionMatches
      : newPaddlerSessionToken
        ? newPaddlerSessionMatches
        : paddlerToken
          ? paddlerMatches
          : agentToken
            ? agentMatches.map((candidate) => ({ kind: 'agent' as const, candidate }))
            : file
              ? [
                ...currentSessionMatch,
                ...mentionHints,
                ...fileMatches.map((entry) => ({ kind: 'file' as const, entry })),
              ]
              : [];
  const showMatches = completionMatches.length > 0 && !dismissed;
  const loadingHost = !dismissed && loadingRepoTargetsHost === newRepoSessionHostRoute ? newRepoSessionHost : undefined;

  useEffect(() => {
    if (!file || !fileRequest) {
      setFileEntries([]);
      setFileEntriesDir(null);
      return;
    }
    let current = true;
    setFileEntries([]);
    setFileEntriesDir(fileRequest.dir);
    const timer = window.setTimeout(() => {
      const listing = fileTargetSlug !== undefined && fileTargetHost !== undefined
        ? listPaddlerEntries(fileTargetHost, fileTargetSlug, fileRequest.dir)
        : listWorkspaceEntries(sessionId, fileRequest.dir);
      void listing.then(
        (entries) => { if (current) setFileEntries(entries); },
        () => { if (current) setFileEntries([]); },
      );
    }, 75);
    return () => {
      current = false;
      window.clearTimeout(timer);
    };
  }, [sessionId, file?.start, fileRequest?.dir, listWorkspaceEntries, listPaddlerEntries, fileTargetHost, fileTargetSlug]);

  // Re-arm the popup (and reset the highlighted row) whenever the token itself
  // changes — a fresh "/" or continued typing should reopen it even if the
  // previous token was dismissed with Escape.
  useEffect(() => {
    setSel(0);
    setDismissed(false);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [slash?.start, slash?.query, file?.start, file?.query, agentToken?.start, agentToken?.query, newRepoSessionToken?.start, newRepoSessionToken?.query, paddlerToken?.start, paddlerToken?.query, newPaddlerSessionToken?.start, newPaddlerSessionToken?.query]);

  const updateCaret = (el: HTMLTextAreaElement) => setCaret(el.selectionStart ?? 0);

  // Replaces token with insertion and puts the caret after it. Returns the new text.
  const replaceToken = (token: { start: number; end: number }, insertion: string): string => {
    const next = text.slice(0, token.start) + insertion + text.slice(token.end);
    setText(next);
    const pos = token.start + insertion.length;
    setCaret(pos);
    requestAnimationFrame(() => {
      const el = inputRef.current;
      if (el) {
        el.focus();
        el.setSelectionRange(pos, pos);
      }
    });
    return next;
  };

  const applyCompletion = (completion: typeof completionMatches[number] | undefined) => {
    if (!completion) return;
    if (completion.kind === 'command') {
      if (slash) replaceToken(slash, `/${completion.command.name} `);
      return;
    }
    if (completion.kind === 'file') {
      if (!file) return;
      const { entry } = completion;
      const path = `${entry.path}${entry.isDir ? '/' : ''}`;
      // Quotes make the path unambiguous to the agent when it contains a space.
      // Escape the two characters meaningful inside a double-quoted path too,
      // since POSIX filenames may legally contain either one.
      const mentionPath = /\s/.test(path) ? `"${path.replace(/([\\"])/g, '\\$1')}"` : path;
      replaceToken(file, `@${mentionPath}${entry.isDir ? '' : ' '}`);
      return;
    }
    if (completion.kind === 'invite') {
      if (file) setInviteDialog({ kind: completion.action, target: completion.target, token: file });
      return;
    }
    // An agent reference, or a bare mention prefix (keeping the popup open on
    // the next completion stage).
    const token = newRepoSessionToken ?? newPaddlerSessionToken ?? paddlerToken ?? agentToken ?? file;
    if (!token) return;
    replaceToken(token, completion.kind === 'agent' ? `${completion.candidate.ref} ` : completion.kind === 'agent-hint' ? completion.prefix : completion.insertion);
  };

  // Before sending draft: true when it still names an `@ad-hoc-peer` without an
  // invite, which means nothing to the agent. Opens the redeem dialog, and
  // calls resume with the new text once an invite is redeemed or created.
  const redeemPending = (draft: string, resume: (text: string) => void): boolean => {
    const token = findBareAdHocPeer(draft);
    const target = token && inviteTarget();
    if (!token || !target) return false;
    setInviteDialog({ kind: 'redeem', target, token, resume });
    return true;
  };

  // Takes a pasted invite ticket to the redeem dialog, keeping its secret out
  // of the text; true when the paste was consumed. The linked agent's mention
  // goes where `@ad-hoc-peer` stands, else where the ticket was pasted.
  const handlePaste = (e: React.ClipboardEvent<HTMLTextAreaElement>): boolean => {
    const ticket = pastedInviteTicket(e.clipboardData.getData('text/plain'));
    const target = ticket && inviteTarget();
    if (!ticket || !target) return false;
    e.preventDefault();
    const { selectionStart: start, selectionEnd: end } = e.currentTarget;
    setInviteDialog({ kind: 'redeem', target, token: findBareAdHocPeer(text) ?? { start, end }, ticket });
    return true;
  };

  // Handles the popup's navigation keys; true when the key was consumed.
  const handleKeyDown = (e: React.KeyboardEvent<HTMLTextAreaElement>): boolean => {
    if (e.key === 'Escape' && (showMatches || loadingHost)) {
      e.preventDefault();
      e.stopPropagation();
      setDismissed(true);
      return true;
    }
    if (!showMatches) return false;
    if (e.key === 'ArrowDown') {
      e.preventDefault();
      setSel((i) => Math.min(completionMatches.length - 1, i + 1));
      return true;
    }
    if (e.key === 'ArrowUp') {
      e.preventDefault();
      setSel((i) => Math.max(0, i - 1));
      return true;
    }
    if (e.key === 'Enter' || e.key === 'Tab') {
      e.preventDefault();
      applyCompletion(completionMatches[sel]);
      return true;
    }
    return false;
  };

  const matches = showMatches || loadingHost ? (
    <div className={popupClassName}>
      {loadingHost && (
        <div className="slash-status" role="status">
          <span className="spinner small" aria-hidden="true" />
          Loading {newRepoSessionQuery?.profile === undefined ? 'repositories' : 'profiles'} from {loadingHost.label}…
        </div>
      )}
      {showMatches && completionMatches.map((completion, i) => (
        <div
          key={completion.kind === 'command' ? completion.command.name : completion.kind === 'agent' ? completion.candidate.session.id : completion.kind === 'agent-hint' ? completion.prefix : completion.kind === 'invite' ? `invite:${completion.action}` : completion.kind === 'reference' ? completion.key : completion.entry.path}
          className={`slash-row${i === sel ? ' sel' : ''}`}
          onMouseEnter={() => setSel(i)}
          onMouseDown={(e) => {
            e.preventDefault();
            applyCompletion(completion);
          }}
        >
          {completion.kind === 'command' ? <>
            <span className="name">/{completion.command.name}</span>
            {completion.command.input && <span className="hint">{completion.command.input}</span>}
            {completion.command.description && <span className="desc">{completion.command.description}</span>}
          </> : completion.kind === 'agent' ? <>
            <span className="name">@{completion.candidate.session.name || completion.candidate.session.id}</span>
            <span className="hint">{completion.candidate.host}</span>
            <span className="desc">{[completion.candidate.session.workspace.repo, completion.candidate.session.status].filter(Boolean).join(' · ')}</span>
          </> : completion.kind === 'agent-hint' ? <>
            <span className="name">{completion.prefix.slice(1)}</span>
            <span className="desc">{completion.desc}</span>
          </> : completion.kind === 'invite' ? <>
            <span className="name">{AD_HOC_PEER_TOKEN.slice(1)}</span>
            <span className="hint">{completion.hint}</span>
            <span className="desc" title={completion.desc}>{completion.desc}</span>
          </> : completion.kind === 'reference' ? <>
            <span className="name">{completion.name}</span>
            {completion.hint && <span className="hint">{completion.hint}</span>}
            {completion.desc && <span className="desc" title={completion.desc}>{completion.desc}</span>}
          </> : <>
            <span className="name">@{completion.entry.path}{completion.entry.isDir ? '/' : ''}</span>
            <span className="desc">{completion.entry.isDir ? 'folder' : 'file'}</span>
          </>}
        </div>
      ))}
    </div>
  ) : null;

  // Puts insertion where an invite dialog was opened from. The dialog covers
  // the field, so the text is as it was on opening. Takes in a following
  // space, to leave the caret past a mention rather than completing it.
  const replaceInviteToken = ({ start, end }: { start: number; end: number }, insertion: string) =>
    replaceToken({ start, end: text[end] === ' ' ? end + 1 : end }, insertion);
  const closeInviteDialog = () => {
    setInviteDialog(null);
    setDismissed(true);
  };
  // After this dialog is gone: the text may name another peer, which opens it again.
  const resumeSend = (next: string) => {
    const resume = inviteDialog?.resume;
    if (resume) setTimeout(() => resume(next));
  };
  const popup = <>
    {matches}
    {inviteDialog?.kind === 'create' && <CreateInviteDialog
      target={inviteDialog.target}
      note={inviteDialog.resume
        ? 'Your message goes out when the ticket is redeemed.'
        : `${AD_HOC_PEER_TOKEN} in your text stands for their agent. Send the text whenever you like: it goes out when the ticket is redeemed.`}
      onClose={(created) => {
        // The mention gets the agent's name when the ticket is redeemed.
        if (created) resumeSend(replaceInviteToken(inviteDialog.token, `${inviteMention(created.id)} `));
        closeInviteDialog();
      }}
    />}
    {inviteDialog?.kind === 'redeem' && <RedeemInviteDialog
      target={inviteDialog.target}
      initialTicket={inviteDialog.ticket}
      onRedeemed={(invite) => {
        const { token } = inviteDialog;
        // A ticket may be pasted right after a word; a mention needs a space.
        const gap = token.start > 0 && !/\s/.test(text[token.start - 1]) ? ' ' : '';
        if (invite.peer?.ref) resumeSend(replaceInviteToken(token, `${gap}${invite.peer.ref} `));
      }}
      onCreateInstead={inviteDialog.resume && (() => setInviteDialog({ ...inviteDialog, kind: 'create' }))}
      onClose={closeInviteDialog}
    />}
  </>;

  return { popup, handleKeyDown, handlePaste, updateCaret, setCaret, dismiss: () => setDismissed(true), redeemPending };
}

// A plain textarea with `@` file and agent completion, for annotation
// comments (they reach the agent as prompt text, so the same mentions apply).
export function MentionTextarea({ sessionId, value, onValueChange, onKeyDown, ...props }: {
  sessionId: string;
  value: string;
  onValueChange: (value: string) => void;
} & Omit<React.TextareaHTMLAttributes<HTMLTextAreaElement>, 'value' | 'onChange'>) {
  const ref = useRef<HTMLTextAreaElement>(null);
  const mention = useMentionCompletion({ sessionId, text: value, setText: onValueChange, inputRef: ref, popupClassName: 'slash-popup mention-popup' });
  return (
    <div className="mention-textarea">
      <textarea
        {...props}
        ref={ref}
        value={value}
        onChange={(e) => {
          onValueChange(e.target.value);
          mention.updateCaret(e.target);
        }}
        onClick={(e) => mention.updateCaret(e.currentTarget)}
        onKeyUp={(e) => mention.updateCaret(e.currentTarget)}
        onPaste={mention.handlePaste}
        onKeyDown={(e) => {
          if (!mention.handleKeyDown(e)) onKeyDown?.(e);
        }}
      />
      {mention.popup}
    </div>
  );
}
