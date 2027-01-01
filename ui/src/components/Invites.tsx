import { useCallback, useEffect, useId, useState } from 'react';
import type { FormEvent, ReactNode } from 'react';
import { createPortal } from 'react-dom';
import { isLocalHost, LOCAL_HOST_ID, useStore } from '../store';
import { addressLabel, adminHosts, hostRefLabel } from '../messaging';
import type { CreatedInvite, InviteAgent, InviteInfo, InvitePreview, InviteTerms, LinkPath, RelaySettings, RelayStatus } from '../wire';

// The agent an invite dialog links, and the host it is on (absent = this one).
export interface InviteTarget {
  hostId?: string;
  agent: InviteAgent;
  // Display name, without the '@'.
  name: string;
}

// The start of an agent invite ticket (internal/invites/ticket.go).
const INVITE_TICKET_PREFIX = 'tandem-invite-1:';

// The invite ticket a pasted text consists of, without the line breaks that
// chat apps and terminals add; null for any other text.
export function pastedInviteTicket(text: string): string | null {
  if (!text.trimStart().startsWith(INVITE_TICKET_PREFIX)) return null;
  const ticket = text.replace(/\s+/g, '');
  return /^[\w-]+$/.test(ticket.slice(INVITE_TICKET_PREFIX.length)) ? ticket : null;
}

const DEFAULT_BUDGET = 60;
const MAX_BUDGET = 10_000;
const HOUR = 3_600;
const DAY = 24 * HOUR;
const MAX_LIFETIME = 30 * DAY;
const LIFETIMES = [
  { sec: HOUR, label: '1 hour' },
  { sec: DAY, label: '1 day' },
  { sec: 7 * DAY, label: '7 days' },
];
// Expiry is not broadcast, so open lists look again this often.
export const REFRESH_MS = 60_000;

export const errorText = (err: unknown) => (err instanceof Error ? err.message : String(err));

const PATH_LABELS: Record<LinkPath, { label: string; title: string }> = {
  direct: { label: 'direct', title: 'The hosts are connected directly' },
  relayed: { label: 'relayed', title: 'The hosts are connected through an Iroh relay, which cannot read the messages' },
  unreachable: { label: 'unreachable', title: 'The other host did not answer; queued messages are retried until the link ends' },
};

export const END_REASONS: Record<string, string> = {
  expired: 'expired',
  revoked: 'revoked here',
  revoked_by_peer: 'revoked by the other host',
  agent_gone: 'its agent is gone',
};

// When an invite or link ends by itself. An unused phrase ends sooner than the
// link it would make.
export const inviteDeadline = ({ state, expiresAt, redeemBy }: InviteInfo) =>
  (state === 'issued' && redeemBy ? Math.min(redeemBy, expiresAt) : expiresAt);

export function remaining(ms: number): string {
  // Rounded, so a link made for a day does not at once end in 23 h.
  const minutes = Math.round(ms / 60_000);
  if (minutes < 1) return 'in under a minute';
  if (minutes < 120) return `in ${minutes} min`;
  const hours = Math.round(minutes / 60);
  return hours < 48 ? `in ${hours} h` : `in ${Math.round(hours / 24)} days`;
}

// What a link allows, as seen from the agent on this side.
function scopeText({ budgetIn, budgetOut }: { budgetIn: number; budgetOut: number }): string {
  if (budgetOut === 0) return `receives only, ${budgetIn}/h`;
  if (budgetIn === 0) return `sends only, ${budgetOut}/h`;
  return `${budgetIn}/h in, ${budgetOut}/h out`;
}

// A dialog that may open over another modal or the composer. It renders at the
// end of the body, and keeps its events from the React ancestors below it: an
// Escape here must not close them too, nor a hotkey reach the app.
export function Dialog({ title, sub, dismissible = true, onClose, children }: {
  title: string;
  sub: string;
  // Whether clicking outside closes it.
  dismissible?: boolean;
  onClose: () => void;
  children: ReactNode;
}) {
  const id = useId();
  // Read while rendering, before an autoFocus inside takes the focus.
  const [opener] = useState(() => document.activeElement);
  useEffect(() => () => {
    if (opener instanceof HTMLElement && opener.isConnected) opener.focus();
  }, [opener]);
  const stop = (e: { stopPropagation: () => void }) => e.stopPropagation();
  return createPortal(
    <div
      className="modal-scrim"
      onMouseDown={(e) => {
        e.stopPropagation();
        if (e.target !== e.currentTarget) return;
        e.preventDefault();
        if (dismissible) onClose();
      }}
      onKeyDown={(e) => {
        e.stopPropagation();
        if (e.key === 'Escape') onClose();
      }}
      onKeyUp={stop} onClick={stop} onPaste={stop} onSubmit={stop}
      onDragEnter={stop} onDragOver={stop} onDragLeave={stop} onDrop={stop}
    >
      <div className="modal adapter-modal paddler-modal invite-dialog" role="dialog" aria-modal="true" aria-labelledby={id} tabIndex={-1}>
        <div className="automation-header">
          <div><div className="primary" id={id}>{title}</div><div className="sub">{sub}</div></div>
          <button type="button" className="automation-close" onClick={onClose} aria-label={`Close ${title}`}>×</button>
        </div>
        {children}
      </div>
    </div>,
    document.body,
  );
}

