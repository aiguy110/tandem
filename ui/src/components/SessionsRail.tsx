import { Fragment, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import type { CSSProperties, ReactElement } from 'react';
import { createPortal } from 'react-dom';
import { usePresence, useValuePresence } from '../transitions';
import { LOCAL_HOST_ID, isLocalHost, useStore, rankedOrder, agentBadge, maxSeverity, railDescendants, sessionForest, sessionPaddlers, subagentChildrenFolded, buildExplanation } from '../store';
import type { NotifSeverity, RailNode, SessionPaddler } from '../store';
import type { PendingSpawn, SessionView } from '../store';
import type { AgentWaitingOn, ClosePreview, FederationHost, SessionBuild, SubagentInfo } from '../wire';
import { hostLabel } from '../paddlers';
import { addressLabel, addressOf, findAgentByAddress, formatElapsed } from '../messaging';
import { usesSoftKeyboard } from '../mobile';
import { dockOrder, dockedBlock, linkGroups, railHost } from '../linkGroups';
import type { LinkPeer } from '../linkGroups';
import { startRailDragScroll } from '../railDragScroll';
import { PaddlersSection } from './PaddlersSection';

// How long after a message is delivered its link still shows the pulse; a row
// mounted later (host expanded, rail reopened) must not replay an old one.
const LINK_PULSE_MS = 1500;

// Badge color per severity, matching the Notifications panel (red > yellow > green).
const SEVERITY_CLASS: Record<NotifSeverity, string> = {
  success: 'sev-success',
  attention: 'sev-attention',
  failure: 'sev-failure',
};

// A delete slower than this gets its timeline reported to the daemon log.
const SLOW_DELETE_MS = 3000;
// How long the .app grid takes to open or close a rail (styles.css).
const RAIL_SLIDE_MS = 225;

// Left rail — the orchestra. One row per agent in the order arranged by the
// user, with subagent child sessions nested under their parent. Click =
// focus; drag = reorder (top-level sessions only).
export function SessionsRail({ onResizeStart }: { onResizeStart?: (clientX: number) => void }) {
  const order = useStore(rankedOrder);
  const agents = useStore((s) => s.sessions);
  const hosts = useStore((s) => s.hosts);
  const focusedId = useStore((s) => s.focusedId);
  const focus = useStore((s) => s.focus);
  const pendingSpawns = useStore((s) => s.pendingSpawns);
  const focusedSpawnId = useStore((s) => s.focusedSpawnId);
  const focusSpawn = useStore((s) => s.focusSpawn);
  const dismissPendingSpawn = useStore((s) => s.dismissPendingSpawn);
  const reorderAgent = useStore((s) => s.reorderAgent);
  const markAgentUnread = useStore((s) => s.markAgentUnread);
  const setPane = useStore((s) => s.setPane);
  const setDraft = useStore((s) => s.setDraft);
  const getClosePreview = useStore((s) => s.getClosePreview);
  const closeAgent = useStore((s) => s.closeAgent);
  const reportClientDiag = useStore((s) => s.reportClientDiag);
  const renameAgent = useStore((s) => s.renameAgent);
  const resolveNameSuggestion = useStore((s) => s.resolveNameSuggestion);
  const generateAgentName = useStore((s) => s.generateAgentName);
  const handOffAgent = useStore((s) => s.handOffAgent);
  const forkSession = useStore((s) => s.forkSession);
  const restartHarness = useStore((s) => s.restartHarness);
  const promoteToPaddler = useStore((s) => s.promoteToPaddler);
	const openSpawnAtHost = useStore((s) => s.openSpawnAtHost);
	const openFleetAtHost = useStore((s) => s.openFleetAtHost);
	const openHostMetrics = useStore((s) => s.openHostMetrics);
	const collapsed = useStore((s) => s.sessionsRailCollapsed);
  const toggleCollapsed = useStore((s) => s.toggleSessionsRail);
  const subagentFolds = useStore((s) => s.subagentFolds);
  const toggleSubagentFold = useStore((s) => s.toggleSubagentFold);
  const linkPulses = useStore((s) => s.linkPulses);
  const paddlersByHost = useStore((s) => s.paddlersByHost);
  const paddlerOf = useMemo(() => sessionPaddlers(agents, paddlersByHost), [agents, paddlersByHost]);
  const deleteAgentLink = useStore((s) => s.deleteAgentLink);
  const storedOrder = useStore((s) => s.order);
  // Subagent children render under their parent, so only top-level sessions
  // are grouped, counted, and reordered.
  const forest = sessionForest(agents, order);
  const nodes = new Map(forest.map((node) => [node.id, node]));
  const rootIds = forest.map((node) => node.id);
  // Keep the familiar uninterrupted rail until federation has at least one
  // accepted/known child. Once it does, every group (including local) has a
  // labeled divider so the placement of remote controls is unambiguous.
  // A host update can briefly replace the host list before the parent has
  // refreshed it. Keep grouping whenever a retained session belongs to a
  // remote host, rather than flattening those sessions into the local rail
  // during that gap. `groupedAgentRows` deliberately renders an unknown host
  // as offline, using its last reported name from the session.
  const federationGrouping = hosts.some((host) => !host.local && ['connected', 'accepted', 'offline'].includes(host.status ?? ''))
    || Object.values(agents).some((agent) => !isLocalHost(agent.hostId));
  // Messaging links group top-level sessions; members on one host dock
  // together in the rail (docs/ui.md "Linked sessions").
  const { groupOf, peersOf } = linkGroups(agents, hosts);
  const hostOf = (id: string) => railHost(agents[id]);
  const displayedGroups = (federationGrouping
    ? groupedAgentRows(rootIds, agents, hosts)
    : [{ hostId: 'all', label: '', local: true, link: null, ids: rootIds }]
  ).map((group) => ({ ...group, ids: dockOrder(group.ids, groupOf, hostOf) }));
  const blockOf = (id: string, ids: string[]) => dockedBlock(id, ids, groupOf, hostOf);
  // Paddlers sit under their host's header; without host grouping (or before
  // the local host has a group) the local list sits under the rail head.
  const localGroupShown = federationGrouping && displayedGroups.some((group) => group.local);
  // The rail shows each group docked from the moment it forms; persist that
  // order so unlinking later leaves the members where they are. Only the local
  // daemon's order is ours to write: a remote host's order arrives in its own
  // snapshot, so its groups are docked at render time alone. The stored order
  // is used, not the ranked one, so a member floated up while blocked does
  // not drag its group up for good.
  const persistedDock = useRef('');
  useEffect(() => {
    const ids = storedOrder.filter((id) => agents[id] && isLocalHost(agents[id].hostId) && !agents[id].parentId && !agents[id].subagent);
    const docked = dockOrder(ids, groupOf, hostOf);
    const signature = docked.join('\n');
    // A refused reorder would otherwise retry on every render.
    if (signature === ids.join('\n') || signature === persistedDock.current) return;
    persistedDock.current = signature;
    for (let i = 1; i < docked.length; i++) {
      const [previous, id] = [docked[i - 1], docked[i]];
      if (!groupOf.has(id) || groupOf.get(previous) !== groupOf.get(id)) continue;
      if (ids.indexOf(id) === ids.indexOf(previous) + 1) continue;
      ids.splice(ids.indexOf(id), 1);
      ids.splice(ids.indexOf(previous) + 1, 0, id);
      reorderAgent(id, previous, true);
    }
  });
  const [hoveredId, setHoveredId] = useState<string | null>(null);
  const [collapsedHosts, setCollapsedHosts] = useState(() => loadIdSet(COLLAPSED_HOSTS_KEY));
  // A host the user just expanded, scrolled into view once its rows render.
  const expandedHost = useRef<string | null>(null);
  const toggleHostCollapsed = (hostId: string) => {
    if (collapsedHosts.has(hostId)) expandedHost.current = hostId;
    setCollapsedHosts((previous) => toggleIdSet(previous, hostId, COLLAPSED_HOSTS_KEY));
  };
  // Each host's Sessions list folds on its own, like its Paddlers list.
  const [collapsedSessions, setCollapsedSessions] = useState(() => loadIdSet(COLLAPSED_SESSIONS_KEY));
  // Keep the full dock alive until the grid has finished contracting, so its
  // contents stay clipped by the shrinking dock rather than disappearing at
  // the start of the transition.
  const { mounted: expandedMounted, closing: railClosing } = usePresence(!collapsed, RAIL_SLIDE_MS);
  // When the rail last went from collapsed to open.
  const openedAt = useRef(-Infinity);
  const wasCollapsed = useRef(collapsed);
  useLayoutEffect(() => {
    if (wasCollapsed.current && !collapsed) openedAt.current = performance.now();
    wasCollapsed.current = collapsed;
  }, [collapsed]);
  const [pendingConfirmation, setConfirmation] = useState<{ id: string; preview: ClosePreview; forceReason?: string } | null>(null);
  // Hold the dialog on screen while it animates away.
  const { rendered: confirmation, closing: confirmClosing } = useValuePresence(pendingConfirmation);
  const [deleteWorktree, setDeleteWorktree] = useState(true);
  const [deinitSubmodules, setDeinitSubmodules] = useState(false);
  const [closeError, setCloseError] = useState('');
  // Rows whose delete has been requested but not yet confirmed by the daemon.
  // They are greyed immediately so a slow link doesn't look like a dead button.
  const [deleting, setDeleting] = useState<ReadonlySet<string>>(new Set());
  const setRowDeleting = (id: string, on: boolean) => setDeleting((previous) => {
    if (previous.has(id) === on) return previous;
    const next = new Set(previous);
    if (on) next.add(id);
    else next.delete(id);
    return next;
  });
  // A resumed session reuses its ID. Do not let a completed deletion disable
  // that new row, even when removal arrives before the close acknowledgement.
  useEffect(() => {
    setDeleting((previous) => {
      const next = new Set([...previous].filter((id) => agents[id]));
      return next.size === previous.size ? previous : next;
    });
  }, [agents]);
  const [draggedId, setDraggedId] = useState<string | null>(null);
  const [dropTarget, setDropTarget] = useState<{ id: string; after: boolean } | null>(null);
  const [contextMenuDismissal, setContextMenuDismissal] = useState<{ id: string; token: number } | null>(null);
  const dismissContextMenuAfterReorder = (id: string) => {
    setContextMenuDismissal((previous) => ({ id, token: (previous?.token ?? 0) + 1 }));
  };
  // A drop rewrites the order and React repaints every affected row in its new
  // place in one frame, which reads as the cards teleporting. FLIP the rail
  // instead: measure where the rows sit before the reorder, then after the
  // commit put each one back where it was and let it slide to where it landed.
  // The dragged card is excluded: the pointer already carried it to the crack
  // it was released at, so sliding it would mean snapping it back first.
  const rowNodes = useRef(new Map<string, HTMLDivElement>());
  const rowTops = useRef<Map<string, number> | null>(null);
  const pendingRemoval = useRef<{ id: string; tops: Map<string, number> } | null>(null);
  const registerRow = (id: string) => (node: HTMLDivElement | null) => {
    if (node) rowNodes.current.set(id, node);
    else rowNodes.current.delete(id);
  };
  const captureRowTops = (excluded: string[]) => {
    const tops = new Map<string, number>();
    for (const [id, node] of rowNodes.current) {
      if (!excluded.includes(id)) tops.set(id, node.getBoundingClientRect().top);
    }
    rowTops.current = tops;
  };
  const captureRemovalTops = (removedId: string) => {
    pendingRemoval.current = {
      id: removedId,
      tops: new Map([...rowNodes.current].map(([id, node]) => [id, node.getBoundingClientRect().top])),
    };
  };
  // A session opened from elsewhere (a notification, a cross-host link chip)
  // is shown in the rail: its host and Sessions sections open if folded
  // (the store already reopened folded subagent parents), then once that
  // render has mounted its row the rail scrolls to it and pulses it.
  const railReveal = useStore((s) => s.railReveal);
  const revealInRail = useStore((s) => s.revealInRail);
  const revealPeer = (id: string) => {
    focus(id);
    revealInRail(id);
  };
  const [revealId, setRevealId] = useState<string | null>(null);
  // A request made before this rail mounted is stale; only later ones reveal.
  const handledReveal = useRef(railReveal?.nonce);
  useEffect(() => {
    if (!railReveal || railReveal.nonce === handledReveal.current) return;
    handledReveal.current = railReveal.nonce;
    if (!agents[railReveal.id]) return;
    let root = railReveal.id;
    const seen = new Set([root]);
    for (let parent = agents[root].parentId; parent && agents[parent] && !seen.has(parent); parent = agents[parent].parentId) {
      seen.add(parent);
      root = parent;
    }
    const groupId = displayedGroups.find((group) => group.ids.includes(root))?.hostId;
    const reopen = (key: string) => (previous: Set<string>) => {
      if (!groupId || !previous.has(groupId)) return previous;
      const next = new Set(previous);
      next.delete(groupId);
      try { localStorage.setItem(key, JSON.stringify([...next])); } catch { /* storage unavailable */ }
      return next;
    };
    setCollapsedHosts(reopen(COLLAPSED_HOSTS_KEY));
    setCollapsedSessions(reopen(COLLAPSED_SESSIONS_KEY));
    setRevealId(railReveal.id);
    // Only a new request reveals; later renders must not re-run it.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [railReveal]);
  // Cancels the in-flight reveal's pending pulse: a newer reveal or unmount.
  const cancelReveal = useRef<(() => void) | null>(null);
  useEffect(() => () => cancelReveal.current?.(), []);
  useLayoutEffect(() => {
    // A rail that is just opening mounts its rows on the next render.
    if (!revealId || (!collapsed && !expandedMounted)) return;
    setRevealId(null);
    cancelReveal.current?.();
    cancelReveal.current = null;
    const reveal = (instant: boolean) => {
      const row = rowNodes.current.get(revealId);
      const scroller = scrollerRef.current;
      cancelReveal.current = row && scroller ? scrollRowIntoView(scroller, row, headRef.current, instant) : null;
    };
    // Rows reflow while the rail slides open, so measure once it has settled.
    // It opens at the top of the list, a place the user was not looking at, so
    // jump to the row rather than scrolling past everything above it.
    const settling = openedAt.current + RAIL_SLIDE_MS - performance.now();
    if (settling <= 0) {
      reveal(false);
      return;
    }
    const timer = window.setTimeout(() => reveal(true), settling);
    cancelReveal.current = () => window.clearTimeout(timer);
  }, [revealId, collapsed, expandedMounted]);
  // Layout, not paint: the rows have to be displaced before the browser has a
  // chance to show them in their new places. Runs after every render but only
  // does anything when a drop or completed deletion asked for it.
  useLayoutEffect(() => {
    let tops = rowTops.current;
    rowTops.current = null;
    // Closing a session is asynchronous, so its snapshot cannot use the
    // one-render handoff used by reorder. Retain it until the target row really
    // disappears, then FLIP every surviving row into its new position.
    const removal = pendingRemoval.current;
    if (!tops && removal && !rowNodes.current.has(removal.id)) {
      tops = removal.tops;
      pendingRemoval.current = null;
    }
    if (!tops) return;
    if (window.matchMedia?.('(prefers-reduced-motion: reduce)').matches) return;
    for (const [id, node] of rowNodes.current) {
      const was = tops.get(id);
      if (was === undefined || typeof node.animate !== 'function') continue;
      const delta = was - node.getBoundingClientRect().top;
      if (!delta) continue;
      node.animate(
        [{ transform: `translateY(${delta}px)` }, { transform: 'translateY(0)' }],
        { duration: 195, easing: 'cubic-bezier(.2, .8, .2, 1)' },
      );
    }
  });
  // Host dividers stack below the (already sticky) rail head and above the
  // rail's bottom edge, so the rail publishes the head's and a divider's
  // measured heights for their CSS `top`/`bottom` offsets to key off.
  const scrollerRef = useRef<HTMLDivElement | null>(null);
  const headRef = useRef<HTMLDivElement | null>(null);
  // Ends the edge scrolling of the row drag in progress, if any.
  const stopDragScroll = useRef<(() => void) | null>(null);
  useEffect(() => () => stopDragScroll.current?.(), []);
  useEffect(() => {
    const scroller = scrollerRef.current;
    const head = headRef.current;
    if (!scroller || !head) return;
    const divider = scroller.querySelector<HTMLElement>('.session-host-divider');
    const sync = () => {
      scroller.style.setProperty('--rail-head-h', `${head.offsetHeight}px`);
      if (divider) scroller.style.setProperty('--host-divider-h', `${divider.offsetHeight}px`);
    };
    sync();
    if (typeof ResizeObserver === 'undefined') return;
    const observer = new ResizeObserver(sync);
    observer.observe(head);
    if (divider) observer.observe(divider);
    return () => observer.disconnect();
  }, [expandedMounted, federationGrouping]);

  useLayoutEffect(() => {
    const hostId = expandedHost.current;
    expandedHost.current = null;
    const scroller = scrollerRef.current;
    if (!hostId || !scroller) return;
    const group = [...scroller.querySelectorAll<HTMLElement>('.session-host-group[data-host-id]')].find((el) => el.dataset.hostId === hostId);
    if (group) scrollGroupIntoView(scroller, group, headRef.current);
  });

  // Folding a host or one of its lists moves everything below it, restacks the
  // sticky host dividers, and may scroll the rail. Each rail block is FLIPped
  // from where it was drawn to its new place so the user can follow it; content
  // that just appeared travels with the block before it and fades in. The
  // "before" is taken in the capture phase, ahead of the toggle's own handler;
  // React commits (and the expand scroll runs) before the next frame, so the
  // "after" is measured in requestAnimationFrame, before anything is painted.
  // PaddlersSection folds itself, so a rail effect would not see its render.
  const foldAnimations = useRef<Animation[]>([]);
  const animateFold = (target: EventTarget) => {
    const scroller = scrollerRef.current;
    if (!scroller || !(target instanceof Element) || !target.closest('.session-host-divider, .rail-subhead-toggle')) return;
    if (window.matchMedia?.('(prefers-reduced-motion: reduce)').matches) return;
    const before = new Map(railBlocks(scroller).map((block) => [block, block.getBoundingClientRect().top]));
    requestAnimationFrame(() => {
      for (const animation of foldAnimations.current) animation.cancel();
      foldAnimations.current = [];
      let carried: number | null = null;
      for (const block of railBlocks(scroller)) {
        const top = block.getBoundingClientRect().top;
        const was = before.get(block);
        if (was !== undefined) carried = was - top;
        if (typeof block.animate !== 'function' || (was !== undefined && Math.abs(was - top) < 1)) continue;
        const from: Keyframe = { transform: `translateY(${carried ?? 0}px)` };
        const to: Keyframe = { transform: 'translateY(0)' };
        if (was === undefined) {
          from.opacity = 0;
          to.opacity = 1;
        }
        foldAnimations.current.push(block.animate([from, to], { duration: 240, easing: 'cubic-bezier(.2, .8, .2, 1)' }));
      }
    });
  };

  const requestDelete = async (id: string) => {
    setCloseError('');
    setRowDeleting(id, true);
    const startedAt = performance.now();
    try {
      const preview = await getClosePreview(id);
      const previewMs = Math.round(performance.now() - startedAt);
      // A shared worktree always warrants the dialog: the user needs to be told
      // the checkout is staying behind, and who is still in it.
      if (!preview.notGitRepo && !preview.uncommitted && !preview.unmerged && !preview.cohabitants?.length && !preview.leftoverModules?.length) {
        captureRemovalTops(id);
        const result = await closeAgent(id, false, true);
        const totalMs = Math.round(performance.now() - startedAt);
        if (totalMs >= SLOW_DELETE_MS) {
          reportClientDiag({ kind: 'slow_action', command: 'delete_session', latencyMs: totalMs, detail: `preview=${previewMs}ms close=${totalMs - previewMs}ms` });
        }
        if (result.error?.startsWith('submodules_block_worktree_removal')) {
          setRowDeleting(id, false);
          setDeleteWorktree(true);
          setDeinitSubmodules(true);
          setConfirmation({ id, preview });
        } else if (result.error?.startsWith('orphaned_worktree')) {
          // The preview can still look clean when the checkout's recorded parent
          // repository has disappeared. Teardown is the first operation that
          // detects that condition, so recover by offering the same explicit
          // force-confirmation used for other destructive closes.
          setRowDeleting(id, false);
          setDeleteWorktree(true);
          setDeinitSubmodules(false);
          setConfirmation({ id, preview, forceReason: result.error.replace(/^orphaned_worktree:\s*/, '') });
        } else if (result.error) {
          setRowDeleting(id, false);
          pendingRemoval.current = null;
          setCloseError(result.error);
        }
        setRowDeleting(id, false);
        return;
      }
      setRowDeleting(id, false);
      setDeleteWorktree(preview.kind !== 'existing');
      setDeinitSubmodules((preview.submodules?.length ?? 0) > 0);
      setConfirmation({ id, preview });
    } catch (error) {
      setRowDeleting(id, false);
      setCloseError((error as Error).message);
    }
  };

  // Every crack between two rows has two equivalent descriptions — "after the
  // row above" and "before the row below" — which the pointer flips between as
  // it crosses a row boundary, painting the indicator a few pixels apart for
  // what is one and the same destination. Collapse each crack to a single
  // canonical description so the line holds still, and return null for the two
  // cracks the dragged row already borders: those drops are no-ops, so
  // promising them with a line is what makes a release look like it was
  // ignored. Reordering is meaningful only within a host group, since the rail
  // re-groups by host on every render and a cross-group move would leave the
  // card exactly where it was. Linked sessions move as one docked block, and
  // nothing lands inside another block: a crack within one snaps to its edge.
  const resolveDrop = (targetId: string, after: boolean): { id: string; after: boolean } | null => {
    if (!draggedId) return null;
    const ids = displayedGroups.find((group) => group.ids.includes(targetId))?.ids;
    if (!ids?.includes(draggedId)) return null;
    const block = blockOf(draggedId, ids);
    if (block.includes(targetId)) return null;
    const target = blockOf(targetId, ids);
    const insertion = ids.indexOf(after ? target.at(-1)! : target[0]) + (after ? 1 : 0);
    const from = ids.indexOf(block[0]);
    if (insertion === from || insertion === from + block.length) return null;
    const below = ids[insertion];
    return below ? { id: below, after: false } : { id: ids[insertion - 1], after: true };
  };

  // The strip below the last group drops onto the end of the dragged session's
  // own group, for the same reason cross-group drops are refused above.
  const dropAtEnd = (): { id: string; after: boolean } | null => {
    if (!draggedId) return null;
    const ids = displayedGroups.find((group) => group.ids.includes(draggedId))?.ids;
    const lastId = ids?.at(-1);
    return ids && lastId && !blockOf(draggedId, ids).includes(lastId) ? { id: lastId, after: true } : null;
  };

  const draggedBlock = draggedId ? blockOf(draggedId, displayedGroups.find((group) => group.ids.includes(draggedId))?.ids ?? [draggedId]) : [];
  // Move the dragged session's whole docked block: its first member to the
  // drop, then each next member straight after the one before it.
  const dropBlock = (drop: { id: string; after: boolean } | null) => {
    if (draggedId && drop) {
      captureRowTops(draggedBlock);
      reorderAgent(draggedBlock[0], drop.id, drop.after);
      for (let i = 1; i < draggedBlock.length; i++) reorderAgent(draggedBlock[i], draggedBlock[i - 1], true);
      dismissContextMenuAfterReorder(draggedId);
    }
    setDraggedId(null);
    setDropTarget(null);
  };

  const now = Date.now();
  // The link decoration of one top-level row docked in `block`.
  const rowLink = (id: string, block: string[]): RowLink | undefined => {
    const group = groupOf.get(id);
    if (!group) return undefined;
    const host = hostOf(id);
    const peers = peersOf.get(id) ?? [];
    // Touch has no hover, so the selected row picks out its peers instead.
    const pointed = hoveredId ?? (usesSoftKeyboard() ? focusedId : null);
    const hovered = pointed && groupOf.get(pointed) === group ? pointed : null;
    const toHovered = hovered && hovered !== id ? peers.find((peer) => peer.id === hovered) : undefined;
    const pulse = [...linkPulses].reverse().find((entry) => (entry.from === id || entry.to === id) && now - entry.at < LINK_PULSE_MS);
    const counterpart = pulse && (pulse.from === id ? pulse.to : pulse.from);
    return {
      color: group.color,
      first: block[0] === id,
      last: block.at(-1) === id,
      state: !hovered ? null : hovered === id ? 'focus' : toHovered ? 'peer' : 'dim',
      toHovered: toHovered && { ...toHovered, name: agents[hovered!]?.name ?? '' },
      remote: peers
        .filter((peer) => agents[peer.id] && hostOf(peer.id) !== host)
        .map((peer) => ({ ...peer, name: agents[peer.id].name, host: agents[peer.id].hostName || hostOf(peer.id) })),
      pulse: pulse && counterpart ? { at: pulse.at, remote: hostOf(counterpart) !== host } : undefined,
      onHover: (on) => setHoveredId((previous) => (on ? id : previous === id ? null : previous)),
      onFocusPeer: revealPeer,
      // Only unlink the concrete session pairs drawn in this group.
      onUnlink: async () => {
        const self = addressOf(agents[id], hosts);
        const pending = [];
        for (const peer of peers) {
          if (peer.receives) pending.push(deleteAgentLink(id, addressOf(agents[peer.id], hosts), 'session'));
          if (peer.sends) pending.push(deleteAgentLink(peer.id, self, 'session'));
        }
        const results = await Promise.all(pending);
        return { error: results.find((result) => result.error)?.error };
      },
    };
  };

  const promptForCommitMerge = (id: string) => {
    setConfirmation(null);
    focus(id);
    setPane('chat');
    const target = agents[id]?.workspace.targetRef;
    setDraft(id, target
      ? `commit your changes and merge back into ${target.replace(/^refs\/heads\//, '').replace(/^refs\/remotes\//, '')}`
      : 'commit your changes and merge back into the integration target branch');
    requestAnimationFrame(() => requestAnimationFrame(() => {
      const textarea = [...document.querySelectorAll<HTMLTextAreaElement>('[data-prompt-agent]')].find((el) => el.dataset.promptAgent === id);
      textarea?.focus();
      textarea?.setSelectionRange(textarea.value.length, textarea.value.length);
    }));
  };

  // A session row followed, unless folded, by its subagent children (each
  // recursively with its own). Children are read-only: no drag, no
  // lifecycle actions.
  const renderNode = (node: RailNode, link?: RowLink): ReactElement => {
    const id = node.id;
    const agent = agents[id];
    const child = !!(agent.parentId || agent.subagent);
    const folded = node.children.length > 0 && subagentChildrenFolded(node, focusedId, subagentFolds);
    let fold: SubagentFold | undefined;
    if (node.children.length > 0) {
      const descendants = railDescendants(node);
      const badges = folded ? descendants.map((descendant) => agentBadge(agents[descendant])) : [];
      fold = {
        folded,
        count: descendants.length,
        rollupCount: badges.reduce((sum, badge) => sum + badge.count, 0),
        rollupSeverity: maxSeverity(badges.flatMap((badge) => (badge.severity ? [badge.severity] : []))),
        onToggle: () => toggleSubagentFold(id),
      };
    }
    // A child is wrapped with its own subtree so the rail can draw the branch
    // line from its parent down past every earlier sibling's subtree.
    const Wrap = node.depth > 0 ? 'div' : Fragment;
    const wrapProps = node.depth > 0 ? { className: 'session-node', style: { '--rail-depth': node.depth } as CSSProperties } : {};
    return (
      <Wrap key={id} {...wrapProps}>
        <SessionRow
          rowRef={registerRow(id)}
          agent={agent}
          child={child}
          depth={node.depth}
          fold={fold}
          active={id === focusedId}
          deleting={deleting.has(id)}
          onClick={() => focus(id)}
          onMarkUnread={() => markAgentUnread(id)}
          onRename={(name) => renameAgent(id, name)}
          onResolveSuggestion={(accept) => resolveNameSuggestion(id, accept)}
          onGenerateName={() => generateAgentName(id)}
          onDelete={() => void requestDelete(id)}
          onHandOff={() => handOffAgent(id)}
          onFork={() => forkSession(id)}
          onMakePaddler={() => promoteToPaddler(id)}
          onRestartHarness={() => restartHarness(id)}
          dragging={draggedBlock.includes(id)}
          dropPosition={dropTarget?.id === id ? (dropTarget.after ? 'after' : 'before') : null}
          dismissContextMenuToken={contextMenuDismissal?.id === id ? contextMenuDismissal.token : 0}
          link={link}
          paddler={paddlerOf.get(id)}
          onDragStart={() => setDraggedId(id)}
          onDragOver={(after) => setDropTarget(resolveDrop(id, after))}
          onDrop={(after) => dropBlock(resolveDrop(id, after))}
          onDragEnd={() => {
            setDraggedId(null);
            setDropTarget(null);
          }}
        />
        {node.children.length > 0 && !folded && (
          <div className="session-children" role="group" aria-label={`Subagents of ${agent.name}`}>
            {node.children.map((childNode) => renderNode(childNode))}
          </div>
        )}
      </Wrap>
    );
  };

  return (
	<div className={`rail sessions${collapsed ? ' collapsed' : ''}`}>
      {collapsed && !expandedMounted && (
        <button className="rail-toggle" title="Show sessions" onClick={toggleCollapsed}>
          <span className="chevron">›</span>
          <span className="label">Sessions</span>
          {rootIds.length > 0 && <span className="count">{rootIds.length}</span>}
        </button>
      )}
      {expandedMounted && (
      <div
        ref={scrollerRef}
        className={`rail-expanded${railClosing ? ' closing' : ' entering'}`}
        aria-hidden={railClosing}
        onDragStart={(event) => {
          stopDragScroll.current?.();
          stopDragScroll.current = startRailDragScroll(event.currentTarget, headRef.current);
        }}
        onClickCapture={(event) => animateFold(event.target)}
        onKeyDownCapture={(event) => {
          if (event.key === 'Enter' || event.key === ' ') animateFold(event.target);
        }}
      >
      <div
        className="dock-resize-handle dock-resize-handle-right"
        role="separator"
        aria-label="Resize sessions panel"
        aria-orientation="vertical"
        onPointerDown={(event) => {
          event.preventDefault();
          onResizeStart?.(event.clientX);
        }}
      />
      <div ref={headRef} className="rail-head">
        <button className="rail-toggle-btn" title="Collapse sessions" onClick={toggleCollapsed}>
          ‹
        </button>
        <span className="rail-head-label" onClick={toggleCollapsed}>
          Sessions <span className="count">{rootIds.length}</span>
        </span>
      </div>
      {!localGroupShown && <PaddlersSection hostId={LOCAL_HOST_ID} />}
      {pendingSpawns.length > 0 && (
        <section className="session-host-group pending-spawns" aria-label="Starting sessions">
          {pendingSpawns.map((p) => (
            <PendingSpawnRow
              key={p.corrId}
              spawn={p}
              active={p.corrId === focusedSpawnId}
              onClick={() => focusSpawn(p.corrId)}
              onDismiss={() => dismissPendingSpawn(p.corrId)}
            />
          ))}
        </section>
      )}
      {order.length === 0 && !federationGrouping ? (pendingSpawns.length > 0 ? null : (
        <div className="empty">
          No sessions yet.
          <br />
          Press <span className="kbd">C</span> or <b>+ Session</b> to spawn one.
        </div>
      )) : (
        <>
          {displayedGroups.map((group, index) => (
            // Host groups generate no box (display: contents), so every divider
            // sticks against the whole rail: above ones stack at the top, below
            // ones at the bottom, and all hosts stay reachable at any scroll.
            <section className={`session-host-group${federationGrouping ? ' stacked' : ''}`} key={group.hostId} data-host-id={group.hostId}>
              {federationGrouping && (
                <HostHeader
                  group={group}
                  stack={{ above: index, below: displayedGroups.length - 1 - index }}
                  collapsed={collapsedHosts.has(group.hostId)}
                  onToggle={() => toggleHostCollapsed(group.hostId)}
                  onSpawn={() => openSpawnAtHost(group.hostId)}
                  onDetails={() => openFleetAtHost(group.hostId)}
                  onMetrics={() => openHostMetrics(group.hostId)}
                />
              )}
              {federationGrouping && !collapsedHosts.has(group.hostId) && <PaddlersSection hostId={group.local ? LOCAL_HOST_ID : group.hostId} />}
              {!(federationGrouping && collapsedHosts.has(group.hostId)) && (
                <div className="rail-subhead">
                  <button
                    type="button"
                    className={`rail-subhead-toggle${collapsedSessions.has(group.hostId) ? ' collapsed' : ''}`}
                    aria-expanded={!collapsedSessions.has(group.hostId)}
                    onClick={() => setCollapsedSessions((previous) => toggleIdSet(previous, group.hostId, COLLAPSED_SESSIONS_KEY))}
                  >
                    <span className="session-host-chevron">▾</span>
                    Sessions <span className="session-host-count">{group.ids.length}</span>
                  </button>
                  <button
                    type="button"
                    className="paddlers-icon"
                    title={group.label ? `Spawn agent on ${group.label}` : 'Spawn agent'}
                    aria-label={group.label ? `Spawn agent on ${group.label}` : 'Spawn agent'}
                    onClick={() => openSpawnAtHost(group.local ? LOCAL_HOST_ID : group.hostId)}
                  >+</button>
                </div>
              )}
              {!(federationGrouping && collapsedHosts.has(group.hostId)) && !collapsedSessions.has(group.hostId) && group.ids.map((id) => {
                const node = nodes.get(id);
                if (!node) return null;
                if (!groupOf.has(id)) return renderNode(node);
                // The docked block renders once, at its first member, as one card.
                const block = blockOf(id, group.ids);
                if (block[0] !== id) return null;
                return (
                  <div
                    key={`link:${id}`}
                    className={`link-group${block.length > 1 ? ' multi' : ''}`}
                    style={{ '--link-color': `var(--link-${groupOf.get(id)!.color})` } as CSSProperties}
                  >
                    {block.map((member) => {
                      const memberNode = nodes.get(member);
                      return memberNode && renderNode(memberNode, rowLink(member, block));
                    })}
                  </div>
                );
              })}
            </section>
          ))}
          <div
            className={`session-drop-end${draggedId ? ' active' : ''}`}
            aria-hidden="true"
            onDragOver={(event) => {
              event.preventDefault();
              event.dataTransfer.dropEffect = 'move';
              setDropTarget(dropAtEnd());
            }}
            onDrop={(event) => {
              event.preventDefault();
              dropBlock(dropAtEnd());
            }}
          />
        </>
      )}
      {closeError && <div className="rail-close-error">{closeError}</div>}
      </div>
      )}
      {confirmation && agents[confirmation.id] && (
        <div style={{ display: 'contents' }} className={confirmClosing ? 'popup-closing' : undefined}>
        <div className="modal-scrim" onClick={() => setConfirmation(null)}>
          <div className="modal confirm-modal" onClick={(e) => e.stopPropagation()}>
            <div className="confirm-body">
              <div>Delete session <b>{agents[confirmation.id].name}</b>?</div>
              {confirmation.preview.notGitRepo ? (
                <>
                  <section>
                    <strong>Not a git repository</strong>
                    <p>This existing directory will not be deleted. Deleting the session only stops it and removes it from Tandem.</p>
                    <p>Tandem cannot tell whether the directory has any changes.</p>
                  </section>
                  <section>
                    <strong>Directory</strong>
                    <pre className="copyable-path" onClick={(e) => e.stopPropagation()}>{agents[confirmation.id].workspace.cwd}</pre>
                  </section>
                </>
              ) : (
                <>
                  {confirmation.forceReason && (
                    <section>
                      <strong>Orphaned worktree</strong>
                      <p>{confirmation.forceReason}</p>
                      <p>Deleting will force-remove this checkout. Its original repository and branch are already unavailable.</p>
                    </section>
                  )}
                  {confirmation.preview.uncommitted && (
                    <section><strong>Uncommitted changes</strong><pre>{confirmation.preview.uncommitted}</pre></section>
                  )}
                  {confirmation.preview.unmerged && (
                    <section><strong>Unmerged commits</strong><pre>{confirmation.preview.unmerged}</pre></section>
                  )}
                  {confirmation.preview.submodules?.map((submodule) => (
                    <section key={submodule.path}>
                      <strong>Submodule: {submodule.path}</strong>
                      <p>This initialized checkout must be deinitialized before its containing worktree can be removed.</p>
                      <pre>{submoduleSyncSummary(submodule)}</pre>
                      {submodule.uncommitted && <><p>Uncommitted changes will be discarded if you deinitialize this submodule.</p><pre>{submodule.uncommitted}</pre></>}
                      {submodule.untracked && <><p>Untracked files will be discarded if you deinitialize this submodule.</p><pre>{submodule.untracked}</pre></>}
                      {submodule.localCommits && <><p>Local-only commits should be pushed or saved on a named branch before deletion.</p><pre>{submodule.localCommits}</pre></>}
                      {submodule.stashes && <><p>Stashes are deleted with the worktree.</p><pre>{submodule.stashes}</pre></>}
                    </section>
                  ))}
                  {confirmation.preview.leftoverModules?.map((mod) => (
                    <section key={`leftover:${mod.name}`}>
                      <strong>Deinitialized submodule: {mod.name}</strong>
                      <p>No longer checked out, but its repository inside this worktree still holds commits on no remote or stashes. Deleting the worktree deletes them.</p>
                      {mod.localCommits && <pre>{mod.localCommits}</pre>}
                      {mod.stashes && <pre>{mod.stashes}</pre>}
                    </section>
                  ))}
                  {deinitSubmodules && (
                    <section>
                      <strong>Submodule cleanup required</strong>
                      <p>Git cannot remove this worktree while its submodules are initialized. Deleting will run <code>git submodule deinit -f --all</code>, which removes their checkouts and can discard the changes shown above.</p>
                    </section>
                  )}
                  {confirmation.preview.targetRef && (
                    <section><strong>Integration target</strong><pre>{confirmation.preview.targetRef.replace(/^refs\/heads\//, '').replace(/^refs\/remotes\//, '')}{typeof confirmation.preview.ahead === 'number' ? `\n${confirmation.preview.ahead} ahead · ${confirmation.preview.behind ?? 0} behind` : ''}</pre></section>
                  )}
                  {confirmation.preview.cohabitants?.length ? (
                    <section>
                      <strong>Worktree is shared</strong>
                      <p>
                        {confirmation.preview.cohabitants.length === 1 ? 'Session' : 'Sessions'}{' '}
                        <b>{confirmation.preview.cohabitants.join(', ')}</b>{' '}
                        {confirmation.preview.cohabitants.length === 1 ? 'is' : 'are'} still working in{' '}
                        <code>{agents[confirmation.id].workspace.cwd}</code>. Deleting this session leaves the worktree and
                        its branch in place; it is removed with the last session that occupies it.
                      </p>
                    </section>
                  ) : confirmation.preview.kind === 'worktree' && (
                    <label className="delete-worktree-option">
                      <input type="checkbox" checked={deleteWorktree} onChange={(e) => setDeleteWorktree(e.target.checked)} />
                      Delete worktree
                    </label>
                  )}
                </>
              )}
              {confirmation.preview.kind === 'sandbox' && (
                <label className="delete-worktree-option">
                  <input type="checkbox" checked={deleteWorktree} onChange={(e) => setDeleteWorktree(e.target.checked)} />
                  Delete its sandbox files (it cannot be resumed without them)
                </label>
              )}
            </div>
            <div className="foot">
              {!confirmation.preview.notGitRepo && (
                <button className="btn" onClick={() => promptForCommitMerge(confirmation.id)}>
                  Prompt for commit+merge
                </button>
              )}
              <button className="btn success" onClick={() => setConfirmation(null)}>Cancel</button>
              <button
                className="btn danger"
                onClick={async () => {
                  captureRemovalTops(confirmation.id);
                  setRowDeleting(confirmation.id, true);
                  const result = await closeAgent(confirmation.id, deleteWorktree, deleteWorktree, deinitSubmodules);
                  if (result.error?.startsWith('submodules_block_worktree_removal')) {
                    setRowDeleting(confirmation.id, false);
                    setDeinitSubmodules(true);
                    setCloseError('Submodule cleanup is required before this worktree can be removed.');
                  } else if (result.error) {
                    setRowDeleting(confirmation.id, false);
                    pendingRemoval.current = null;
                    setCloseError(result.error);
                  }
                  else {
                    setRowDeleting(confirmation.id, false);
                    setConfirmation(null);
                  }
                }}
              >
                Delete agent
              </button>
            </div>
          </div>
        </div>
        </div>
      )}
    </div>
  );
}

// Heights of the host dividers stacked above (including `own`) and below `own`.
function dividerStack(scroller: HTMLElement, own: HTMLElement | null | undefined): { above: number; below: number } {
  const dividers = [...scroller.querySelectorAll<HTMLElement>('.session-host-divider')];
  const at = own ? dividers.indexOf(own) : -1;
  let above = 0;
  let below = 0;
  dividers.forEach((divider, index) => {
    if (index <= at) above += divider.offsetHeight;
    else if (at >= 0) below += divider.offsetHeight;
  });
  return { above, below };
}

// The rail's movable blocks in document order: its direct children, with
// stacked host groups (display: contents, so they draw nothing themselves)
// flattened into their divider, lists, and rows. The rail head and resize
// handle never move with a fold.
function railBlocks(scroller: HTMLElement): HTMLElement[] {
  return [...scroller.querySelectorAll<HTMLElement>(':scope > :not(.stacked, .rail-head, .dock-resize-handle), :scope > .stacked > *')];
}

// Scrolls a just-expanded host group up until either all of its content
// clears the dividers stacked at the bottom, or its divider reaches its
// stacked place at the top, whichever takes less scrolling. Never scrolls
// down: a group already in view stays put. Instant: the fold animation
// carries every block from its old place to the new one.
export function scrollGroupIntoView(scroller: HTMLElement, group: HTMLElement, head: HTMLElement | null): void {
  const divider = group.querySelector<HTMLElement>(':scope > .session-host-divider');
  const first = divider?.nextElementSibling;
  const last = group.lastElementChild;
  if (!divider || !first || !last) return;
  const view = scroller.getBoundingClientRect();
  const { above, below } = dividerStack(scroller, divider);
  const toShowAll = last.getBoundingClientRect().bottom - (view.bottom - below);
  const toTop = first.getBoundingClientRect().top - (view.top + (head?.offsetHeight ?? 0) + above);
  const delta = Math.min(toShowAll, toTop);
  if (delta >= 1) scroller.scrollBy({ top: delta, behavior: 'auto' });
}

// Smoothly scrolls `row` fully into view inside `scroller`, clear of the sticky
// rail head and the host dividers stacked above and below it, then pulses it
// once the scroll has settled. Returns a cancel for the pending pulse.
export function scrollRowIntoView(scroller: HTMLElement, row: HTMLElement, head: HTMLElement | null, instant = false): () => void {
  const view = scroller.getBoundingClientRect();
  const rect = row.getBoundingClientRect();
  const own = row.closest('.session-host-group')?.querySelector<HTMLElement>(':scope > .session-host-divider');
  const { above, below } = dividerStack(scroller, own);
  const top = view.top + (head?.offsetHeight ?? 0) + above;
  const bottom = view.bottom - below;
  const margin = 8;
  let delta = 0;
  if (rect.top < top) delta = rect.top - top - margin;
  else if (rect.bottom > bottom) delta = Math.min(rect.bottom - bottom + margin, rect.top - top);
  const reduced = !!window.matchMedia?.('(prefers-reduced-motion: reduce)').matches;
  let timer = 0;
  let animation: Animation | undefined;
  // Browsers without scrollend (and a scroll clamped short of its target)
  // still pulse once the scroller has been still for a while.
  const awaitStill = () => {
    window.clearTimeout(timer);
    timer = window.setTimeout(pulse, reduced || instant ? 0 : 700);
  };
  const stopWaiting = () => {
    scroller.removeEventListener('scrollend', pulse);
    scroller.removeEventListener('scroll', awaitStill);
    window.clearTimeout(timer);
  };
  const pulse = () => {
    stopWaiting();
    if (typeof row.animate !== 'function') return;
    const ring = 'inset 0 0 0 2px var(--agent)';
    const clear = 'inset 0 0 0 2px transparent';
    animation = row.animate(
      [{ boxShadow: clear }, { boxShadow: ring, offset: 0.2 }, { boxShadow: clear, offset: 0.5 }, { boxShadow: ring, offset: 0.7 }, { boxShadow: clear }],
      { duration: reduced ? 600 : 1100, easing: 'ease-out' },
    );
  };
  if (Math.abs(delta) < 1) {
    pulse();
  } else {
    scroller.addEventListener('scrollend', pulse);
    scroller.addEventListener('scroll', awaitStill);
    awaitStill();
    scroller.scrollBy({ top: delta, behavior: reduced || instant ? 'auto' : 'smooth' });
  }
  return () => {
    stopWaiting();
    animation?.cancel();
  };
}

function submoduleSyncSummary(submodule: NonNullable<ClosePreview['submodules']>[number]): string {
  const lines = [`${submodule.branch ?? 'detached'} @ ${submodule.head ?? 'unknown'}`];
  if (!submodule.upstream) lines.push('No upstream to compare against');
  else if (submodule.ahead === undefined) lines.push(`${submodule.upstream}: comparison unavailable`);
  else if (submodule.ahead === 0 && !submodule.behind) lines.push(`${submodule.upstream}: in sync`);
  else lines.push(`${submodule.upstream}: ${submodule.ahead} ahead · ${submodule.behind ?? 0} behind`);
  if (!submodule.uncommitted && !submodule.untracked) lines.push('No uncommitted or untracked changes');
  return lines.join('\n');
}

function hostLinkStatus(status: FederationHost['status'], local: boolean): HostLink {
  if (local) return { tone: 'link-online', title: 'Local — the Tandem daemon serving this page' };
  switch (status) {
    case 'connected':
      return { tone: 'link-online', title: 'Online — this host is reachable and its sessions are live' };
    case 'pending':
      return { tone: 'link-pending', title: 'Pending — this host has requested to join and awaits approval' };
    case 'rejected':
      return { tone: 'link-rejected', title: 'Rejected — this host was refused' };
    default:
      return { tone: 'link-offline', title: 'Offline — showing the last state this host reported' };
  }
}

type HostLink = { tone: string; title: string };
type HostGroup = { hostId: string; label: string; local: boolean; link: HostLink | null; ids: string[] };

const COLLAPSED_HOSTS_KEY = 'tandem.sessionsRail.collapsedHosts';

const COLLAPSED_SESSIONS_KEY = 'tandem.sessionsRail.collapsedSessions';

function loadIdSet(key: string): Set<string> {
  try {
    const parsed: unknown = JSON.parse(localStorage.getItem(key) ?? '[]');
    return new Set(Array.isArray(parsed) ? parsed.filter((id): id is string => typeof id === 'string') : []);
  } catch {
    return new Set();
  }
}

function toggleIdSet(previous: Set<string>, id: string, key: string): Set<string> {
  const next = new Set(previous);
  if (!next.delete(id)) next.add(id);
  try { localStorage.setItem(key, JSON.stringify([...next])); } catch { /* storage unavailable */ }
  return next;
}

function HostHeader({ group, stack, collapsed, onToggle, onSpawn, onDetails, onMetrics }: { group: HostGroup; stack: { above: number; below: number }; collapsed: boolean; onToggle: () => void; onSpawn: () => void; onDetails: () => void; onMetrics: () => void }) {
  const [menu, setMenu] = useState<{ x: number; y: number } | null>(null);
  useEffect(() => {
    if (!menu) return;
    const dismiss = () => setMenu(null);
    const onKeyDown = (event: KeyboardEvent) => { if (event.key === 'Escape') dismiss(); };
    window.addEventListener('pointerdown', dismiss);
    window.addEventListener('keydown', onKeyDown);
    return () => {
      window.removeEventListener('pointerdown', dismiss);
      window.removeEventListener('keydown', onKeyDown);
    };
  }, [menu]);
  const unread = useStore((st) => group.ids.filter((id) => {
    const agent = st.sessions[id];
    return agent && (agent.manuallyUnread || agent.turnNotifications.length > 0);
  }).length);
  const read = group.ids.length - unread;
  return (
    <div
      className={`session-host-divider${collapsed ? ' collapsed' : ''}`}
      style={{ '--host-above': stack.above, '--host-below': stack.below } as CSSProperties}
      role="button"
      tabIndex={0}
      aria-expanded={!collapsed}
      title={collapsed ? 'Expand host' : 'Collapse host'}
      onClick={onToggle}
      onKeyDown={(event) => {
        if (event.key !== 'Enter' && event.key !== ' ') return;
        event.preventDefault();
        onToggle();
      }}
      onContextMenu={(event) => {
        event.preventDefault();
        setMenu({ x: event.clientX, y: event.clientY });
      }}
    >
      <span className="session-host-chevron" aria-hidden="true">▾</span>
      {group.link && <span className={`session-host-dot ${group.link.tone}`} title={group.link.title} aria-label={group.link.title} />}
      <span className="session-host-name">{group.label}</span>
      {group.local && <span className="session-host-local">(local)</span>}
      <span className="session-host-counts" aria-label={`${read} read, ${unread} unread sessions`}>
        <span className="session-host-count" title="Read sessions">{read}</span>
        {unread > 0 && <>
          <span aria-hidden="true">+</span>
          <span className="session-host-count unread" title="Unread sessions">{unread}</span>
        </>}
      </span>
      {menu && createPortal(
        <div
          className="session-context-menu"
          style={{ left: menu.x, top: menu.y }}
          role="menu"
          aria-label={`Actions for ${group.label}`}
          onPointerDown={(event) => event.stopPropagation()}
          onClick={(event) => event.stopPropagation()}
        >
          <button type="button" role="menuitem" onClick={() => { onSpawn(); setMenu(null); }}>Spawn agent here</button>
          <button type="button" role="menuitem" onClick={() => { onDetails(); setMenu(null); }}>Details</button>
          <button type="button" role="menuitem" onClick={() => { onMetrics(); setMenu(null); }}>Resource utilization</button>
        </div>,
        document.body,
      )}
    </div>
  );
}

// A spawn the daemon has not acknowledged yet: a spinner (or error) row that
// can be focused to watch progress, and dismissed (even while in flight, in
// case its ack never arrives).
function PendingSpawnRow({ spawn, active, onClick, onDismiss }: { spawn: PendingSpawn; active: boolean; onClick: () => void; onDismiss: () => void }) {
  return (
    <div className={`session-row pending-spawn${active ? ' active' : ''}`} onClick={onClick} title={spawn.error ?? spawn.phase}>
      {spawn.error ? <span className="dot error" title="spawn failed" /> : <span className="spinner small" aria-label="starting" />}
      <div style={{ minWidth: 0 }}>
        <div className="name">
          {spawn.error && '⛔ '}
          {spawn.name || 'New session'}
          {spawn.hostId && <span className="session-host-badge">{spawn.hostName || spawn.hostId}</span>}
          <span className="session-trailing">
            <span className="session-actions">
              <button
                className="delete-btn"
                title="Dismiss"
                aria-label={spawn.error ? 'Dismiss failed spawn' : 'Dismiss in-progress spawn'}
                onClick={(e) => {
                  e.stopPropagation();
                  onDismiss();
                }}
              >
                ✕
              </button>
            </span>
          </span>
        </div>
        <div className="ws"><span className="ws-text">{spawn.error ? `Spawn failed · ${spawn.label}` : spawn.phase}</span></div>
      </div>
    </div>
  );
}

// A remote host's rows survive its tunnel dropping (the parent keeps the last
// snapshot), so each divider carries a status dot saying whether what is
// listed under it is live or the last thing that host reported.
function groupedAgentRows(order: string[], agents: Record<string, SessionView>, hosts: FederationHost[]): HostGroup[] {
  const groups = new Map<string, HostGroup>();
  for (const id of order) {
    const agent = agents[id];
    if (!agent) continue;
    const hostId = agent.hostId ?? LOCAL_HOST_ID;
    const configured = hosts.find((host) => host.id === hostId);
    const local = configured?.local || hostId === LOCAL_HOST_ID;
    const label = local ? hostLabel(hosts, LOCAL_HOST_ID) : agent.hostName || configured?.name || hostId;
    const group = groups.get(hostId) ?? { hostId, label, local, link: hostLinkStatus(configured?.status, local), ids: [] };
    group.ids.push(id);
    groups.set(hostId, group);
  }
  // Keep fleet hosts discoverable even before their first session or after
  // their last one closes. Unapproved join requests stay in Fleet settings.
  for (const host of hosts) {
    if (groups.has(host.id)) continue;
    const local = !!host.local || host.id === LOCAL_HOST_ID;
    if (!local && !['connected', 'accepted', 'offline'].includes(host.status ?? '')) continue;
    groups.set(host.id, {
      hostId: host.id,
      label: local ? hostLabel(hosts, LOCAL_HOST_ID) : host.name || host.id,
      local,
      link: hostLinkStatus(host.status, local),
      ids: [],
    });
  }
  const local = groups.get(LOCAL_HOST_ID);
  return [...(local ? [local] : []), ...[...groups.values()].filter((group) => group.hostId !== LOCAL_HOST_ID)];
}

function SessionRow({
  rowRef,
  agent,
  child,
  depth,
  fold,
  active,
  deleting,
  onClick,
  onMarkUnread,
  onRename,
  onResolveSuggestion,
  onDelete,
  onHandOff,
  onFork,
  onMakePaddler,
  onGenerateName,
  onRestartHarness,
  dragging,
  dropPosition,
  dismissContextMenuToken,
  onDragStart,
  onDragOver,
  onDrop,
  onDragEnd,
  link,
  paddler,
}: {
  rowRef: (node: HTMLDivElement | null) => void;
  agent: SessionView;
  // A subagent child session: nested, read-only, not draggable.
  child: boolean;
  depth: number;
  fold?: SubagentFold;
  active: boolean;
  deleting: boolean;
  onClick: () => void;
  onMarkUnread: () => void;
  onRename: (name: string) => Promise<{ error?: string }>;
  onResolveSuggestion: (accept: boolean) => Promise<{ error?: string }>;
  onDelete: () => void;
  onHandOff: () => void;
  onFork: () => Promise<{ error?: string }>;
  onRestartHarness: () => Promise<{ error?: string }>;
  // Asks the session to draft a standing paddler from what it has learned.
  onMakePaddler: () => Promise<{ error?: string }>;
  // Renames the session to a title generated from its latest prompt.
  onGenerateName: () => Promise<{ error?: string }>;
  dragging: boolean;
  dropPosition: 'before' | 'after' | null;
  dismissContextMenuToken: number;
  onDragStart: () => void;
  onDragOver: (after: boolean) => void;
  onDrop: (after: boolean) => void;
  onDragEnd: () => void;
  // Messaging-link decoration for a linked top-level session.
  link?: RowLink;
  // The standing paddler this session speaks for.
  paddler?: SessionPaddler;
}) {
  const [editing, setEditing] = useState(false);
  const [name, setName] = useState(agent.name);
  const [renameError, setRenameError] = useState('');
  const [actionError, setActionError] = useState('');
  const [restartingHarness, setRestartingHarness] = useState(false);
  const [forking, setForking] = useState(false);
  const [unlinking, setUnlinking] = useState(false);
  const [sendingToParent, setSendingToParent] = useState(false);
  const [promoting, setPromoting] = useState(false);
  const [generatingName, setGeneratingName] = useState(false);
  const subagentSendToParent = useStore((s) => s.subagentSendToParent);
  const [pendingContextMenu, setContextMenu] = useState<{ x: number; y: number } | null>(null);
  const [pendingDetails, setDetails] = useState<{ x: number; y: number } | null>(null);
  const { rendered: contextMenu, closing: menuClosing } = useValuePresence(pendingContextMenu);
  const { rendered: details, closing: detailsClosing } = useValuePresence(pendingDetails);
  // A browser-generated `contextmenu` is dependable for a mouse, but a touch
  // long-press is inconsistently delivered (and is commonly claimed by scroll
  // or native drag handling). Recognize that gesture ourselves instead.
  const longPress = useRef<{ pointerId: number; x: number; y: number; timer: number } | null>(null);
  const longPressOpened = useRef(false);
  // A tap on an unselected row lights up its actions through :hover before the
  // click lands, so the click would hit a rename/delete button the user could
  // not see. Only a touch that began on an already selected row may use them;
  // otherwise the tap falls through to selecting the row.
  const touchActionsArmed = useRef(true);
  // Mobile browsers may emit a contextmenu after completing their native drag
  // sequence. Ignore that trailing event so a successful reorder cannot leave
  // an actions menu behind.
  const suppressContextMenuUntil = useRef(0);
  const lastContextMenuDismissal = useRef(dismissContextMenuToken);
  const badge = agentBadge(agent);
  const ws = agent.workspace;
  const branch = ws.branch || (ws.kind === 'existing' ? 'no-branch' : '');
  const target = ws.targetRef?.replace(/^refs\/heads\//, '').replace(/^refs\/remotes\//, '');
  const gitStateTitle = ws.gitState
    ? {
        dirty: 'uncommitted changes',
        ahead: `${ws.ahead ?? 0} commit(s) ahead of ${target ?? 'target'}`,
        behind: `${ws.behind ?? 0} commit(s) behind ${target ?? 'target'}`,
        diverged: `diverged from ${target ?? 'target'}`,
        merged: `merged into ${target ?? 'target'}`,
        synced: 'clean and synchronized',
        target_missing: 'integration target is missing',
        unknown: 'git status unavailable',
      }[ws.gitState]
    : undefined;
  const resolveSuggestion = async (accept: boolean) => {
    const result = await onResolveSuggestion(accept);
    setRenameError(result.error ?? '');
  };
  const commitRename = async () => {
    const next = name.trim();
    if (!next) {
      setRenameError('Name cannot be empty');
      return;
    }
    const result = await onRename(next);
    if (result.error) {
      setRenameError(result.error);
      return;
    }
    setEditing(false);
    setRenameError('');
  };
  // Touch devices have no hover, so keep actions visible on the selected row.
  // Mouse hover itself is CSS-driven: when deletion moves a different row
  // under a stationary pointer, :hover is recomputed without needing a new
  // pointerenter event on that row's React component.
  const showTouchActions = active && usesSoftKeyboard();
  const beginRename = () => {
    setName(agent.name);
    setRenameError('');
    setEditing(true);
  };
  useEffect(() => {
    if (!pendingContextMenu) return;
    const dismiss = () => setContextMenu(null);
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') dismiss();
    };
    window.addEventListener('pointerdown', dismiss);
    window.addEventListener('keydown', onKeyDown);
    return () => {
      window.removeEventListener('pointerdown', dismiss);
      window.removeEventListener('keydown', onKeyDown);
    };
  }, [pendingContextMenu]);
  useEffect(() => {
    if (!pendingDetails) return;
    const dismiss = () => setDetails(null);
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') dismiss();
    };
    window.addEventListener('pointerdown', dismiss);
    window.addEventListener('keydown', onKeyDown);
    return () => {
      window.removeEventListener('pointerdown', dismiss);
      window.removeEventListener('keydown', onKeyDown);
    };
  }, [pendingDetails]);
  const openDetails = (origin: { x: number; y: number }) => {
    // Keep the initial panel near its invocation point without letting it spill
    // outside the viewport. The user can subsequently reposition it by dragging.
    const width = 390;
    const height = 430;
    setDetails({
      x: Math.max(8, Math.min(origin.x, window.innerWidth - width - 8)),
      y: Math.max(8, Math.min(origin.y, window.innerHeight - height - 8)),
    });
    setContextMenu(null);
  };
  const openContextMenu = (origin: { x: number; y: number }) => {
    // Keep the whole menu reachable when the invocation point is at a screen
    // edge. The dimensions intentionally include a little room for borders and
    // the menu's opening animation.
    const width = 190;
    const height = 260;
    setContextMenu({
      x: Math.max(8, Math.min(origin.x, window.innerWidth - width - 8)),
      y: Math.max(8, Math.min(origin.y, window.innerHeight - height - 8)),
    });
  };
  const cancelLongPress = () => {
    if (!longPress.current) return;
    window.clearTimeout(longPress.current.timer);
    longPress.current = null;
  };
  useEffect(() => cancelLongPress, []);
  useLayoutEffect(() => {
    if (!dismissContextMenuToken || dismissContextMenuToken === lastContextMenuDismissal.current) return;
    lastContextMenuDismissal.current = dismissContextMenuToken;
    setContextMenu(null);
    suppressContextMenuUntil.current = Date.now() + 750;
  }, [dismissContextMenuToken]);
  const displayName = child ? agent.subagent?.title || agent.name : agent.name;
  return (
    <div
      ref={rowRef}
      className={`session-row${child ? ' subagent' : ''}${fold && !fold.folded ? ' expanded' : ''}${active ? ' active' : ''}${dragging ? ' dragging' : ''}${deleting ? ' deleting' : ''}${dropPosition ? ` drop-${dropPosition}` : ''}${link ? ` linked${link.first ? ' link-first' : ''}${link.last ? ' link-last' : ''}${link.state ? ` link-${link.state}` : ''}${link.toHovered?.paused ? ' link-paused' : ''}` : ''}`}
      onMouseEnter={link && (() => link.onHover(true))}
      onMouseLeave={link && (() => link.onHover(false))}
      style={child ? ({ '--rail-depth': Math.max(1, depth) } as CSSProperties) : undefined}
      draggable={!child && !editing && !deleting}
      title={editing || child ? undefined : 'Drag to reorder session'}
      onClick={() => {
        touchActionsArmed.current = true;
        if (longPressOpened.current) {
          longPressOpened.current = false;
          return;
        }
        onClick();
      }}
      onPointerDown={(event) => {
        touchActionsArmed.current = event.pointerType !== 'touch' || active;
        if (event.pointerType !== 'touch' || editing) return;
        cancelLongPress();
        longPressOpened.current = false;
        const { pointerId, clientX: x, clientY: y } = event;
        const timer = window.setTimeout(() => {
          longPress.current = null;
          longPressOpened.current = true;
          openContextMenu({ x, y });
        }, 550);
        longPress.current = { pointerId, x, y, timer };
      }}
      onPointerMove={(event) => {
        const gesture = longPress.current;
        if (!gesture || event.pointerId !== gesture.pointerId) return;
        // Preserve ordinary rail scrolling: movement beyond a small natural
        // finger drift turns this interaction back into a pan.
        if (Math.hypot(event.clientX - gesture.x, event.clientY - gesture.y) > 12) cancelLongPress();
      }}
      onPointerUp={(event) => {
        if (event.pointerId === longPress.current?.pointerId) cancelLongPress();
      }}
      onPointerCancel={cancelLongPress}
      onDragStart={(event) => {
        cancelLongPress();
        event.dataTransfer.effectAllowed = 'move';
        event.dataTransfer.setData('text/plain', agent.id);
        onDragStart();
      }}
      onDragOver={(event) => {
        if (child) return;
        event.preventDefault();
        event.dataTransfer.dropEffect = 'move';
        const bounds = event.currentTarget.getBoundingClientRect();
        onDragOver(event.clientY > bounds.top + bounds.height / 2);
      }}
      onDrop={(event) => {
        if (child) return;
        event.preventDefault();
        const bounds = event.currentTarget.getBoundingClientRect();
        onDrop(event.clientY > bounds.top + bounds.height / 2);
      }}
      onDragEnd={() => {
        cancelLongPress();
        onDragEnd();
      }}
      onContextMenu={(event) => {
        event.preventDefault();
        cancelLongPress();
        if (Date.now() < suppressContextMenuUntil.current) return;
        openContextMenu({ x: event.clientX, y: event.clientY });
      }}
    >
      <span
        className={`dot ${agent.status}${paddler ? ` paddler-ring${paddler.primary ? '' : ' thread'}` : ''}`}
        style={paddler ? ({ '--paddler-color': paddler.color } as CSSProperties) : undefined}
        title={paddler ? `${agent.status} · ${paddler.name} paddler (${paddler.primary ? 'primary' : 'thread'} session)` : agent.status}
      />
      {link?.pulse && !link.pulse.remote && <span key={link.pulse.at} className="link-pulse" aria-hidden="true" />}
      <div style={{ minWidth: 0 }}>
        <div className="name">
          {editing ? (
            <input
              className="session-rename-input"
              value={name}
              maxLength={80}
              autoFocus
              aria-label="Session name"
              onClick={(e) => e.stopPropagation()}
              onChange={(e) => setName(e.target.value)}
              onBlur={() => {
                setName(agent.name);
                setRenameError('');
                setEditing(false);
              }}
              onKeyDown={(e) => {
                if (e.key === 'Enter') void commitRename();
                if (e.key === 'Escape') {
                  setName(agent.name);
                  setRenameError('');
                  setEditing(false);
                }
              }}
            />
          ) : (
            <span
              className={`name-text${!child && agent.nameSource === 'model' ? ' auto-named' : ''}`}
              title={!child && agent.nameSource === 'model' ? `${displayName} — auto-named from the prompt; rename to keep a name of your own` : displayName}
            >
              {agent.status === 'blocked' && '⚠ '}
              {agent.status === 'error' && '⛔ '}
              {displayName}
            </span>
          )}
          {badge.count > 0 && badge.severity && (
            <span className={`count badge notification-badge ${SEVERITY_CLASS[badge.severity]}`}>{badge.count}</span>
          )}
          {fold?.folded && fold.rollupCount > 0 && fold.rollupSeverity && (
            <span
              className={`count badge notification-badge subagent-rollup ${SEVERITY_CLASS[fold.rollupSeverity]}`}
              title={`${fold.rollupCount} unread or pending in hidden subagents`}
            >
              ↳{fold.rollupCount}
            </span>
          )}
          {agent.openAsks > 0 && (
            <span className="session-ask-badge" title={`${agent.openAsks} unanswered ${agent.openAsks === 1 ? 'ask' : 'asks'} from other agents`}>
              ✉ {agent.openAsks}
            </span>
          )}
          {link?.toHovered && (
            // Shown only while another row of the group is hovered, so the peer
            // it points at is always the hovered row: the arrow alone marks
            // which rows link to it and which ways they may message. Pointing
            // at it to read a tooltip would move the hover here and remove it.
            <span
              className={`link-dir${link.toHovered.paused ? ' paused' : ''}`}
              aria-label={`${linkDirection(link.toHovered, agent.name, link.toHovered.name)}${link.toHovered.paused ? ' (paused)' : ''}`}
            >
              {linkGlyph(link.toHovered)}
              {link.toHovered.paused && ' paused'}
            </span>
          )}
          {link && link.remote.length > 0 && <RemotePeersChip link={link} self={agent.name} />}
          {(fold || (!editing && !child)) && (
            // The far-right cluster: the subagent fold, joined on a hovered or
            // selected row by the rename/delete actions in one chip. Actions
            // stay mounted and CSS owns their visibility, so :hover transfers to
            // a row that animates under a stationary pointer.
            <span className="session-trailing">
              {!editing && !child && (
                <span className={`session-actions${showTouchActions ? ' touch-visible' : ''}`}>
                  <button
                    className="rename-btn"
                    title="Rename session"
                    aria-label={`Rename ${agent.name}`}
                    onClick={(e) => {
                      if (!touchActionsArmed.current) return;
                      e.stopPropagation();
                      beginRename();
                    }}
                  >
                    ✎
                  </button>
                  <button
                    className="delete-btn"
                    title="Delete session"
                    onClick={(e) => {
                      if (!touchActionsArmed.current) return;
                      e.stopPropagation();
                      onDelete();
                    }}
                  >
                    🗑
                  </button>
                </span>
              )}
              {fold && (
                <button
                  type="button"
                  className="subagent-fold"
                  aria-expanded={!fold.folded}
                  aria-label={`${fold.folded ? 'Show' : 'Hide'} ${fold.count} ${fold.count === 1 ? 'subagent' : 'subagents'}`}
                  title={fold.folded ? 'Show subagents' : 'Hide subagents'}
                  onClick={(e) => {
                    e.stopPropagation();
                    fold.onToggle();
                  }}
                >
                  <span className="chevron" aria-hidden="true">›</span>
                  {fold.count}
                </button>
              )}
            </span>
          )}
        </div>
        {agent.waitingOn?.length > 0 && <WaitingOnLine waiting={agent.waitingOn} />}
        {renameError && <div className="session-rename-error">{renameError}</div>}
        {!child && agent.nameSuggestion && (
          <div className="session-name-suggestion" onClick={(e) => e.stopPropagation()}>
            <span className="session-name-suggestion-text" title={`Topic drifted; rename to "${agent.nameSuggestion}"?`}>
              → {agent.nameSuggestion}
            </span>
            <button type="button" title="Rename to the suggestion" aria-label="Accept name suggestion" onClick={() => void resolveSuggestion(true)}>
              ✓
            </button>
            <button type="button" title="Keep the current name" aria-label="Dismiss name suggestion" onClick={() => void resolveSuggestion(false)}>
              ✕
            </button>
          </div>
        )}
        {child && agent.subagent ? (
          <div className="ws" title={agent.subagent.description}>
            <span className={`subagent-state ${subagentTone(agent.subagent)}`}>{subagentTone(agent.subagent)}</span>
            {agent.subagent.description && <span className="ws-text">· {agent.subagent.description}</span>}
          </div>
        ) : (
          <div className="ws" title={ws.cwd}>
            {ws.gitState && <span className={`git-state ${ws.gitState}`} title={gitStateTitle} />}
            <span className="ws-text">
              {ws.repo || '—'}
              {branch && ` · ${branch}`}
              {target && ` → ${target}`}
              {(ws.ahead || ws.behind) ? ` · +${ws.ahead ?? 0}/-${ws.behind ?? 0}` : ''}
            </span>
          </div>
        )}
      </div>
      {contextMenu && (
        <div
          className={`session-context-menu${menuClosing ? ' closing' : ''}`}
          style={{ left: contextMenu.x, top: contextMenu.y }}
          role="menu"
          aria-label={`Actions for ${agent.name}`}
          onPointerDown={(event) => event.stopPropagation()}
          onClick={(event) => event.stopPropagation()}
        >
          <button type="button" role="menuitem" onClick={() => { onMarkUnread(); setContextMenu(null); }}>
            <MenuIcon glyph="●" />Mark as unread
          </button>
          {child && agent.subagent?.canSendToParent && (
            <button
              type="button"
              role="menuitem"
              disabled={sendingToParent}
              title="Send this subagent's latest reply to its parent and wake it. Ordinary messages to a subagent only leave a quiet note for the parent."
              onClick={() => {
                setSendingToParent(true);
                setActionError('');
                void subagentSendToParent(agent.id).then((result) => {
                  if (result.error) setActionError(result.error);
                  else setContextMenu(null);
                }).finally(() => setSendingToParent(false));
              }}
            >
              <MenuIcon glyph="↰" />{sendingToParent ? 'Sending to parent…' : 'Send result to parent'}
            </button>
          )}
          {!child && <>
            <button type="button" role="menuitem" disabled={generatingName} title="Name this session from its latest prompt" onClick={() => {
              setGeneratingName(true);
              setActionError('');
              void onGenerateName().then((result) => {
                if (result.error) setActionError(result.error);
                else setContextMenu(null);
              }).finally(() => setGeneratingName(false));
            }}>
              <MenuIcon glyph="✦" />{generatingName ? 'Generating name…' : 'Generate name'}
            </button>
            <button type="button" role="menuitem" onClick={() => { beginRename(); setContextMenu(null); }}>
              <MenuIcon glyph="✎" />Edit name
            </button>
            <button type="button" role="menuitem" onClick={() => { onHandOff(); setContextMenu(null); }}>
              <MenuIcon glyph="⇥" />Hand off…
            </button>
            <button type="button" role="menuitem" disabled={promoting} title="Ask this session to draft a standing paddler (charter and memory) for your review" onClick={() => {
              setPromoting(true);
              setActionError('');
              void onMakePaddler().then((result) => {
                if (result.error) setActionError(result.error);
                else setContextMenu(null);
              }).finally(() => setPromoting(false));
            }}>
              <MenuIcon glyph="◉" />{promoting ? 'Asking…' : 'Make standing paddler…'}
            </button>
            {agent.adapter === 'acp' && agent.asideSupport !== false && (
              <button type="button" role="menuitem" disabled={forking} title="New session with this conversation, sharing the same workspace" onClick={() => {
                setForking(true);
                setActionError('');
                void onFork().then((result) => {
                  if (result.error) setActionError(result.error);
                  else setContextMenu(null);
                }).finally(() => setForking(false));
              }}>
                <MenuIcon glyph="⑂" />{forking ? 'Forking…' : 'Fork'}
              </button>
            )}
            <button
              type="button"
              role="menuitem"
              disabled={restartingHarness}
              title={agent.build?.outdated ? buildExplanation(agent.build) : undefined}
              onClick={() => {
                setRestartingHarness(true);
                setActionError('');
                void onRestartHarness().then((result) => {
                  if (result.error) setActionError(result.error);
                  else setContextMenu(null);
                }).finally(() => setRestartingHarness(false));
              }}
            >
              <MenuIcon glyph="↻" />{restartingHarness ? 'Restarting harness…' : agent.build?.outdated ? 'Restart on current build' : 'Restart harness'}
            </button>
            {link && (
              <button type="button" role="menuitem" disabled={unlinking} title="Remove every messaging link to and from this session" onClick={() => {
                setUnlinking(true);
                setActionError('');
                void link.onUnlink().then((result) => {
                  if (result.error) setActionError(result.error);
                  else setContextMenu(null);
                }).finally(() => setUnlinking(false));
              }}>
                <MenuIcon glyph="⊘" />{unlinking ? 'Unlinking…' : 'Unlink'}
              </button>
            )}
          </>}
          <button type="button" role="menuitem" title="A URL that opens Tandem with this session" onClick={() => { void useStore.getState().copySessionLink(agent.id); setContextMenu(null); }}>
            <MenuIcon glyph="⎘" />Copy link
          </button>
          <button type="button" role="menuitem" onClick={() => openDetails(contextMenu)}>
            <MenuIcon glyph="ⓘ" />View details
          </button>
          {!child && (
            <button type="button" className="danger" role="menuitem" onClick={() => { onDelete(); setContextMenu(null); }}>
              <MenuIcon glyph="🗑" />Delete
            </button>
          )}
        </div>
      )}
      {details && <AgentDetails agent={agent} position={details} closing={detailsClosing} onClose={() => setDetails(null)} onMove={setDetails} />}
      {actionError && <div className="session-rename-error">{actionError}</div>}
    </div>
  );
}

// A fixed-width leading glyph, so menu labels align; hidden from the item's
// accessible name.
function MenuIcon({ glyph }: { glyph: string }) {
  return <span className="menu-icon" aria-hidden="true">{glyph}</span>;
}

type SubagentFold = {
  folded: boolean;
  // Subagents beneath the parent, at any depth.
  count: number;
  // Unread turns and pending approvals hidden by the fold, for the parent's badge.
  rollupCount: number;
  rollupSeverity: NotifSeverity | null;
  onToggle: () => void;
};

type RowLink = {
  // Palette slot of the row's link group (`--link-<n>`).
  color: number;
  // The row opens / closes its docked card.
  first: boolean;
  last: boolean;
  // Relative to the hovered member of the same group, if any.
  state: 'focus' | 'peer' | 'dim' | null;
  // On a peer of the hovered row: which ways the pair may message.
  toHovered?: LinkPeer & { name: string };
  remote: (LinkPeer & { name: string; host: string })[];
  // The latest live message on one of the row's links; `remote` when its
  // other end is on another host, so the chip pulses instead of the gutter.
  pulse?: { at: number; remote: boolean };
  onHover: (on: boolean) => void;
  onFocusPeer: (id: string) => void;
  onUnlink: () => Promise<{ error?: string }>;
};

// Arrows read from the row toward its peer.
function linkGlyph(peer: LinkPeer): string {
  if (peer.sends && peer.receives) return '⇄';
  return peer.sends ? '⇢' : '⇠';
}

function linkDirection(peer: LinkPeer, self: string, other: string): string {
  if (peer.sends && peer.receives) return `${self} and ${other} can message each other`;
  return peer.sends ? `${self} can message ${other}` : `${other} can message ${self}`;
}

// Peers on other hosts live in their own host's section, so a linked row
// names them in a chip instead of joining their card. Hovering (mouse) opens
// the list in a portal, clamped to the viewport: the rail sits at the
// screen's edge and clips its own overflow. Clicking the chip jumps straight
// to a lone peer; with several it opens the list (touch) and pulses it.
function RemotePeersChip({ link, self }: { link: RowLink; self: string }) {
  const chipRef = useRef<HTMLButtonElement | null>(null);
  const closeTimer = useRef(0);
  const [pendingMenu, setMenu] = useState<{ x: number; y: number } | null>(null);
  // Bumped per click so the list's pulse restarts each time.
  const [listPulse, setListPulse] = useState(0);
  const { rendered: menu, closing } = useValuePresence(pendingMenu);
  const open = () => {
    window.clearTimeout(closeTimer.current);
    const rect = chipRef.current?.getBoundingClientRect();
    if (!rect) return;
    const width = 260;
    setMenu({ x: Math.max(8, Math.min(rect.left, window.innerWidth - width - 8)), y: rect.bottom + 4 });
  };
  // Leaving the chip for the list crosses a small gap; wait before closing.
  const closeSoon = () => {
    window.clearTimeout(closeTimer.current);
    closeTimer.current = window.setTimeout(() => setMenu(null), 150);
  };
  useEffect(() => () => window.clearTimeout(closeTimer.current), []);
  useEffect(() => {
    if (!pendingMenu) return;
    const dismiss = () => setMenu(null);
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') dismiss();
    };
    window.addEventListener('pointerdown', dismiss);
    window.addEventListener('keydown', onKeyDown);
    window.addEventListener('resize', dismiss);
    return () => {
      window.removeEventListener('pointerdown', dismiss);
      window.removeEventListener('keydown', onKeyDown);
      window.removeEventListener('resize', dismiss);
    };
  }, [pendingMenu]);
  return (
    <>
      <button
        ref={chipRef}
        type="button"
        className="link-remote-chip"
        aria-haspopup="menu"
        aria-expanded={!!pendingMenu}
        aria-label={`Linked with ${link.remote.length} ${link.remote.length === 1 ? 'session' : 'sessions'} on other hosts`}
        onPointerEnter={(event) => event.pointerType === 'mouse' && open()}
        onPointerLeave={(event) => event.pointerType === 'mouse' && closeSoon()}
        // Keep the row's own press handling (long-press menu, the window
        // dismissal above) away from the chip.
        onPointerDown={(event) => event.stopPropagation()}
        onClick={(event) => {
          event.stopPropagation();
          if (link.remote.length === 1) {
            setMenu(null);
            link.onFocusPeer(link.remote[0].id);
            return;
          }
          open();
          setListPulse((n) => n + 1);
        }}
      >
        ⇄{link.remote.length}
        {link.pulse?.remote && <span key={link.pulse.at} className="link-pulse-chip" aria-hidden="true" />}
      </button>
      {menu && createPortal(
        <div
          className={`link-remote-list${closing ? ' closing' : ''}`}
          role="menu"
          // The portal leaves the card, so carry the group's color along.
          style={{ '--link-color': `var(--link-${link.color})`, left: menu.x, top: menu.y } as CSSProperties}
          onPointerEnter={() => window.clearTimeout(closeTimer.current)}
          onPointerLeave={(event) => event.pointerType === 'mouse' && closeSoon()}
          onPointerDown={(event) => event.stopPropagation()}
          onClick={(event) => event.stopPropagation()}
        >
          {listPulse > 0 && <span key={listPulse} className="link-pulse-list" aria-hidden="true" />}
          {link.remote.map((peer) => (
            <button
              key={peer.id}
              type="button"
              role="menuitem"
              className={peer.paused ? 'paused' : undefined}
              title={`${linkDirection(peer, self, peer.name)}${peer.paused ? ' (paused)' : ''}`}
              onClick={() => {
                setMenu(null);
                link.onFocusPeer(peer.id);
              }}
            >
              <span className="link-glyph">{linkGlyph(peer)}</span>
              <span className="link-peer-name">{peer.name}</span>
              <span className="link-peer-host">{peer.host}</span>
            </button>
          ))}
        </div>,
        document.body,
      )}
    </>
  );
}

// A subagent's state as shown on its row: its work in progress, or how it
// last stopped.
function subagentTone(info: SubagentInfo): 'running' | 'waiting' | 'unknown' | 'idle' | 'error' | 'cancelled' {
  if (info.state === 'running') return 'running';
  if (info.state === 'requires_action') return 'waiting';
  if (info.state === 'unknown') return 'unknown';
  if (info.stopReason === 'error') return 'error';
  if (info.stopReason === 'cancelled') return 'cancelled';
  return 'idle';
}

// "waiting on @x" for an agent whose ask has not been answered yet, with the
// time since the oldest open ask ticking once a second. A name whose session is
// in the rail focuses that session and reveals it, like the focus pane title.
function WaitingOnLine({ waiting }: { waiting: AgentWaitingOn[] }) {
  const sessions = useStore((s) => s.sessions);
  const hosts = useStore((s) => s.hosts);
  const [now, setNow] = useState(Date.now());
  useEffect(() => {
    const timer = window.setInterval(() => setNow(Date.now()), 1000);
    return () => window.clearInterval(timer);
  }, []);
  const since = Math.min(...waiting.map((w) => Date.parse(w.since)).filter((t) => !Number.isNaN(t)), now);
  const names = waiting.map((w) => addressLabel(w.to)).join(', ');
  return (
    <div className="session-waiting" title={`Waiting on ${names}`}>
      ⏳ waiting on {waiting.map((w, index) => {
        const label = addressLabel(w.to);
        const peer = findAgentByAddress(sessions, hosts, w.to);
        return (
          <Fragment key={w.requestId}>
            {index > 0 && ', '}
            {peer ? (
              <button
                type="button"
                className="session-waiting-peer"
                title={`Show ${label} in the sessions rail`}
                onClick={(e) => {
                  e.stopPropagation();
                  const { focus, revealInRail } = useStore.getState();
                  focus(peer.id);
                  revealInRail(peer.id);
                }}
              >
                {label}
              </button>
            ) : label}
          </Fragment>
        );
      })} · {formatElapsed(now - since)}
    </div>
  );
}

function buildSummaryText(build: SessionBuild): string {
  if (build.outdated) return `${build.pinned} → current ${build.current || 'unknown'}`;
  return build.current ? `${build.pinned} (current)` : build.pinned;
}

// The outdated-build notice in the details panel, with the action that moves
// the session: the same harness restart as the rail's context menu.
function BuildUpdate({ sessionId, build }: { sessionId: string; build: SessionBuild }) {
  const restartHarness = useStore((s) => s.restartHarness);
  const [restarting, setRestarting] = useState(false);
  const [error, setError] = useState('');
  return (
    <div className="session-build-update">
      <p>{buildExplanation(build)}</p>
      <button
        type="button"
        className="btn primary"
        disabled={restarting}
        onClick={() => {
          setRestarting(true);
          setError('');
          void restartHarness(sessionId).then((result) => {
            if (result.error) setError(result.error);
          }).finally(() => setRestarting(false));
        }}
      >
        {restarting ? 'Restarting harness…' : 'Restart on current build'}
      </button>
      {error && <div className="session-rename-error">{error}</div>}
    </div>
  );
}

function AgentDetails({
  agent,
  position,
  closing,
  onClose,
  onMove,
}: {
  agent: SessionView;
  position: { x: number; y: number };
  closing: boolean;
  onClose: () => void;
  onMove: (position: { x: number; y: number }) => void;
}) {
  const drag = useRef<{ offsetX: number; offsetY: number } | null>(null);
  const host = useStore((s) => s.hosts.find((candidate) => candidate.id === agent.hostId));
  const ws = agent.workspace;
  const profile = agent.profile;
  const gitState = ws.gitState === 'unknown' ? 'Unavailable' : (ws.gitState ?? 'Unavailable').replace(/_/g, ' ');
  const beginDrag = (event: React.PointerEvent<HTMLDivElement>) => {
    event.preventDefault();
    event.stopPropagation();
    drag.current = { offsetX: event.clientX - position.x, offsetY: event.clientY - position.y };
    event.currentTarget.setPointerCapture(event.pointerId);
  };
  const moveDrag = (event: React.PointerEvent<HTMLDivElement>) => {
    if (!drag.current) return;
    onMove({
      x: Math.max(8, Math.min(event.clientX - drag.current.offsetX, window.innerWidth - 80)),
      y: Math.max(8, Math.min(event.clientY - drag.current.offsetY, window.innerHeight - 42)),
    });
  };
  const endDrag = () => { drag.current = null; };
  const profileBits = [profile?.model, profile?.effort, profile?.permission].filter(Boolean);

  return (
    <section
      className={`session-details-popover${closing ? ' closing' : ''}`}
      style={{ left: position.x, top: position.y }}
      role="dialog"
      aria-label={`Details for ${agent.name}`}
      onPointerDown={(event) => event.stopPropagation()}
      onClick={(event) => event.stopPropagation()}
    >
      <div className="session-details-head" onPointerDown={beginDrag} onPointerMove={moveDrag} onPointerUp={endDrag} onPointerCancel={endDrag}>
        <div>
          <strong>{agent.name}</strong>
          <span className={`session-details-status ${agent.status}`}>{agent.status}</span>
        </div>
        <button type="button" aria-label="Close details" title="Close details" onPointerDown={(event) => event.stopPropagation()} onClick={onClose}>×</button>
      </div>
      <div className="session-details-body">
        <Detail label="Agent" value={agent.agent || 'Default agent'} />
        {agent.hostId && (
          <Detail
            label="Host"
            value={`${agent.hostName || agent.hostId}${host?.buildVersion ? ` · ${host.buildVersion}` : ''}`}
          />
        )}
        <Detail label="Profile" value={profileBits.join(' · ') || (profile?.id ? 'Saved profile' : 'No profile settings')} />
        {profile?.id && <Detail label="Profile ID" value={profile.id} mono />}
        {profile?.snapshot && <Detail label="Saved browser profile" value={profile.snapshot} mono />}
        <Detail label="Adapter" value={`${agent.adapter.toUpperCase()}${agent.canHandoff ? ' · CLI handoff available' : ''}`} />
        {agent.build && <Detail label="Harness build" value={buildSummaryText(agent.build)} mono />}
        {agent.build?.outdated && <BuildUpdate sessionId={agent.id} build={agent.build} />}
        <Detail label="Workspace" value={ws.kind === 'worktree' ? 'Isolated worktree' : ws.kind === 'sandbox' ? `Container, ${ws.repo}` : 'Existing directory'} />
        <Detail label="Worktree path" value={ws.cwd} mono />
        <Detail label="Repository root" value={ws.repoPath || 'Unavailable'} mono />
        <Detail label="Branch" value={ws.branch || 'Detached / not a branch'} mono />
        {ws.targetRef && <Detail label="Integration target" value={ws.targetRef.replace(/^refs\/(heads|remotes)\//, '')} mono />}
        <Detail label="Git status" value={`${gitState}${typeof ws.ahead === 'number' || typeof ws.behind === 'number' ? ` · ${ws.ahead ?? 0} ahead, ${ws.behind ?? 0} behind` : ''}`} />
        {ws.startCommit && <Detail label="Starting commit" value={ws.startCommit} mono />}
        <Detail label="Browser" value={agent.browserActive ? `${agent.browserOwner} has control` : 'Not started'} />
        {agent.browserInstances.length > 1 && <Detail label="Browser instances" value={agent.browserInstances.map((instance) => instance.name).join(', ')} />}
        {agent.pendingApprovals.length > 0 && <Detail label="Pending approvals" value={String(agent.pendingApprovals.length)} />}
      </div>
    </section>
  );
}

function Detail({ label, value, mono = false }: { label: string; value: string; mono?: boolean }) {
  return <div className="session-detail"><span>{label}</span><code className={mono ? '' : 'plain'} title={value}>{value}</code></div>;
}
