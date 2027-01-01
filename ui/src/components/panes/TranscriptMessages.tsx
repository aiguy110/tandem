import { subagentPeer, useStore } from '../../store';
import type { SessionView } from '../../store';
import type { AgentAddress, AgentEnvelope, FederationHost, PromptBlock, QueuedPrompt } from '../../wire';
import { addressRef, sessionRef, findAgentByAddress } from '../../messaging';
import { renderMarkdown } from '../../markdown';
import type { TranscriptItem } from './transcriptProjection';
import { handleCodeCopyClick } from './TranscriptMarkdown';
import { TranscriptImage } from './TranscriptUserMessage';

function agentPeerRef(sessions: Record<string, SessionView>, hosts: FederationHost[], peer: AgentAddress): string {
  const session = findAgentByAddress(sessions, hosts, peer);
  return session ? sessionRef(session, hosts) : addressRef(hosts, peer);
}

function agentMessageKind(envelope: AgentEnvelope): string {
  return envelope.kind === 'system' && envelope.system?.event ? `system · ${envelope.system.event}` : envelope.progress ? 'progress' : envelope.kind;
}

const INBOX_SOURCE_LABEL: Record<string, string> = {
  timer_fired: 'timer', trigger_fired: 'trigger', intent_fired: 'standing intent', script_reported: 'script', quick_send: 'quick send',
};

export function blocksText(blocks: PromptBlock[], separator: string): string {
  return blocks.filter((block): block is Extract<PromptBlock, { type: 'text' }> => block.type === 'text').map((block) => block.text).join(separator).trim();
}

// The blocks the user wrote for a queued prompt, without the notes Tandem
// appends for the agent; null when someone or something else wrote it.
export function queuedUserBlocks({ blocks, event }: QueuedPrompt): PromptBlock[] | null {
  if (!event) return blocks;
  if (event.kind === 'user_message' && event.orchestration?.source === 'quick_send') return event.blocks ?? [{ type: 'text', text: event.text ?? '' }];
  return null;
}

export function QueuedPromptPreview({ queued }: { queued: QueuedPrompt }) {
  const { event } = queued;
  const envelope = event?.kind === 'agent_message' ? event.envelope : null;
  const peerRef = useStore((s) => (envelope ? agentPeerRef(s.sessions, s.hosts, envelope.from) : ''));
  if (envelope) {
    return <>
      <span className="prompt-queue-peer" title={`Message from ${peerRef}`}>✉ {peerRef}</span>
      <span className="agent-msg-kind">{agentMessageKind(envelope)}</span>
      <span className="prompt-queue-preview" title={envelope.body}>{envelope.body || envelope.attachments?.map((file) => file.name).join(', ')}</span>
    </>;
  }
  const blocks = queuedUserBlocks(queued) ?? queued.blocks;
  const source = event?.kind === 'user_message' ? event.orchestration?.source : undefined;
  const images = blocks.filter((block) => block.type === 'image').length;
  const preview = blocksText(blocks, ' ') || `${images} image${images === 1 ? '' : 's'}`;
  return <>
    {source && <span className="agent-msg-kind">{INBOX_SOURCE_LABEL[source] ?? source.replace(/_/g, ' ')}</span>}
    <span className="prompt-queue-preview" title={preview}>{preview}</span>
  </>;
}