// Shows a new ticket or phrase, which is never shown again. `holder` says what
// anyone who has it can do.
export function TicketDialog({ title, sub, ticket, isPhrase = false, holder, onClose, children }: {
  title: string;
  sub: string;
  ticket: string;
  isPhrase?: boolean;
  holder: string;
  onClose: () => void;
  children: ReactNode;
}) {
  const noun = isPhrase ? 'phrase' : 'ticket';
  const [copied, setCopied] = useState(false);
  const [error, setError] = useState('');
  const copy = async () => {
    try {
      await navigator.clipboard.writeText(ticket);
      setCopied(true);
      setError('');
    } catch {
      setError(`Could not copy the ${noun}. Select it and copy it manually.`);
    }
  };
  return <Dialog title={title} sub={sub} dismissible={false} onClose={onClose}>
    <div className="paddler-form">
      <label>{isPhrase ? 'Phrase' : 'Ticket'}
        <textarea className={isPhrase ? 'invite-phrase' : 'invite-ticket'} readOnly rows={isPhrase ? 2 : 4} value={ticket} autoFocus onFocus={(e) => e.currentTarget.select()} />
      </label>
      <p className="invite-warning">{isPhrase
        ? `Read it out or write it down before you close this: it is not shown again. The first to use it can ${holder}, so make sure nobody else hears it. It works once.`
        : `Copy it now: it is not shown again. Anyone who has it can ${holder}, so send it privately. It works once.`}</p>
      <p className="paddler-details-card">{children}</p>
    </div>
    {error && <div className="modal-err" role="alert">{error}</div>}
    <div className="foot">
      <button type="button" className="btn" onClick={onClose}>Done</button>
      <button type="button" className="btn primary" onClick={() => void copy()}>{copied ? 'Copied' : `Copy ${noun}`}</button>
    </div>
  </Dialog>;
}

// Takes a pasted ticket or a typed phrase, and asks its issuer what it offers.
export function CheckTicketForm<T>({ ticket, submitLabel, onTicket, check, onChecked, onCancel, alternative }: {
  ticket: string;
  submitLabel: string;
  onTicket: (ticket: string) => void;
  check: (ticket: string, signal: AbortSignal) => Promise<T>;
  onChecked: (preview: T) => void;
  onCancel: () => void;
  alternative?: ReactNode;
}) {
  const [checking, setChecking] = useState<AbortController>();
  const [error, setError] = useState('');
  // Only a phrase has spaces; chat apps and terminals break tickets into lines.
  const isPhrase = (text: string) => !text.trimStart().startsWith('tandem-');
  useEffect(() => () => checking?.abort(), [checking]);
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (!ticket.trim() || checking) return;
    const controller = new AbortController();
    setChecking(controller);
    setError('');
    try {
      const preview = await check(ticket, controller.signal);
      if (!controller.signal.aborted) onChecked(preview);
    } catch (err) {
      if (!controller.signal.aborted) setError(errorText(err));
    } finally {
      if (!controller.signal.aborted) setChecking(undefined);
    }
  };
  return <form className="invite-form" onSubmit={(e) => void submit(e)}>
    <div className="paddler-form">
      <label>Ticket or phrase
        <input autoFocus required autoComplete="off" autoCapitalize="none" spellCheck={false} value={ticket} disabled={!!checking}
          onChange={(e) => onTicket(isPhrase(e.target.value) ? e.target.value : e.target.value.replace(/\s+/g, ''))} />
      </label>
      <p className="paddler-details-card">
        Checking does not use it up. It contacts the host that issued it over Iroh, directly or through a relay that cannot read the traffic.
        A phrase is first looked up in the BitTorrent network and two public relays for it, which see the IP address of the host that looks.
      </p>
    </div>
    {error && <div className="modal-err" role="alert">{error}</div>}
    <div className="foot">
      {checking ? <span role="status">{isPhrase(ticket) ? 'Looking up the phrase and contacting the other host…' : 'Contacting the other host…'}</span> : alternative}
      <button type="button" className="btn" onClick={onCancel}>Cancel</button>
      <button type="submit" className="btn primary" disabled={!ticket.trim() || !!checking}>{submitLabel}</button>
    </div>
  </form>;
}

