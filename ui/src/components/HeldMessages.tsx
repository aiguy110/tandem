import { useCallback, useEffect, useState } from 'react';
import { AD_HOC_PEER_TOKEN, inviteMention } from '../adHocPeer';
import { LOCAL_HOST_ID, useStore } from '../store';
import type { HeldInvite, HeldMessage } from '../wire';
import { CreateInviteDialog, END_REASONS, errorText, inviteDeadline, REFRESH_MS, remaining, type InviteTarget } from './Invites';

// The messages a host keeps until their invites are redeemed, kept current.
// Empty for hosts that this browser may not administer or that are too old.
export function useHeldMessages(hostId: string | undefined, enabled: boolean) {
  const conn = useStore((s) => s.conn);
  const version = useStore((s) => s.inviteVersions[hostId ?? LOCAL_HOST_ID] ?? 0);
  const listHeldMessages = useStore((s) => s.listHeldMessages);
  const [messages, setMessages] = useState<HeldMessage[]>([]);
  const [now, setNow] = useState(Date.now);
  const load = useCallback(async (signal?: AbortSignal) => {
    try {
      const next = await listHeldMessages(hostId, signal);
      if (signal?.aborted) return;
      setMessages(next);
      setNow(Date.now());
    } catch (err) {
      // The last list stays: a row may have a new ticket open.
      if (!signal?.aborted) console.warn('Could not list waiting messages', { hostId, error: errorText(err) });
    }
  }, [listHeldMessages, hostId]);
  useEffect(() => setMessages([]), [hostId, enabled]);
  useEffect(() => {
    if (!enabled || conn !== 'connected') return;
    const controller = new AbortController();
    void load(controller.signal);
    const timer = setInterval(() => void load(controller.signal), REFRESH_MS);
    return () => {
      controller.abort();
      clearInterval(timer);
    };
  }, [load, enabled, conn, version]);
  return { messages, now, reload: load };
}

const isOver = (invite: HeldInvite, now: number) => invite.state === 'ended' || inviteDeadline(invite) <= now;

function statusText({ state, error, invites }: HeldMessage, now: number): string {
  if (state === 'failed') return `Not sent: ${error ?? 'unknown error'}`;
  const over = invites.find((invite) => isOver(invite, now));
  if (over) return `Not sent: the invite ${over.endReason === 'agent_gone' ? 'ended, its agent is gone' : `was ${END_REASONS[over.endReason ?? 'expired'] ?? over.endReason}`}`;
  const waiting = invites.filter((invite) => invite.state === 'issued');
  if (state === 'sending' || waiting.length === 0) return 'Linked, sending…';
  const first = waiting.reduce((a, b) => (inviteDeadline(b) < inviteDeadline(a) ? b : a));
  return `${first.checkedAt ? 'The other host opened the invite. Waiting for it to be redeemed' : 'Waiting for the invite to be redeemed'}, ends ${remaining(inviteDeadline(first) - now)}`;
}

// The text to edit, or null for a message with more than text. A mention whose
// invite is over becomes bare again, so sending asks for a new one.
function editableText(message: HeldMessage, now: number): string | null {
  const { blocks = [], files = [] } = message;
  if (files.length > 0 || blocks.some((block) => block.type !== 'text')) return null;
  const text = message.text ?? blocks.flatMap((block) => (block.type === 'text' ? [block.text] : [])).join('\n\n');
  return message.invites.filter((invite) => isOver(invite, now)).reduce((out, { token }) => out.replaceAll(inviteMention(token), AD_HOC_PEER_TOKEN), text);
}

function previewText({ text, blocks = [], files = [] }: HeldMessage): string {
  const parts = text ? [text] : blocks.flatMap((block) => (block.type === 'text' ? [block.text] : block.type === 'quote' ? [block.comment || block.quote] : []));
  const names = files.map((file) => file.name).join(', ');
  return [...parts, names && `[${names}]`].filter(Boolean).join(' ') || 'image';
}

// Messages that go out once an invite they mention is redeemed.
export function HeldMessages({ hostId, messages, now, reload, targetOf, editing }: {
  hostId?: string;
  messages: HeldMessage[];
  now: number;
  reload: () => Promise<void>;
  // The agent a message is for, as a new invite names it.
  targetOf: (message: HeldMessage) => InviteTarget;
  editing: {
    // Why a message cannot be edited now, or null.
    blocked: () => string | null;
    // Takes the text of a message that no longer waits.
    fill: (text: string, message: HeldMessage) => void;
  };
}) {
  const removeHeldMessage = useStore((s) => s.removeHeldMessage);
  const resumeHeldMessage = useStore((s) => s.resumeHeldMessage);
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  // The message and mention a new invite is being made for.
  const [inviting, setInviting] = useState<{ id: string; token: string; target: InviteTarget }>();

  const act = async (change: () => Promise<unknown>) => {
    if (busy) return;
    setBusy(true);
    setError('');
    try {
      await change();
      await reload();
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(false);
    }
  };
  const edit = (message: HeldMessage, text: string) => {
    const blocked = editing.blocked();
    if (blocked) return setError(blocked);
    void act(async () => {
      await removeHeldMessage(message.id, hostId);
      editing.fill(text, message);
    });
  };
  return <>
    {messages.length > 0 && <div className="prompt-queue held-messages" role="group" aria-label="Waiting for a link">
      <div className="prompt-queue-header"><span>Waiting for a link ({messages.length})</span></div>
      {messages.map((message) => {
        const over = message.state === 'waiting' ? message.invites.find((invite) => isOver(invite, now)) : undefined;
        const text = editableText(message, now);
        const preview = previewText(message);
        const sending = message.state === 'sending';
        return <div className="prompt-queue-row" key={message.id}>
          <div className="held-message">
            <span className="prompt-queue-preview" title={preview}>{message.slug ? `@${message.slug}: ${preview}` : preview}</span>
            <span className={`held-status${over || message.state === 'failed' ? ' over' : ''}`} role="status">{statusText(message, now)}</span>
          </div>
          {over && <button type="button" disabled={busy} onClick={() => setInviting({ id: message.id, token: over.token, target: targetOf(message) })}>New invite…</button>}
          {message.state === 'failed' && <button type="button" disabled={busy} onClick={() => void act(() => resumeHeldMessage(message.id, undefined, hostId))}>Retry</button>}
          {!sending && text !== null && <button type="button" disabled={busy} onClick={() => edit(message, text)}>Edit</button>}
          {!sending && <button type="button" disabled={busy} title="Discard this message" aria-label="Discard waiting message" onClick={() => void act(() => removeHeldMessage(message.id, hostId))}>×</button>}
        </div>;
      })}
    </div>}
    {error && <div className="held-error" role="alert">{error}</div>}
    {inviting && <CreateInviteDialog
      target={inviting.target}
      note="Your message goes out when the invite is redeemed."
      onClose={(invite) => {
        setInviting(undefined);
        if (invite) void act(() => resumeHeldMessage(inviting.id, { token: inviting.token, inviteId: invite.id }, hostId));
      }}
    />}
  </>;
}
