import { useState } from 'react';
import { useStore } from '../store';
import { absoluteTime, editableSpec, parseTriggerSpec, triggerSummary } from '../orchestration';

// Review of an agent-proposed trigger. Nothing fires until the human approves;
// the reviewer may edit the spec first. Denying deletes the proposal.
export function TriggerProposalModal() {
  const id = useStore((s) => s.triggerProposalId);
  return id ? <TriggerProposalReview key={id} id={id} /> : null;
}

function TriggerProposalReview({ id }: { id: string }) {
  const proposal = useStore((s) => s.orchestration?.triggers.find((trigger) => trigger.id === id && trigger.status === 'proposed'));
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
      const result = await resolve(proposal.id, approve, edited);
      if (result.error) setError(result.error);
      else if (useStore.getState().triggerProposalId === id) setModal('none');
    } finally {
      setBusy(null);
    }
  };

  const proposer = proposal ? (proposal.proposerName || proposal.proposerSessionId || proposal.owner) : '';
  return <div className="modal-scrim" onMouseDown={(e) => e.target === e.currentTarget && setModal('none')}>
    <div className="modal adapter-modal identity-modal" role="dialog" aria-modal="true" aria-labelledby="trigger-proposal-title" onKeyDown={(e) => { if (e.key === 'Escape') setModal('none'); }}>
      <div className="automation-header">
        <div>
          <div className="primary" id="trigger-proposal-title">{proposal ? `Trigger proposal: ${proposal.name} from ${proposer}` : 'Trigger proposal'}</div>
          {proposal && <div className="sub">Owner <code>{proposal.owner}</code> · proposed {absoluteTime(proposal.createdAt)}</div>}
        </div>
        <button type="button" className="automation-close" onClick={() => setModal('none')} aria-label="Close trigger proposal" autoFocus>×</button>
      </div>
      {!proposal ? <div className="identity-form"><div className="identities-empty">This proposal was already resolved.</div></div> : <div className="identity-form">
        {summarySpec && <div className="trigger-summary">{triggerSummary(summarySpec, proposal.owner)}</div>}
        {proposal.reason && <div className="trigger-reason"><span>Reason</span> <q>{proposal.reason}</q></div>}
        <div className="identities-empty">
          Fires at most {('spec' in parsed ? parsed.spec.maxPerHour : undefined) ?? proposal.maxPerHour} times an hour, coalescing matches within {('spec' in parsed ? parsed.spec.debounceSec : undefined) ?? proposal.debounceSec} s.
        </div>
        <label>Trigger spec (JSON)
          <textarea className="identity-editor" value={specText} onChange={(e) => setSpecText(e.target.value)} spellCheck={false} aria-invalid={!!parseError} />
        </label>
        {parseError && <div className="identities-error">{parseError}</div>}
      </div>}
      {error && <div className="modal-err">{error}</div>}
      <div className="foot">
        <span>Nothing fires until you approve. Denying deletes the proposal.</span>
        <button type="button" className="btn-deny" disabled={!proposal || busy !== null} onClick={() => void decide(false)}>{busy === 'deny' ? 'Denying…' : 'Deny'}</button>
        <button type="button" className="btn-approve" disabled={!proposal || busy !== null || !!parseError} onClick={() => void decide(true)}>{busy === 'approve' ? 'Approving…' : 'Approve'}</button>
      </div>
    </div>
  </div>;
}