// How long the link lasts. `limit` caps it (an importer cannot outlast the
// invite) and adds the choice of keeping it. onChange gets undefined for that
// choice, NaN for a time that is not allowed.
function LifetimeField({ limit, onChange }: { limit?: { sec: number; label: string }; onChange: (sec: number | undefined) => void }) {
  const max = limit?.sec ?? MAX_LIFETIME;
  const presets = LIFETIMES.filter(({ sec }) => sec < max);
  const [choice, setChoice] = useState(limit ? 'keep' : String(DAY));
  const [amount, setAmount] = useState('3');
  const [unit, setUnit] = useState(DAY);
  const custom = (nextAmount: string, nextUnit: number) => {
    const sec = Math.round(Number(nextAmount) * nextUnit);
    onChange(sec >= 60 && sec <= max ? sec : NaN);
  };
  return <div className="paddler-form-pair">
    <label>{limit ? 'Ends' : 'Lasts for'}
      <select autoFocus={!limit} value={choice} onChange={(e) => {
        const next = e.target.value;
        setChoice(next);
        if (next === 'keep') onChange(undefined);
        else if (next === 'custom') custom(amount, unit);
        else onChange(Number(next));
      }}>
        {limit && <option value="keep">{limit.label}</option>}
        {presets.map(({ sec, label }) => <option key={sec} value={sec}>{limit ? `In ${label}` : label}</option>)}
        <option value="custom">Custom…</option>
      </select>
    </label>
    {choice === 'custom' && <label>{limit ? 'Time from now' : 'Time, up to 30 days'}
      <span className="invite-custom-time">
        <input type="number" min={0} step="any" required aria-label="Amount of time" value={amount}
          onChange={(e) => { setAmount(e.target.value); custom(e.target.value, unit); }} />
        <select aria-label="Unit of time" value={unit} onChange={(e) => { const next = Number(e.target.value); setUnit(next); custom(amount, next); }}>
          <option value={60}>minutes</option>
          <option value={HOUR}>hours</option>
          <option value={DAY}>days</option>
        </select>
      </span>
    </label>}
  </div>;
}

function BudgetField({ label, max = MAX_BUDGET, min = 1, value, onChange }: { label: string; max?: number; min?: number; value: string; onChange: (value: string) => void }) {
  return <label>{label}
    <input type="number" min={min} max={max} step={1} required value={value} onChange={(e) => onChange(e.target.value)} />
  </label>;
}

// Chooses between a ticket and a phrase.
export function HandOverField({ asPhrase, onChange }: { asPhrase: boolean; onChange: (asPhrase: boolean) => void }) {
  return <>
    <label>Hand it over as
      <select value={asPhrase ? 'phrase' : 'ticket'} onChange={(e) => onChange(e.target.value === 'phrase')}>
        <option value="ticket">A ticket to copy and paste</option>
        <option value="phrase">A phrase of four words to read out or type</option>
      </select>
    </label>
    {asPhrase && <p className="paddler-details-card">
      The phrase works for up to an hour. Until it is used, this host publishes its address, encrypted with the phrase, in the public BitTorrent network and through two relays for it.
      They see this host's IP address, but not what the record says.
    </p>}
  </>;
}

type Direction = 'both' | 'in' | 'out';