// A message to or from another agent (docs/agent-messaging.md). The peer name
// opens that agent; data-envelope-id lets the peer's transcript be scrolled to
// the card for the same envelope.
export function AgentMessageCard({ item, enterClass, onOpenPeer }: { item: Extract<TranscriptItem, { kind: 'agent-message' }>; enterClass: string; onOpenPeer: (peer: AgentAddress, envelopeId: string, direction: 'in' | 'out') => void }) {
  const hosts = useStore((s) => s.hosts);
  const sessions = useStore((s) => s.sessions);
  const { envelope, direction } = item;
  const peer = direction === 'in' ? envelope.from : envelope.to;
  const peerRef = agentPeerRef(sessions, hosts, peer);
  const kind = agentMessageKind(envelope);
  return (
    <section
      className={`agent-msg ${direction} kind-${envelope.kind}${item.error ? ' failed' : ''}${enterClass}`}
      data-envelope-id={envelope.id}
      aria-label={direction === 'in' ? 'Message from another agent' : 'Message to another agent'}
    >
      <header className="agent-msg-head">
        <span className="agent-msg-dir">{direction === 'in' ? '✉ from' : '→'}</span>
        <button type="button" className="agent-msg-peer" title={`Open ${peerRef}`} onClick={() => onOpenPeer(peer, envelope.id, direction)}>
          {peerRef}
        </button>
        <span className="agent-msg-kind">{kind}</span>
        <span className={`agent-msg-status ${item.status}`}>{item.status}{item.error ? ` · ${item.error}` : ''}</span>
      </header>
      {envelope.body && <div className="agent-msg-body markdown" dangerouslySetInnerHTML={{ __html: renderMarkdown(envelope.body) }} onClick={handleCodeCopyClick} />}
      {envelope.attachments?.map((file, i) => file.assetId
        ? <TranscriptImage key={i} block={{ type: 'image', assetId: file.assetId, mimeType: file.mimeType ?? 'image/jpeg', name: file.name }} />
        : <div key={i} className="agent-msg-body">📎 {file.name}</div>)}
    </section>
  );
}

// A message between this session and another session of its ACP subagent
// tree (docs/subagents.md): Claude's delegation to a subagent and its reply,
// which stand in for the Agent/Task tool call, or omp's agent messaging. The
// peer opens that session.
export function SessionMessageCard({ item, sessionId, enterClass }: { item: Extract<TranscriptItem, { kind: 'session-message' }>; sessionId: string; enterClass: string }) {
  const sessions = useStore((s) => s.sessions);
  const focus = useStore((s) => s.focus);
  const from = sessions[sessionId];
  const peer = from ? subagentPeer(sessions, from, item.peer) : undefined;
  const label = peer?.subagent?.title || peer?.name || item.peer;
  return (
    <section className={`agent-msg session-msg ${item.direction}${enterClass}`} aria-label={item.direction === 'in' ? 'Message from a subagent session' : 'Message to a subagent session'}>
      <header className="agent-msg-head">
        <span className="agent-msg-dir">{item.direction === 'in' ? '✉ from' : '→'}</span>
        {peer ? (
          <button type="button" className="agent-msg-peer" title={`Open ${label}`} onClick={() => { focus(peer.id); useStore.getState().revealInRail(peer.id); }}>{label}</button>
        ) : (
          <span className="agent-msg-peer">{label}</span>
        )}
        {peer?.subagent && <span className="agent-msg-kind">{peer.subagent.description || 'subagent'}</span>}
      </header>
      <div className="agent-msg-body markdown" dangerouslySetInnerHTML={{ __html: renderMarkdown(item.text) }} onClick={handleCodeCopyClick} />
    </section>
  );
}

// Buttons on a tool call that launched or operates on subagent sessions,
// each focusing that session. Ids without a known session render nothing.
export function SubagentLinks({ sessionId, externalIds }: { sessionId: string; externalIds: string[] }) {
  const sessions = useStore((s) => s.sessions);
  const focus = useStore((s) => s.focus);
  const from = sessions[sessionId];
  const targets = from ? externalIds.flatMap((id) => {
    const target = subagentPeer(sessions, from, id);
    return target?.subagent?.externalId === id ? [target] : [];
  }) : [];
  if (targets.length === 0) return null;
  return (
    <span className="subagent-links">
      {targets.map((target) => (
        <button
          key={target.id}
          type="button"
          className="subagent-link"
          title={`Open subagent session ${target.subagent?.title || target.name}`}
          onClick={(event) => { event.stopPropagation(); focus(target.id); useStore.getState().revealInRail(target.id); }}
        >
          Open {target.subagent?.title || target.name} ↗
        </button>
      ))}
    </span>
  );
}
