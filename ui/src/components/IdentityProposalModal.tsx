import { useState } from 'react';
import { isLocalHost, useStore } from '../store';
import { frontmatterName, hostLabel } from '../identities';

// Review of an agent-drafted identity. The human edits the draft before
// approving; approval writes the files, commits, and registers the identity
// (and, for a promotion, makes the proposing session its primary).
export function IdentityProposalModal() {
  const target = useStore((s) => s.identityTarget);
  const proposal = useStore((s) => (target?.proposalId ? s.identitiesByHost[target.hostId]?.proposals.find((entry) => entry.id === target.proposalId) : undefined));
  const hosts = useStore((s) => s.hosts);
  const setModal = useStore((s) => s.setModal);
  const resolve = useStore((s) => s.resolveIdentityProposal);
  const [identityMd, setIdentityMd] = useState(proposal?.identityMd ?? '');
  const [memoryMd, setMemoryMd] = useState(proposal?.memoryMd ?? '');
  const [busy, setBusy] = useState<'approve' | 'deny' | null>(null);
  const [error, setError] = useState('');
  if (!target) return null;
  const remote = isLocalHost(target.hostId) ? undefined : target.hostId;

  const decide = async (approve: boolean) => {
    if (!proposal) return;
    setBusy(approve ? 'approve' : 'deny');
    setError('');
    try {
      const result = await resolve(proposal.id, approve, approve ? { identityMd, memoryMd } : {}, remote);
      if (result.error) setError(result.error);
      else if (useStore.getState().identityTarget === target) setModal('none');
    } finally {
      setBusy(null);
    }
  };

  const name = proposal ? (frontmatterName(identityMd) ?? proposal.slug) : '';
  return <div className="modal-scrim" onMouseDown={(e) => e.target === e.currentTarget && setModal('none')}>
    <div className="modal adapter-modal identity-modal" role="dialog" aria-modal="true" aria-labelledby="identity-proposal-title" onKeyDown={(e) => { if (e.key === 'Escape') setModal('none'); }}>
      <div className="automation-header">
        <div>
          <div className="primary" id="identity-proposal-title">{proposal ? `Identity proposal: ${name} from ${proposal.proposerName || proposal.proposerSessionId}` : 'Identity proposal'}</div>
          {proposal && <div className="sub">
            <code>{proposal.slug}</code> · home {proposal.home ? <code>{proposal.home}</code> : 'home base'}
            {remote && <> · {hostLabel(hosts, target.hostId)}</>}
            {proposal.promote && <> · approving also makes {proposal.proposerName || proposal.proposerSessionId} its primary session</>}
          </div>}
        </div>
        <button type="button" className="automation-close" onClick={() => setModal('none')} aria-label="Close identity proposal" autoFocus>×</button>
      </div>
      {!proposal ? <div className="identity-form"><div className="identities-empty">This proposal was already resolved.</div></div> : <div className="identity-form">
        <label>identity.md
          <textarea className="identity-editor" value={identityMd} onChange={(e) => setIdentityMd(e.target.value)} spellCheck={false} />
        </label>
        <label>MEMORY.md
          <textarea className="identity-editor identity-editor-short" value={memoryMd} onChange={(e) => setMemoryMd(e.target.value)} spellCheck={false} />
        </label>
      </div>}
      {error && <div className="modal-err">{error}</div>}
      <div className="foot">
        <span>Approving writes and commits these files, then registers the identity.</span>
        <button type="button" className="btn-deny" disabled={!proposal || busy !== null} onClick={() => void decide(false)}>{busy === 'deny' ? 'Denying…' : 'Deny'}</button>
        <button type="button" className="btn-approve" disabled={!proposal || busy !== null} onClick={() => void decide(true)}>{busy === 'approve' ? 'Approving…' : 'Approve'}</button>
      </div>
    </div>
  </div>;
}
