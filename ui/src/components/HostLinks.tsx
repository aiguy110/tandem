import { useCallback, useEffect, useId, useState } from 'react';
import type { FormEvent } from 'react';
import { LOCAL_HOST_ID, useStore } from '../store';
import type { HostLinkAccess, HostLinkInfo, HostLinkLevel, HostLinkList, HostPreview, LinkPath, TreeLinkInfo } from '../wire';
import { CheckTicketForm, Dialog, errorText, REFRESH_MS, remaining, TicketDialog } from './Invites';

// Lowest first; each level includes the ones before it.
const LEVELS: { level: HostLinkLevel; label: string; allows: string }[] = [
  { level: 'none', label: 'No access', allows: 'nothing' },
  { level: 'view', label: 'View', allows: 'see sessions, transcripts and terminals' },
  { level: 'message', label: 'Message', allows: 'also let agents message each other' },
  { level: 'operate', label: 'Operate', allows: 'also send prompts, answer approvals and type in terminals' },
  { level: 'admin', label: 'Admin', allows: 'do everything, including starting sessions and changing settings' },
];
const rank = (level: HostLinkLevel) => LEVELS.findIndex((entry) => entry.level === level);
const levelLabel = (level: HostLinkLevel) => level === 'none' ? 'none' : LEVELS[rank(level)].label;

const PATHS: Record<LinkPath, { label: string; title: string }> = {
  direct: { label: 'direct', title: 'The hosts are connected directly' },
  relayed: { label: 'relayed', title: 'The hosts are connected through an Iroh relay, which cannot read the traffic' },
  unreachable: { label: 'unreachable', title: 'The other host did not answer. This host keeps trying' },
};

const END_REASONS: Record<string, string> = {
  expired: 'Ticket expired',
  revoked: 'Unpaired here',
  revoked_by_peer: 'Unpaired by the other host',
  replaced: 'Replaced by a new pairing',
};

// Of a move that ended before it was done, which leaves the old link in use.
const MOVE_END_REASONS: Record<string, string> = {
  expired: 'Move not answered in time',
  revoked: 'Move given up here',
  revoked_by_peer: 'Move given up by the other host',
  declined: 'Move declined by the other host',
  failed: 'Move failed',
};

// The states of a link that is not in use yet, and the button that ends each.
const PENDING: Partial<Record<HostLinkInfo['state'], { status: string; end: string; act: string }>> = {
  issued: { status: 'Waiting for the other host to accept the move', end: 'Withdraw move', act: 'Withdraw' },
  offered: { status: 'Asks to move the link to Iroh: answer in the notifications', end: 'Decline move', act: 'Decline' },
  accepted: { status: 'Moving to Iroh. This host keeps trying until the hosts connect', end: 'Cancel move', act: 'Cancel' },
};

function LevelSelect({ label, max = 'admin', autoFocus, value, onChange }: {
  label: string;
  max?: HostLinkLevel;
  autoFocus?: boolean;
  value: HostLinkLevel;
  onChange: (level: HostLinkLevel) => void;
}) {
  return <label>{label}
    <select autoFocus={autoFocus} value={value} onChange={(e) => onChange(e.target.value as HostLinkLevel)}>
      {LEVELS.slice(0, rank(max) + 1).map(({ level, label: name, allows }) => <option key={level} value={level}>{level === 'none' ? name : `${name}: ${allows}`}</option>)}
    </select>
  </label>;
}

const NO_DIRECTION = 'Give access in at least one direction.';
const ADMIN_WARNING = 'Its owner can start agents and run commands here, as you can.';

