import { useState } from 'react';
import { useStore } from '../store';
import { absoluteTime, editableSpec, parseTriggerSpec, triggerSummary } from '../orchestration';
import type { TriggerSpec, TriggerView } from '../wire';

const diffFields = ['name', 'match', 'action', 'debounceSec', 'maxPerHour'] as const;

// The fields a replacement changes, old and new, as display text.
function changedFields(old: TriggerView, next: TriggerSpec, proposal: TriggerView): { field: string; from: string; to: string }[] {
  const effective = { ...next, debounceSec: next.debounceSec ?? proposal.debounceSec, maxPerHour: next.maxPerHour ?? proposal.maxPerHour };
  const show = (value: unknown) => (typeof value === 'string' ? value : JSON.stringify(value));
  return diffFields
    .map((field) => ({ field, from: show(old[field]), to: show(effective[field]) }))
    .filter(({ from, to }) => from !== to);
}

// Review of an agent-proposed trigger. Nothing fires until the human approves;
// the reviewer may edit the spec first. Denying deletes the proposal.
export function TriggerProposalModal() {
  const target = useStore((s) => s.triggerProposal);
  // A remote host's lists may arrive after the modal opens; the review starts
  // over then, since its editor is seeded from the proposal.
  const known = useStore((s) => !!target && !!s.orchestrationByHost[target.hostId]?.lists?.triggers.some((trigger) => trigger.id === target.id));
  return target ? <TriggerProposalReview key={`${target.hostId}/${target.id}/${known}`} id={target.id} hostId={target.hostId} /> : null;
}

function TriggerProposalReview({ id, hostId }: { id: string; hostId: string }) {
  const orchestration = useStore((s) => s.orchestrationByHost[hostId]);
  const triggers = orchestration?.lists?.triggers;
  const proposal = triggers?.find((trigger) => trigger.id === id && trigger.status === 'proposed');
  const replaced = proposal?.replaces ? triggers?.find((trigger) => trigger.id === proposal.replaces) : undefined;
  const setModal = useStore((s) => s.setModal);
  const resolve = useStore((s) => s.resolveTrigger);
  const [initial] = useState(() => (proposal ? JSON.stringify(editableSpec(proposal), null, 2) : ''));
  const [specText, setSpecText] = useState(initial);
  const [busy, setBusy] = useState<'approve' | 'deny' | null>(null);
  const [error, setError] = useState('');

  const parsed = parseTriggerSpec(specText);
  const parseError = 'error' in parsed ? parsed.error : '';
  const summarySpec = 'spec' in parsed ? parsed.spec : proposal;

  const decide = async (approve: boolean) => {
    if (!proposal) return;
    if (approve && 'error' in parsed) return;
    setBusy(approve ? 'approve' : 'deny');
    setError('');
    try {
      const edited = approve && 'spec' in parsed && specText !== initial ? parsed.spec : undefined;
      const result = await resolve(proposal.id, approve, edited, hostId);
      if (result.error) setError(result.error);
      else if (useStore.getState().triggerProposal?.id === id) setModal('none');
    } finally {
      setBusy(null);
    }
  };

  const proposer = proposal ? (proposal.proposerName || proposal.proposerSessionId || proposal.owner) : '';
  const kind = proposal?.replaces ? 'Trigger change' : 'Trigger proposal';
  const changes = proposal && replaced && 'spec' in parsed ? changedFields(replaced, parsed.spec, proposal) : [];
  return <div className="modal-scrim" onMouseDown={(e) => e.target === e.currentTarget && setModal('none')}>
    <div className="modal adapter-modal paddler-modal" role="dialog" aria-modal="true" aria-labelledby="trigger-proposal-title" onKeyDown={(e) => { if (e.key === 'Escape') setModal('none'); }}>
      <div className="automation-header">
        <div>
          <div className="primary" id="trigger-proposal-title">{proposal ? `${kind}: ${proposal.name} from ${proposer}` : kind}</div>
          {proposal && <div className="sub">Owner <code>{proposal.owner}</code> · proposed {absoluteTime(proposal.createdAt)}</div>}
        </div>
        <button type="button" className="automation-close" onClick={() => setModal('none')} aria-label="Close trigger proposal" autoFocus>×</button>
      </div>
      {!proposal ? <div className="paddler-form"><div className="paddlers-empty">{triggers ? 'This proposal was already resolved.' : orchestration?.error ?? 'Loading…'}</div></div> : <div className="paddler-form">
        {summarySpec && <div className="trigger-summary">{triggerSummary(summarySpec, proposal.owner)}</div>}
        {proposal.reason && <div className="trigger-reason"><span>Reason</span> <q>{proposal.reason}</q></div>}
        {proposal.replaces && (replaced ? <div className="trigger-replaces">
          <div className="trigger-reason"><span>Replaces</span> {replaced.name} <code>{replaced.id}</code> ({replaced.status}). Approving updates it in place and keeps its fire history.</div>
          {changes.length === 0 ? <div className="paddlers-empty">No changes.</div> : <table className="trigger-diff">
            <thead><tr><th>Field</th><th>Now</th><th>Proposed</th></tr></thead>
            <tbody>{changes.map(({ field, from, to }) => <tr key={field}><th scope="row">{field}</th><td><code>{from}</code></td><td><code>{to}</code></td></tr>)}</tbody>
          </table>}
        </div> : <div className="paddlers-error">It replaces trigger <code>{proposal.replaces}</code>, which no longer exists, so approving will fail. Deny it and ask the proposer what happened.</div>)}
        <div className="paddlers-empty">
          Fires at most {('spec' in parsed ? parsed.spec.maxPerHour : undefined) ?? proposal.maxPerHour} times an hour, coalescing matches within {('spec' in parsed ? parsed.spec.debounceSec : undefined) ?? proposal.debounceSec} s.
        </div>
        <label>Trigger spec (JSON)
          <textarea className="paddler-editor" value={specText} onChange={(e) => setSpecText(e.target.value)} spellCheck={false} aria-invalid={!!parseError} />
        </label>
        {parseError && <div className="paddlers-error">{parseError}</div>}
      </div>}
      {error && <div className="modal-err">{error}</div>}
      <div className="foot">
        <span>{proposal?.replaces ? 'The current trigger runs unchanged until you approve. Denying deletes the proposal.' : 'Nothing fires until you approve. Denying deletes the proposal.'}</span>
        <button type="button" className="btn-deny" disabled={!proposal || busy !== null} onClick={() => void decide(false)}>{busy === 'deny' ? 'Denying…' : 'Deny'}</button>
        <button type="button" className="btn-approve" disabled={!proposal || busy !== null || !!parseError} onClick={() => void decide(true)}>{busy === 'approve' ? 'Approving…' : 'Approve'}</button>
      </div>
    </div>
  </div>;
}