// Creates an invite to one agent and shows its ticket or phrase, once. onClose
// gets the invite if one was created. `note` says what becomes of the text it
// is for.
export function CreateInviteDialog({ target, note, onClose }: { target: InviteTarget; note?: string; onClose: (created?: InviteInfo) => void }) {
  const createInvite = useStore((s) => s.createInvite);
  const [direction, setDirection] = useState<Direction>('both');
  const [budgetIn, setBudgetIn] = useState(String(DEFAULT_BUDGET));
  const [budgetOut, setBudgetOut] = useState(String(DEFAULT_BUDGET));
  const [lifetime, setLifetime] = useState<number | undefined>(DAY);
  const [asPhrase, setAsPhrase] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [created, setCreated] = useState<CreatedInvite>();

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (busy) return;
    if (Number.isNaN(lifetime)) {
      setError('An invite lasts from 1 minute to 30 days.');
      return;
    }
    setBusy(true);
    setError('');
    try {
      setCreated(await createInvite(target.agent, {
        budgetIn: direction === 'out' ? 0 : Number(budgetIn),
        budgetOut: direction === 'in' ? 0 : Number(budgetOut),
        lifetimeSec: lifetime,
        ...(asPhrase ? { phrase: true } : {}),
      }, target.hostId));
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(false);
    }
  };
  const name = `@${target.name}`;
  if (created) {
    const shared = { sub: `Links one agent on another host with ${name}`, holder: 'link their agent', onClose: () => onClose(created.invite) };
    const ends = new Date(created.invite.expiresAt).toLocaleString();
    if (created.phrase) {
      const redeemBy = inviteDeadline(created.invite);
      return <TicketDialog title="Invite phrase" ticket={created.phrase} isPhrase {...shared}>
        On the other host, which needs Tandem v0.129 or later, choose Redeem invite for the agent to link and type the four words.
        {redeemBy < created.invite.expiresAt
          ? ` The phrase works until ${new Date(redeemBy).toLocaleString()}. The link then lasts until ${ends}.`
          : ` The phrase and the link both end ${ends}.`}{note && ` ${note}`}
      </TicketDialog>;
    }
    return <TicketDialog title="Invite ticket" ticket={created.ticket ?? ''} {...shared}>
      {asPhrase && 'The Tandem on this agent\'s host is too old for phrases, so it made a ticket instead. '}
      On the other host, choose Redeem invite for the agent to link or, from Tandem v0.116, paste it into a prompt to that agent.
      The ticket and the link both end {ends}.{note && ` ${note}`}
    </TicketDialog>;
  }
  return <Dialog title="Create invite" sub={`Lets one agent on a host outside your fleet exchange messages with ${name}`} dismissible={!busy} onClose={() => onClose()}>
    <form className="invite-form" onSubmit={(e) => void submit(e)}>
      <div className="paddler-form">
        <LifetimeField onChange={setLifetime} />
        <label>Who may send messages
          <select value={direction} onChange={(e) => setDirection(e.target.value as Direction)}>
            <option value="both">Both agents</option>
            <option value="in">Only the other agent, to {name}</option>
            <option value="out">Only {name}, to the other agent</option>
          </select>
        </label>
        <div className="paddler-form-pair">
          {direction !== 'out' && <BudgetField label={`Messages per hour to ${name}`} value={budgetIn} onChange={setBudgetIn} />}
          {direction !== 'in' && <BudgetField label={`Messages per hour from ${name}`} value={budgetOut} onChange={setBudgetOut} />}
        </div>
        <HandOverField asPhrase={asPhrase} onChange={setAsPhrase} />
        <p className="paddler-details-card">
          The invite carries messages only. The other host sees nothing else here and does not join your fleet.
          While an invite or link exists, this host stays reachable over Iroh, directly or through a relay that cannot read the messages.
        </p>
      </div>
      {error && <div className="modal-err" role="alert">{error}</div>}
      <div className="foot">
        {busy && <span role="status">{asPhrase ? 'Creating and publishing… this can take a minute.' : 'Creating… connecting to a relay can take a minute.'}</span>}
        <button type="button" className="btn" onClick={() => onClose()}>Cancel</button>
        <button type="submit" className="btn primary" disabled={busy}>Create invite</button>
      </div>
    </form>
  </Dialog>;
}