// Creates a pairing ticket and shows it, once.
function PairHostDialog({ onClose }: { onClose: () => void }) {
  const createHostPairing = useStore((s) => s.createHostPairing);
  const [terms, setTerms] = useState<HostLinkAccess>({ access: 'operate', grants: 'none' });
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [created, setCreated] = useState<{ ticket: string; link: HostLinkInfo }>();

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (busy) return;
    if (terms.access === 'none' && terms.grants === 'none') return setError(NO_DIRECTION);
    setBusy(true);
    setError('');
    try {
      setCreated(await createHostPairing(terms));
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(false);
    }
  };
  if (created) {
    return <TicketDialog title="Pairing ticket" sub="Pairs one other host with this one" ticket={created.ticket} holder="pair their host with this one" onClose={onClose}>
      On the other host, open Fleet View, choose Enter ticket, and paste it.
      {created.link.expiresAt !== undefined && ` The ticket ends ${remaining(created.link.expiresAt - Date.now())}; the pairing lasts until either host ends it.`}
    </TicketDialog>;
  }
  return <Dialog title="Add host" sub="Links this host with one outside its fleet" dismissible={!busy} onClose={onClose}>
    <form className="invite-form" onSubmit={(e) => void submit(e)}>
      <div className="paddler-form">
        <LevelSelect autoFocus label="What this host asks to do there" value={terms.access} onChange={(access) => setTerms({ ...terms, access })} />
        <LevelSelect label="What the other host may do here" value={terms.grants} onChange={(grants) => setTerms({ ...terms, grants })} />
        {terms.grants === 'admin' && <p className="invite-warning">{ADMIN_WARNING}</p>}
        <p className="paddler-details-card">
          The other host can lower either level when it pairs. The pairing covers these two hosts only: neither sees the hosts behind the other.
          While it exists, this host stays reachable over Iroh, directly or through a relay that cannot read the traffic.
        </p>
      </div>
      {error && <div className="modal-err" role="alert">{error}</div>}
      <div className="foot">
        {busy && <span role="status">Creating… connecting to a relay can take a minute.</span>}
        <button type="button" className="btn" onClick={onClose}>Cancel</button>
        <button type="submit" className="btn primary" disabled={busy}>Create ticket</button>
      </div>
    </form>
  </Dialog>;
}

// Checks a pasted pairing ticket, shows what it offers, and pairs on confirmation.
function RedeemPairingDialog({ onClose }: { onClose: () => void }) {
  const checkHostPairing = useStore((s) => s.checkHostPairing);
  const redeemHostPairing = useStore((s) => s.redeemHostPairing);
  const [ticket, setTicket] = useState('');
  const [preview, setPreview] = useState<HostPreview>();
  const [terms, setTerms] = useState<HostLinkAccess>({ access: 'none', grants: 'none' });
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');

  const redeem = async (e: FormEvent) => {
    e.preventDefault();
    if (busy) return;
    if (terms.access === 'none' && terms.grants === 'none') return setError(NO_DIRECTION);
    setBusy(true);
    setError('');
    try {
      await redeemHostPairing(ticket, terms);
      onClose();
    } catch (err) {
      setError(errorText(err));
      setBusy(false);
    }
  };
  return <Dialog title="Enter pairing ticket" sub="Links this host with the one that made the ticket" dismissible={!ticket} onClose={() => { if (!busy) onClose(); }}>
    {preview
      ? <form className="invite-form" onSubmit={(e) => void redeem(e)}>
        <div className="paddler-form">
          <dl className="invite-preview">
            <dt>Host</dt><dd>{preview.peerHostName || 'unnamed'} <span className="paddler-faint">(the name it gives itself)</span></dd>
            <dt>Key</dt><dd><code>{preview.peerEndpoint}</code></dd>
          </dl>
          {preview.replaces && <p className="invite-warning">These hosts are paired already. This replaces that pairing and its access levels.</p>}
          <LevelSelect autoFocus label="What the other host may do here" max={preview.grants} value={terms.grants} onChange={(grants) => setTerms({ ...terms, grants })} />
          {terms.grants === 'admin' && <p className="invite-warning">{ADMIN_WARNING}</p>}
          <LevelSelect label="What this host may do there" max={preview.access} value={terms.access} onChange={(access) => setTerms({ ...terms, access })} />
          <p className="paddler-details-card">
            The ticket sets the highest levels. The pairing covers these two hosts only, and lasts until either one ends it.
          </p>
        </div>
        {error && <div className="modal-err" role="alert">{error}</div>}
        <div className="foot">
          {busy && <span role="status">Pairing…</span>}
          <button type="button" className="btn" disabled={busy} onClick={() => { setPreview(undefined); setError(''); }}>Back</button>
          <button type="submit" className="btn primary" disabled={busy}>Pair</button>
        </div>
      </form>
      : <CheckTicketForm ticket={ticket} onTicket={setTicket} check={checkHostPairing} onCancel={onClose}
        onChecked={(next) => { setPreview(next); setTerms({ access: next.access, grants: next.grants }); }} />}
  </Dialog>;
}

