// The command registry: stable IDs → actions, the single source both the keymap
// and the command palette resolve against (docs/spawn-and-workspaces.md D10).

import { useStore, allApprovals } from '../store';
import type { PaneId } from '../store';
import { controllableHosts } from '../messaging';

export interface Command {
  id: string;
  title: string;
  subtitle?: string;
  run: () => void;
  enabled?: () => boolean;
}

const paneCmd = (pane: PaneId, n: number, label: string): Command => ({
  id: `pane.${pane}`,
  title: `Pane: ${label}`,
  subtitle: `Switch focus to the ${label} pane (${n})`,
  run: () => useStore.getState().setPane(pane),
  enabled: () => !!useStore.getState().focusedId,
});

export function buildCommands(): Command[] {
  const s = () => useStore.getState();
  return [
    { id: 'agent.spawn', title: 'Spawn session…', subtitle: 'Open the dir-first quick-spawn palette', run: () => s().setModal('spawn') },
    { id: 'agent.resume', title: 'Resume session…', subtitle: 'Search past and active sessions, grouped by repo', run: () => s().setModal('resume') },
    { id: 'automation.open', title: 'Automation…', subtitle: 'Scheduled scripts on each host: health, next run, wake target, recent runs', run: () => s().openOrchestration({ tab: 'schedules' }) },
    { id: 'artifacts.gallery', title: 'Artifacts Gallery', subtitle: 'Browse HTML artifacts published by every session', run: () => s().setModal('artifacts') },
    { id: 'fleet.open', title: 'Fleet View', subtitle: 'See Tandem nodes and their child → parent links', run: () => s().setModal('fleet') },
    { id: 'inference.open', title: 'Inference…', subtitle: 'Which model each feature uses on each host, and where the setting comes from', run: () => s().setModal('inference') },
    { id: 'adapters.manage', title: 'Manage ACP adapters…', subtitle: 'Update or roll back managed ACP bridge versions', run: () => s().setModal('adapters') },
    { id: 'mcp.manage', title: 'Manage MCP servers…', subtitle: 'Sign in to remote MCP servers that require OAuth', run: () => s().setModal('mcp') },
    { id: 'invites.open', title: 'Agent invites…', subtitle: 'Links with agents outside your fleet, and the relays they use', run: () => s().setModal('invites') },
    { id: 'cleanup.open', title: 'Clean up sessions & worktrees…', subtitle: 'Archive idle sessions and delete stale worktrees, with a guard on unsaved work', run: () => s().setModal('cleanup') },
    {
      id: 'agent.spawn.sibling',
      title: 'Spawn sibling session',
      subtitle: 'New session in the focused repo (new worktree)',
      enabled: () => !!s().focusedId,
      run: () => {
        const st = s();
        const a = st.focusedId ? st.sessions[st.focusedId] : undefined;
        if (a && a.workspace.kind === 'worktree' && a.workspace.repoPath) {
          const targetRef = a.workspace.targetRef ?? 'HEAD';
          void st.spawn({
            adapter: 'acp',
            agent: a.agent,
            workspace: {
              kind: 'worktree',
              repo: a.workspace.repoPath,
              branchMode: 'create',
              source: { ref: targetRef },
              integration: a.workspace.targetRef ? { kind: a.workspace.targetKind ?? 'detached', ref: a.workspace.targetRef } : undefined,
            },
          });
          return;
        } else {
          st.setModal('spawn');
        }
      },
    },
    {
      id: 'agent.spawn.sibling.dependent',
      title: 'Spawn dependent sibling session',
      subtitle: 'New session starting from the focused session’s current commits',
      enabled: () => {
        const st = s();
        const a = st.focusedId ? st.sessions[st.focusedId] : undefined;
        return !!a && a.workspace.kind === 'worktree' && !!a.workspace.repoPath && !!a.workspace.branch;
      },
      run: () => {
        const st = s();
        const a = st.focusedId ? st.sessions[st.focusedId] : undefined;
        if (!a || a.workspace.kind !== 'worktree' || !a.workspace.repoPath || !a.workspace.branch) return;
        void st.spawn({
          adapter: 'acp',
          agent: a.agent,
          workspace: {
            kind: 'worktree',
            repo: a.workspace.repoPath,
            branchMode: 'create',
            source: { ref: `refs/heads/${a.workspace.branch}` },
            integration: a.workspace.targetRef ? { kind: a.workspace.targetKind ?? 'detached', ref: a.workspace.targetRef } : undefined,
          },
        });
      },
    },
    { id: 'palette.open', title: 'Command palette', subtitle: 'All commands', run: () => s().setModal('command') },
    { id: 'quick.send', title: 'Quick send to a paddler…', subtitle: 'Queue a message in a standing paddler’s inbox without leaving what you are doing', run: () => s().setModal('quick-send') },
    { id: 'paddler.new', title: 'New paddler…', subtitle: 'Create a standing agent with a charter and memory that persist across sessions', run: () => s().setModal('paddler-new') },
    { id: 'orchestration.open', title: 'Triggers, schedules, timers & intents…', subtitle: 'Review what wakes your agents: approve proposals, pause triggers and scheduled scripts, cancel timers and intents', run: () => s().openOrchestration({ tab: 'triggers' }) },
    { id: 'nav.goToAgent', title: 'Go to session…', subtitle: 'Jump to an active or past session by name', run: () => s().setModal('resume') },
    { id: 'nav.next', title: 'Next session', subtitle: 'Move down the session rail', run: () => s().nav(1) },
    { id: 'nav.prev', title: 'Previous session', subtitle: 'Move up the session rail', run: () => s().nav(-1) },
    paneCmd('chat', 1, 'Chat'),
    paneCmd('shell', 2, 'Terminal'),
    paneCmd('diff', 3, 'Diff'),
    paneCmd('browser', 4, 'Browser'),
    {
      id: 'approvals.approveFocused',
      title: 'Approve top request',
      subtitle: 'Allow the most-urgent pending approval',
      enabled: () => allApprovals(s()).length > 0,
      run: () => {
        const top = allApprovals(s())[0];
        if (top) {
          const plain = top.approval.options.filter((o) => !o.group);
          const allow = plain.find((o) => /allow|yes|approve/i.test(o.name)) ?? plain[0];
          s().respond(top.sessionId, top.approval.reqId, allow.optionId);
          s().focus(top.sessionId);
        }
      },
    },
    {
      id: 'approvals.denyFocused',
      title: 'Deny top request',
      subtitle: 'Reject the most-urgent pending approval',
      enabled: () => allApprovals(s()).length > 0,
      run: () => {
        const top = allApprovals(s())[0];
        if (top) {
          const plain = top.approval.options.filter((o) => !o.group);
          const deny = plain.find((o) => /reject|deny|no/i.test(o.name)) ?? plain[plain.length - 1];
          s().respond(top.sessionId, top.approval.reqId, deny.optionId);
          s().focus(top.sessionId);
        }
      },
    },
    {
      id: 'agent.interrupt',
      title: 'Interrupt session',
      subtitle: 'Cancel the focused session’s current turn',
      enabled: () => {
        const st = s();
        return !!st.focusedId && st.sessions[st.focusedId]?.status === 'working';
      },
      run: () => {
        const st = s();
        if (st.focusedId) st.interrupt(st.focusedId);
      },
    },
    {
      id: 'agent.close',
      title: 'Close session',
      subtitle: 'Tear down the focused session (keeps its branch)',
      enabled: () => !!s().focusedId,
      run: () => {
        const st = s();
        if (!st.focusedId) return;
        void st.closeAgent(st.focusedId).then((r) => {
          if (r.error?.startsWith('dirty_worktree')) {
            if (confirm(`${st.focusedId} has uncommitted changes. Force close and drop the checkout? (branch is kept)`)) {
              void st.closeAgent(st.focusedId!, true);
            }
          }
        });
      },
    },
    {
      id: 'agent.copyLink',
      title: 'Copy link to session',
      subtitle: 'A URL that opens Tandem with the focused session',
      enabled: () => !!s().focusedId,
      run: () => {
        const id = s().focusedId;
        if (id) void s().copySessionLink(id);
      },
    },
    {
      id: 'agent.lineage',
      title: 'Show lineage tree',
      subtitle: 'Which session started the focused one, and what they all led to',
      enabled: () => !!s().focusedId,
      run: () => s().setModal('lineage'),
    },
    {
      id: 'browser.toggleWheel',
      title: 'Take / release the wheel',
      subtitle: 'Grab or hand back control of the focused session’s shared browser',
      enabled: () => {
        const st = s();
        return !!st.focusedId && !!st.sessions[st.focusedId]?.browserActive;
      },
      run: () => {
        const st = s();
        if (st.focusedId) {
          st.setPane('browser');
          st.toggleWheel(st.focusedId);
        }
      },
    },
    {
      id: 'messaging.pause',
      title: 'Pause agent messaging',
      subtitle: 'Kill switch: stop agents messaging each other on every host you can operate',
      // Unknown state counts as not paused, so the switch is always reachable.
      enabled: () => controllableHosts(s().hosts).some((host) => !s().messagingPausedByHost[host.id]),
      run: () => void s().setMessagingPaused(true),
    },
    {
      id: 'messaging.resume',
      title: 'Resume agent messaging',
      subtitle: 'Let agents message each other again on every host you can operate',
      enabled: () => controllableHosts(s().hosts).some((host) => s().messagingPausedByHost[host.id]),
      run: () => void s().setMessagingPaused(false),
    },
    { id: 'appearance.open', title: 'Appearance…', subtitle: 'Theme and app / terminal font sizes', run: () => s().setModal('appearance') },
    { id: 'theme.toggle', title: 'Toggle theme', subtitle: 'Switch light / dark', run: () => s().toggleTheme() },
    { id: 'inspector.toggle', title: 'Toggle inspector', subtitle: 'Show / hide the bottom inspector', run: () => s().toggleInspector() },
  ];
}

// Convenience lookup used by the global key handler.
export function runCommand(id: string): void {
  const cmd = buildCommands().find((c) => c.id === id);
  if (cmd && (!cmd.enabled || cmd.enabled())) cmd.run();
}