// Checks a ticket or phrase, shows what it offers, and links the agent on
// confirmation. onRedeemed is called once, before onClose. A ticket pasted
// elsewhere (`initialTicket`) is filled in but not checked: that contacts its
// issuer, which the user decides.
export function RedeemInviteDialog({ target, initialTicket = '', onRedeemed, onCreateInstead, onClose }: {
  target: InviteTarget;
  initialTicket?: string;
  onRedeemed?: (invite: InviteInfo) => void;
  // Offers to create an invite, for a user who has no ticket.
  onCreateInstead?: () => void;
  onClose: () => void;
}) {
  const checkInvite = useStore((s) => s.checkInvite);
  const redeemInvite = useStore((s) => s.redeemInvite);
  const [ticket, setTicket] = useState(initialTicket);
  const [preview, setPreview] = useState<InvitePreview>();
  const [redeeming, setRedeeming] = useState(false);
  const [error, setError] = useState('');

  const redeem = async (terms: InviteTerms & { alias?: string }) => {
    setRedeeming(true);
    setError('');
    try {
      const invite = await redeemInvite(ticket, target.agent, terms, target.hostId);
      onRedeemed?.(invite);
      onClose();
    } catch (err) {
      setError(errorText(err));
      setRedeeming(false);
    }
  };

  const name = `@${target.name}`;
  // It stays open while redeeming: the outcome decides what becomes of the draft.
  return <Dialog title="Redeem invite" sub={`Links ${name} with an agent on a host outside your fleet`} dismissible={!ticket} onClose={() => { if (!redeeming) onClose(); }}>
    {preview
      ? <RedeemForm preview={preview} name={name} busy={redeeming} error={error} onError={setError}
        onBack={() => { setPreview(undefined); setError(''); }} onSubmit={(terms) => void redeem(terms)} />
      : <CheckTicketForm submitLabel="Check invite" ticket={ticket} onTicket={setTicket} check={(text, signal) => checkInvite(text, target.hostId, signal)}
        onChecked={setPreview} onCancel={onClose}
        alternative={onCreateInstead && <button type="button" className="btn" onClick={onCreateInstead}>Create invite instead…</button>} />}
  </Dialog>;
}

function RedeemForm({ preview, name, busy, error, onError, onBack, onSubmit }: {
  preview: InvitePreview;
  name: string;
  busy: boolean;
  error: string;
  onError: (error: string) => void;
  onBack: () => void;
  onSubmit: (terms: InviteTerms & { alias?: string }) => void;
}) {
  const [alias, setAlias] = useState('');
  const [budgetIn, setBudgetIn] = useState(String(preview.budgetIn));
  const [budgetOut, setBudgetOut] = useState(String(preview.budgetOut));
  const [lifetime, setLifetime] = useState<number>();
  const [left] = useState(() => Math.floor((preview.expiresAt - Date.now()) / 1000));
  const peer = addressLabel(preview.peer);
  const deadline = new Date(preview.expiresAt).toLocaleString();

  const submit = (e: FormEvent) => {
    e.preventDefault();
    if (busy) return;
    if (Number.isNaN(lifetime)) return onError('Choose at least a minute, and no later than the invite ends.');
    if (Number(budgetIn) + Number(budgetOut) === 0) return onError('Allow messages in at least one direction.');
    onSubmit({
      ...(alias.trim() ? { alias: alias.trim() } : {}),
      // Only what was narrowed; the issuer's terms apply otherwise.
      ...(Number(budgetIn) < preview.budgetIn ? { budgetIn: Number(budgetIn) } : {}),
      ...(Number(budgetOut) < preview.budgetOut ? { budgetOut: Number(budgetOut) } : {}),
      ...(lifetime === undefined ? {} : { lifetimeSec: lifetime }),
    });
  };
  return <form className="invite-form" onSubmit={submit}>
    <div className="paddler-form">
      <dl className="invite-preview">
        <dt>Agent</dt><dd>{peer}</dd>
        <dt>Host</dt><dd>{preview.peerHostName || 'unnamed'} <span className="paddler-faint">(the name it gives itself)</span></dd>
        <dt>Key</dt><dd><code>{preview.peerEndpoint}</code></dd>
        <dt>Allows</dt><dd>{preview.budgetOut === 0 ? `${peer} to message ${name}` : preview.budgetIn === 0 ? `${name} to message ${peer}` : 'messages both ways'}</dd>
        <dt>Ends</dt><dd>{deadline}</dd>
      </dl>
      {preview.actsForOwner && <p className="invite-warning">Messages from {peer} may act for the owner of its host. {name} treats those as coming from that owner, not from you.</p>}
      <label>Name for its host here (optional)
        <input autoFocus autoComplete="off" autoCapitalize="none" spellCheck={false} placeholder={preview.peerHostName} value={alias}
          pattern="[A-Za-z0-9][A-Za-z0-9._\-]*" title="Letters, digits, '.', '_' and '-', starting with a letter or digit" onChange={(e) => setAlias(e.target.value)} />
      </label>
      <div className="paddler-form-pair">
        {preview.budgetIn > 0 && <BudgetField label={`Messages per hour from ${peer} (up to ${preview.budgetIn})`} min={0} max={preview.budgetIn} value={budgetIn} onChange={setBudgetIn} />}
        {preview.budgetOut > 0 && <BudgetField label={`Messages per hour to ${peer} (up to ${preview.budgetOut})`} min={0} max={preview.budgetOut} value={budgetOut} onChange={setBudgetOut} />}
      </div>
      <LifetimeField limit={{ sec: left, label: 'When the invite does' }} onChange={setLifetime} />
      <p className="paddler-details-card">Neither host joins the other's fleet. While the link lasts, this host stays reachable over Iroh. You can revoke it at any time.</p>
    </div>
    {error && <div className="modal-err" role="alert">{error}</div>}
    <div className="foot">
      {busy && <span role="status">Linking…</span>}
      <button type="button" className="btn" disabled={busy} onClick={onBack}>Back</button>
      <button type="submit" className="btn primary" disabled={busy}>Redeem invite</button>
    </div>
  </form>;
}