// Replaces the link with a parent or child by a pairing, once the other host
// agrees.
function MoveLinkDialog({ link, onClose }: { link: TreeLinkInfo; onClose: () => void }) {
  const moveHostLink = useStore((s) => s.moveHostLink);
  const [terms, setTerms] = useState<HostLinkAccess>({
    access: link.access === 'directory' ? 'none' : link.access,
    grants: link.grants === 'directory' ? 'none' : link.grants,
  });
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const name = link.peerName;

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (busy) return;
    if (terms.access === 'none' && terms.grants === 'none') return setError(NO_DIRECTION);
    setBusy(true);
    setError('');
    try {
      await moveHostLink(link.peerHost, terms);
      onClose();
    } catch (err) {
      setError(errorText(err));
      setBusy(false);
    }
  };
  return <Dialog title={`Move the link with ${name} to Iroh`} sub="Replaces the fleet link by a pairing" dismissible={!busy} onClose={onClose}>
    <form className="invite-form" onSubmit={(e) => void submit(e)}>
      <div className="paddler-form">
        <LevelSelect autoFocus label={`What this host may do on ${name}`} value={terms.access} onChange={(access) => setTerms({ ...terms, access })} />
        <LevelSelect label={`What ${name} may do here`} value={terms.grants} onChange={(grants) => setTerms({ ...terms, grants })} />
        {terms.grants === 'admin' && <p className="invite-warning">{ADMIN_WARNING}</p>}
        {rank(terms.access) < rank('message') && <p className="invite-warning">Agents here can no longer message agents on {name}.</p>}
        {rank(terms.grants) < rank('message') && <p className="invite-warning">Agents on {name} can no longer message agents here.</p>}
        {!!link.behind?.length && <p className="invite-warning">
          A pairing covers these two hosts only. This host no longer reaches {link.behind.join(', ')} through {name}.
        </p>}
        <p className="paddler-details-card">
          {name} has to agree, unless this host has admin access there. The old link stays in use until the new one works.
          After that neither host uses the old link again, even when Iroh cannot connect them.
        </p>
      </div>
      {error && <div className="modal-err" role="alert">{error}</div>}
      <div className="foot">
        {busy && <span role="status">Asking… connecting to a relay can take a minute.</span>}
        <button type="button" className="btn" disabled={busy} onClick={onClose}>Cancel</button>
        <button type="submit" className="btn primary" disabled={busy}>Move</button>
      </div>
    </form>
  </Dialog>;
}

function TreeLinkRow({ link, moving, onMove, removing, setRemoving }: {
  link: TreeLinkInfo;
  moving: boolean;
  onMove: () => void;
  // Whether the row asks to confirm the removal of the host.
  removing: boolean;
  setRemoving: (removing: boolean) => void;
}) {
  const removeHost = useStore((s) => s.removeHost);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const blocked = moving ? 'A move is under way' : !link.connected ? 'Both hosts must be connected' : undefined;
  const remove = async () => {
    setBusy(true);
    setError('');
    try {
      await removeHost(link.peerHost); // the daemon's hosts message refreshes the list
      setRemoving(false);
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(false);
    }
  };
  return <li>
    <div className="invite-main">
      <div className="invite-title"><span title={link.peerHost}>{link.peerName}</span></div>
      <div className="paddler-faint">
        {link.side === 'parent' ? 'Parent' : 'Child'} · its access here: {link.grants === 'directory' ? 'messages only' : levelLabel(link.grants)}
        {' '}· this host's access there: {link.access === 'directory' ? 'messages only' : levelLabel(link.access)}
        {moving && ` · ${blocked}`}
        {!link.connected && ` · offline${link.lastSeen ? `, last seen ${new Date(link.lastSeen).toLocaleString()}` : ''}`}
      </div>
      {removing && <p className="invite-warning">
        Its sessions, and any hosts behind it, leave this view, and its agents can no longer message agents here. Nothing on that machine is deleted.
        {link.connected && ' It is connected now, so it will ask to join again until its parent setting is cleared.'}
      </p>}
      {error && <div className="paddlers-error" role="alert">{error}</div>}
    </div>
    {removing
      ? <>
        <button type="button" className="btn danger" disabled={busy} aria-label={`Remove ${link.peerName}`} onClick={() => void remove()}>Remove</button>
        <button type="button" className="btn ghost" disabled={busy} autoFocus onClick={() => { setRemoving(false); setError(''); }}>Keep</button>
      </>
      : <>
        <button type="button" className="btn ghost" disabled={!!blocked} title={blocked} aria-label={`Move the link with ${link.peerName} to Iroh`} onClick={onMove}>Move to Iroh…</button>
        {link.side === 'child' && <button type="button" className="btn ghost" disabled={link.dialed} aria-label={`Remove ${link.peerName}…`}
          title={link.dialed ? 'This host connects to it because of settings.federation.children. Delete its entry there first.' : undefined}
          onClick={() => setRemoving(true)}>Remove…</button>}
      </>}
  </li>;
}

function HostLinkRow({ link, now, onChanged }: { link: HostLinkInfo; now: number; onChanged: () => Promise<void> }) {
  const setHostLinkGrants = useStore((s) => s.setHostLinkGrants);
  const unpairHost = useStore((s) => s.unpairHost);
  const [confirming, setConfirming] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const move = link.replaces ? PENDING[link.state] : undefined;
  const unused = link.state === 'issued' && !move;
  const over = link.state === 'ended' || ((unused || !!move) && link.expiresAt !== undefined && link.expiresAt <= now);
  const endReasons = link.replaces && link.pairedAt === undefined ? MOVE_END_REASONS : END_REASONS;
  const [endLabel, endAct] = move ? [move.end, move.act] : unused ? ['Withdraw ticket', 'Withdraw'] : ['Unpair', 'Unpair'];
  // A name given in Fleet View reaches the host list only.
  const shownName = useStore((s) => link.peerHost && s.hosts.find((host) => host.link && (host.nodeId ?? host.id) === link.peerHost)?.name);
  const name = shownName || link.peerName || link.peerHostName || link.peerHost || 'Unused pairing ticket';
  const path = link.state === 'active' && link.path ? PATHS[link.path] : undefined;

  const run = async (change: Promise<HostLinkInfo>) => {
    setBusy(true);
    setError('');
    try {
      await change;
      await onChanged();
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(false);
      setConfirming(false);
    }
  };
  return <li className={over ? 'ended' : undefined}>
    <div className="invite-main">
      <div className="invite-title">
        <span title={[link.peerHostName && `It calls itself ${link.peerHostName}`, link.peerEndpoint && `Key: ${link.peerEndpoint}`].filter(Boolean).join('\n')}>{name}</span>
        {path && <span className={`invite-path invite-path-${link.path}`} title={path.title}>{path.label}</span>}
      </div>
      {over
        ? <div className="paddler-faint">
          {endReasons[link.endReason ?? 'expired'] ?? link.endReason}, {new Date(link.endedAt ?? link.expiresAt ?? link.createdAt).toLocaleString()}
          {link.peerUnaware && ' · the other host has not been told yet'}
        </div>
        : unused || move
          ? <div className="paddler-faint">{move ? `${move.status} · its access here: ${levelLabel(link.grants)} · this host's access there: ${levelLabel(link.access)}` : `Asks for ${levelLabel(link.access)} there, offers ${levelLabel(link.grants)} here`}{link.expiresAt !== undefined && ` · ends ${remaining(link.expiresAt - now)}`}</div>
          : <div className="fleet-link-levels">
            <label>Its access here:{' '}
              <select aria-label={`What ${name} may do here`} value={link.grants} disabled={busy}
                onChange={(e) => void run(setHostLinkGrants(link.id, e.target.value as HostLinkLevel))}>
                {/* Without access either way there is no link: that is Unpair. */}
                {LEVELS.filter(({ level }) => level !== 'none' || link.access !== 'none' || link.grants === 'none').map(({ level, label, allows }) => <option key={level} value={level} title={allows}>{label}</option>)}
              </select>
            </label>
            <span>· this host's access there: {levelLabel(link.access)}</span>
            {link.peerUnaware && <span>· the other host has not been told yet</span>}
          </div>}
      {error && <div className="paddlers-error" role="alert">{error}</div>}
    </div>
    {!over && (confirming
      ? <>
        <button type="button" className="btn danger" disabled={busy} onClick={() => void run(unpairHost(link.id))}>{endLabel}</button>
        <button type="button" className="btn ghost" disabled={busy} onClick={() => setConfirming(false)}>Keep</button>
      </>
      : <button type="button" className="btn ghost" disabled={busy} aria-label={unused ? endLabel : `${endLabel} ${move ? 'with ' : ''}${name}`} onClick={() => setConfirming(true)}>{endAct}</button>)}
  </li>;
}