// The invites and links of one agent, or of a whole host, kept current. `now`
// moves with each refresh, so an ended link stops showing as live.
export function useInvites(hostId: string | undefined, sessionId?: string, slug?: string) {
  const conn = useStore((s) => s.conn);
  const version = useStore((s) => s.inviteVersions[hostId ?? LOCAL_HOST_ID] ?? 0);
  const listInvites = useStore((s) => s.listInvites);
  const [invites, setInvites] = useState<InviteInfo[]>();
  const [error, setError] = useState('');
  const [now, setNow] = useState(Date.now);
  const load = useCallback(async (signal?: AbortSignal) => {
    try {
      const next = await listInvites(hostId, sessionId ? { sessionId } : slug ? { slug } : undefined, signal);
      if (signal?.aborted) return;
      setInvites(next);
      setNow(Date.now());
      setError('');
    } catch (err) {
      if (!signal?.aborted) setError(errorText(err));
    }
  }, [listInvites, hostId, sessionId, slug]);
  // Another host's or agent's list must not show meanwhile.
  useEffect(() => setInvites(undefined), [hostId, sessionId, slug]);
  useEffect(() => {
    if (conn !== 'connected') return;
    const controller = new AbortController();
    void load(controller.signal);
    const timer = setInterval(() => void load(controller.signal), REFRESH_MS);
    return () => {
      controller.abort();
      clearInterval(timer);
    };
  }, [load, conn, version]);
  return { invites, error, now, reload: load };
}

export function InviteList({ hostId, invites, now, showAgent = false, reload }: {
  hostId?: string;
  invites: InviteInfo[];
  now: number;
  showAgent?: boolean;
  reload: () => Promise<void>;
}) {
  const revokeInvite = useStore((s) => s.revokeInvite);
  const [showEnded, setShowEnded] = useState(false);
  const [confirming, setConfirming] = useState<string>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const hasEnded = (invite: InviteInfo) => invite.state === 'ended' || inviteDeadline(invite) <= now;
  const live = invites.filter((invite) => !hasEnded(invite));
  const ended = invites.filter(hasEnded);

  const revoke = async (id: string) => {
    setBusy(true);
    setError('');
    try {
      await revokeInvite(id, hostId);
      await reload();
      setConfirming(undefined);
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(false);
    }
  };
  const row = (invite: InviteInfo) => {
    const over = hasEnded(invite);
    const path = !over && invite.state === 'active' ? invite.path && PATH_LABELS[invite.path] : undefined;
    const label = invite.peer ? addressLabel(invite.peer) : 'unused invite';
    return <li key={invite.id} className={over ? 'ended' : undefined}>
      <div className="invite-main">
        <div className="invite-title">
          {invite.peer
            ? <code title={[invite.peerHostName && `The host calls itself ${invite.peerHostName}`, invite.peerEndpoint && `Key: ${invite.peerEndpoint}`].filter(Boolean).join('\n')}>{invite.peer.ref ?? label}</code>
            : <span>Unused invite</span>}
          {path && <span className={`invite-path invite-path-${invite.path}`} title={path.title}>{path.label}</span>}
        </div>
        <div className="paddler-faint">
          {showAgent && `with ${addressLabel(invite.agent)} · `}
          {over
            ? `${END_REASONS[invite.endReason ?? 'expired'] ?? invite.endReason}, ${new Date(invite.endedAt ?? inviteDeadline(invite)).toLocaleString()}${invite.peerUnaware ? ' · the other host has not been told yet' : ''}`
            : <>{scopeText(invite)} · <span title={new Date(inviteDeadline(invite)).toLocaleString()}>ends {remaining(inviteDeadline(invite) - now)}</span></>}
          {invite.introducedBy && <> · <span title="Made because you mentioned one agent to the other there. A new mention renews it.">introduced by {invite.introducedBy}</span></>}
        </div>
      </div>
      {!over && (confirming === invite.id
        ? <>
          <button type="button" className="btn danger" disabled={busy} onClick={() => void revoke(invite.id)}>{invite.state === 'issued' ? 'Withdraw invite' : 'End link'}</button>
          <button type="button" className="btn ghost" disabled={busy} onClick={() => setConfirming(undefined)}>Keep</button>
        </>
        : <button type="button" className="btn ghost" disabled={busy} aria-label={`Revoke ${label}`} onClick={() => setConfirming(invite.id)}>Revoke</button>)}
    </li>;
  };
  return <>
    {live.length > 0 && <ul className="invite-list" aria-label="Invites and links">{live.map(row)}</ul>}
    {error && <div className="paddlers-error" role="alert">{error}</div>}
    {ended.length > 0 && <>
      <button type="button" className="orch-link invite-ended-toggle" aria-expanded={showEnded} onClick={() => setShowEnded((shown) => !shown)}>
        {showEnded ? 'Hide ended' : `Show ${ended.length} ended`}
      </button>
      {showEnded && <ul className="invite-list" aria-label="Ended invites and links">{ended.map(row)}</ul>}
    </>}
  </>;
}

// One agent's links with agents outside the fleet, in the Inspector and
// Paddler Details. Shown only for hosts this browser may administer.
export function InviteSection({ target }: { target: InviteTarget }) {
  const sessionId = 'sessionId' in target.agent ? target.agent.sessionId : undefined;
  const slug = 'slug' in target.agent ? target.agent.slug : undefined;
  const { invites, error, now, reload } = useInvites(target.hostId, sessionId, slug);
  const [dialog, setDialog] = useState<'create' | 'redeem'>();
  const titleId = useId();
  // A dialog is about the agent it was opened for.
  useEffect(() => setDialog(undefined), [target.hostId, sessionId, slug]);
  return <section className="invites" aria-labelledby={titleId}>
    <div className="invites-head">
      <span className="insp-links-title" id={titleId}>Outside your fleet</span>
      <span className="insp-hint">Link @{target.name} with one agent on someone else's host, for a limited time.</span>
      <span className="invites-acts">
        <button type="button" className="btn ghost" onClick={() => setDialog('create')}>Create invite…</button>
        <button type="button" className="btn ghost" onClick={() => setDialog('redeem')}>Redeem invite…</button>
      </span>
    </div>
    {invites && <InviteList hostId={target.hostId} invites={invites} now={now} reload={reload} />}
    {error && <div className="paddler-faint">Could not list invites: {error}</div>}
    {dialog === 'create' && <CreateInviteDialog target={target} onClose={() => { setDialog(undefined); void reload(); }} />}
    {dialog === 'redeem' && <RedeemInviteDialog target={target} onClose={() => { setDialog(undefined); void reload(); }} />}
  </section>;
}

// Every invite and link of a host, and the relays it uses for them.
export function InvitesModal() {
  const setModal = useStore((s) => s.setModal);
  const hosts = useStore((s) => s.hosts);
  const [picked, setPicked] = useState(LOCAL_HOST_ID);
  const choices = adminHosts(hosts);
  const selected = choices.some((host) => host.id === picked) ? picked : LOCAL_HOST_ID;
  const hostId = isLocalHost(selected) || choices.find((host) => host.id === selected)?.local ? undefined : selected;
  const { invites, error, now, reload } = useInvites(hostId);
  const close = () => setModal('none');
  return <div className="modal-scrim" onMouseDown={(e) => e.target === e.currentTarget && close()}>
    <div className="modal adapter-modal paddler-modal" role="dialog" aria-modal="true" aria-labelledby="invites-title" tabIndex={-1} onKeyDown={(e) => e.key === 'Escape' && close()}>
      <div className="automation-header">
        <div><div className="primary" id="invites-title">Agent invites</div><div className="sub">Links with agents on hosts outside your fleet. Create or redeem one from a session's Inspector or a paddler's Access tab, or type @ad-hoc-peer in a prompt. A ticket pasted into a prompt can be redeemed there.</div></div>
        <button type="button" className="automation-close" onClick={close} aria-label="Close agent invites">×</button>
      </div>
      <div className="paddler-details">
        {choices.length > 1 && <label className="invite-host">Host
          <select value={selected} onChange={(e) => setPicked(e.target.value)}>
            {choices.map((host) => <option key={host.id} value={host.id}>{host.local ? `${hostRefLabel(hosts, host)} (this host)` : hostRefLabel(hosts, host)}</option>)}
          </select>
        </label>}
        <section className="invites-all" aria-label="Invites and links">
          <h3>Invites and links</h3>
          {error && <div className="paddlers-error" role="alert">{error}</div>}
          {!invites && !error && <div className="paddlers-empty" role="status">Loading invites…</div>}
          {invites?.length === 0 && <div className="paddlers-empty">None on this host.</div>}
          {invites && <InviteList key={hostId ?? ''} hostId={hostId} invites={invites} now={now} showAgent reload={reload} />}
        </section>
        <RelaySection key={hostId ?? ''} hostId={hostId} />
      </div>
    </div>
  </div>;
}