// The hosts linked with this one, and the tickets for more. `removing` is the
// child whose removal is being confirmed, which the graph can also start.
export function HostLinksSection({ removing, setRemoving }: { removing?: string; setRemoving: (peerHost?: string) => void }) {
  const hosts = useStore((s) => s.hosts);
  const conn = useStore((s) => s.conn);
  const version = useStore((s) => s.inviteVersions[LOCAL_HOST_ID] ?? 0);
  const listHostLinks = useStore((s) => s.listHostLinks);
  const [{ links, treeLinks }, setLinks] = useState<HostLinkList>({ links: [], treeLinks: [] });
  const [error, setError] = useState('');
  const [now, setNow] = useState(Date.now);
  const [dialog, setDialog] = useState<'create' | 'redeem' | TreeLinkInfo>();
  const titleId = useId();
  const load = useCallback(async (signal?: AbortSignal) => {
    try {
      const next = await listHostLinks(signal);
      if (signal?.aborted) return;
      setLinks(next);
      setNow(Date.now());
      setError('');
    } catch (err) {
      if (!signal?.aborted) setError(errorText(err));
    }
  }, [listHostLinks]);
  useEffect(() => {
    if (conn !== 'connected') return;
    const controller = new AbortController();
    void load(controller.signal);
    const timer = setInterval(() => void load(controller.signal), REFRESH_MS);
    return () => {
      controller.abort();
      clearInterval(timer);
    };
  }, [load, conn, version, hosts]);
  const close = () => {
    setDialog(undefined);
    void load();
  };
  return <section className="invites" aria-labelledby={titleId}>
    <div className="invites-head">
      <span className="insp-links-title" id={titleId}>Paired hosts</span>
      <span className="insp-hint">Link a host outside this fleet, with an access level for each direction.</span>
      <span className="invites-acts">
        <button type="button" className="btn ghost" onClick={() => setDialog('create')}>Add host…</button>
        <button type="button" className="btn ghost" onClick={() => setDialog('redeem')}>Enter ticket…</button>
      </span>
    </div>
    {error && <div className="paddlers-error" role="alert">Could not list paired hosts: {error}</div>}
    {links.length > 0 && <ul className="invite-list" aria-label="Paired hosts and tickets">
      {links.map((link) => <HostLinkRow key={link.id} link={link} now={now} onChanged={load} />)}
    </ul>}
    {treeLinks.length > 0 && <>
      <div className="invites-head fleet-tree-head">
        <span className="insp-links-title">Fleet links</span>
        <span className="insp-hint">This host's links with its parent and children. A link can move to Iroh, and a child can be removed.</span>
      </div>
      <ul className="invite-list" aria-label="Fleet links">
        {treeLinks.map((link) => <TreeLinkRow key={link.peerHost} link={link} onMove={() => setDialog(link)}
          removing={removing === link.peerHost} setRemoving={(on) => setRemoving(on ? link.peerHost : undefined)}
          moving={links.some((l) => l.peerHost === link.peerHost && l.replaces && l.state in PENDING)} />)}
      </ul>
    </>}
    {typeof dialog === 'object' && <MoveLinkDialog link={dialog} onClose={close} />}
    {dialog === 'create' && <PairHostDialog onClose={close} />}
    {dialog === 'redeem' && <RedeemPairingDialog onClose={close} />}
  </section>;
}