function RelaySection({ hostId }: { hostId?: string }) {
  const conn = useStore((s) => s.conn);
  const version = useStore((s) => s.inviteVersions[hostId ?? LOCAL_HOST_ID] ?? 0);
  const request = useStore((s) => s.requestRelaySettings);
  const [status, setStatus] = useState<RelayStatus>();
  // Unsaved edits, which a refreshed status must not overwrite.
  const [draft, setDraft] = useState<{ public: boolean; custom: string }>();
  const [saving, setSaving] = useState(false);
  const [saved, setSaved] = useState(false);
  const [error, setError] = useState('');
  useEffect(() => {
    if (conn !== 'connected') return;
    const controller = new AbortController();
    request(hostId, undefined, controller.signal).then(
      (next) => { if (!controller.signal.aborted) setStatus(next); },
      (err) => { if (!controller.signal.aborted) setError(errorText(err)); },
    );
    return () => controller.abort();
  }, [request, hostId, conn, version]);

  const form = draft ?? (status && { public: status.public, custom: status.custom.join('\n') });
  const edit = (patch: Partial<{ public: boolean; custom: string }>) => {
    if (!form) return;
    setDraft({ ...form, ...patch });
    setSaved(false);
  };
  const save = async (e: FormEvent) => {
    e.preventDefault();
    if (!form || saving) return;
    const relays: RelaySettings = { public: form.public, custom: form.custom.split(/\s+/).filter(Boolean) };
    setSaving(true);
    setError('');
    try {
      setStatus(await request(hostId, relays));
      setDraft(undefined);
      setSaved(true);
    } catch (err) {
      setError(errorText(err));
    } finally {
      setSaving(false);
    }
  };
  return <section aria-label="Relays">
    <h3>Relays</h3>
    <p className="paddler-details-card">Relays help two hosts find each other, and carry their traffic when they cannot connect directly. They cannot read it.</p>
    {status && !status.available && <p className="invite-warning">This build of Tandem has no Iroh helper, so it cannot use invites.</p>}
    {form && <form className="invite-relays" onSubmit={(e) => void save(e)}>
      <label className="paddler-check"><input type="checkbox" checked={form.public} disabled={saving} onChange={(e) => edit({ public: e.target.checked })} /> Use Iroh's public relays</label>
      <label>Your own relays, one URL per line
        <textarea rows={2} spellCheck={false} placeholder="https://relay.example.net" value={form.custom} disabled={saving} onChange={(e) => edit({ custom: e.target.value })} />
      </label>
      {!form.public && !form.custom.trim() && <p className="invite-warning">Without a relay, only hosts that can reach this one directly, such as on the same network, can use its invites.</p>}
      <p className="paddler-details-card">Changes apply at once and links keep working. Tickets already issued still name the old relays, so replace unused ones.</p>
      <div className="paddler-details-acts">
        <button type="submit" className="btn" disabled={saving || !draft}>{saving ? 'Saving…' : 'Save relays'}</button>
        {saved && <span className="paddler-faint" role="status">Saved</span>}
      </div>
    </form>}
    {error && <div className="paddlers-error" role="alert">{error}</div>}
    {status && <dl className="invite-preview">
      <dt>Status</dt><dd>{status.running ? (status.connected?.length ? `Connected to ${status.connected.join(', ')}` : 'Running, not connected to a relay') : 'Off: no invites or links need it'}</dd>
      {status.error && <><dt>Problem</dt><dd>{status.error}</dd></>}
      {status.endpointId && <><dt>Key</dt><dd><code>{status.endpointId}</code></dd></>}
    </dl>}
  </section>;
}
