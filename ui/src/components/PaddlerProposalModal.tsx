import { useMemo, useState } from 'react';
import { isLocalHost, useStore } from '../store';
import { frontmatterName, hostLabel } from '../paddlers';
import { UnifiedDiff } from './diff/UnifiedDiff';
import { createUnifiedPatch } from './diff/textDiff';

// Review either new paddler files or a proposed replacement of its charter.
export function PaddlerProposalModal() {
  const target = useStore((s) => s.paddlerTarget);
  const proposal = useStore((s) => (target?.proposalId ? s.paddlersByHost[target.hostId]?.proposals.find((entry) => entry.id === target.proposalId) : undefined));
  const hosts = useStore((s) => s.hosts);
  const setModal = useStore((s) => s.setModal);
  const resolve = useStore((s) => s.resolvePaddlerProposal);
  const [paddlerMd, setPaddlerMd] = useState(proposal?.paddlerMd ?? '');
  const [memoryMd, setMemoryMd] = useState(proposal?.memoryMd ?? '');
  const [busy, setBusy] = useState<'approve' | 'deny' | null>(null);
  const [error, setError] = useState('');
  const base = proposal?.basePaddlerMd;
  const proposed = proposal?.paddlerMd;
  const selfRevision = base !== undefined;
  const patch = useMemo(() => base !== undefined && proposed !== undefined && base !== proposed
    ? createUnifiedPatch('paddler.md', base, proposed)
    : '', [base, proposed]);
  if (!target) return null;
  const remote = isLocalHost(target.hostId) ? undefined : target.hostId;

  const decide = async (approve: boolean) => {
    if (!proposal) return;
    setBusy(approve ? 'approve' : 'deny');
    setError('');
    try {
      const draft = selfRevision ? { paddlerMd: proposal.paddlerMd } : { paddlerMd, memoryMd };
      const result = await resolve(proposal.id, approve, approve ? draft : {}, remote);
      if (result.error) setError(result.error);
      else if (useStore.getState().paddlerTarget === target) setModal('none');
    } finally {
      setBusy(null);
    }
  };

  const name = proposal ? (frontmatterName(selfRevision ? proposal.paddlerMd : paddlerMd) ?? proposal.slug) : '';
  const kind = selfRevision ? 'Paddler self-revision' : 'Paddler proposal';
  return <div className="modal-scrim" onMouseDown={(e) => e.target === e.currentTarget && setModal('none')}>
    <div className="modal adapter-modal paddler-modal" role="dialog" aria-modal="true" aria-labelledby="paddler-proposal-title" onKeyDown={(e) => { if (e.key === 'Escape') setModal('none'); }}>
      <div className="automation-header">
        <div>
          <div className="primary" id="paddler-proposal-title">{proposal ? `${kind}: ${name} from ${proposal.proposerName || proposal.proposerSessionId}` : kind}</div>
          {proposal && <div className="sub">
            <code>{proposal.slug}</code> · home {proposal.home ? <code>{proposal.home}</code> : 'home base'}
            {remote && <> · {hostLabel(hosts, target.hostId)}</>}
            {proposal.promote && <> · approving also makes {proposal.proposerName || proposal.proposerSessionId} its primary session</>}
          </div>}
        </div>
        <button type="button" className="automation-close" onClick={() => setModal('none')} aria-label="Close paddler proposal" autoFocus>×</button>
      </div>
      {!proposal ? <div className="paddler-form"><div className="paddlers-empty">This proposal was already resolved.</div></div> : selfRevision ? <div className="paddler-form">
        <div>Current at proposal time → proposed <code>paddler.md</code></div>
        {patch ? <UnifiedDiff patch={patch} /> : <div className="paddlers-empty">No changes to paddler.md.</div>}
        {base?.endsWith('\n') !== proposed?.endsWith('\n') && <div>{proposed?.endsWith('\n') ? 'Adds' : 'Removes'} the final newline.</div>}
      </div> : <div className="paddler-form">
        <label>paddler.md
          <textarea className="paddler-editor" value={paddlerMd} onChange={(e) => setPaddlerMd(e.target.value)} spellCheck={false} />
        </label>
        <label>MEMORY.md
          <textarea className="paddler-editor paddler-editor-short" value={memoryMd} onChange={(e) => setMemoryMd(e.target.value)} spellCheck={false} />
        </label>
      </div>}
      {error && <div className="modal-err">{error}</div>}
      <div className="foot">
        <span>{selfRevision ? 'Approving updates only paddler.md. MEMORY.md stays unchanged.' : 'Approving writes and commits these files, then registers the paddler.'}</span>
        <button type="button" className="btn-deny" disabled={!proposal || busy !== null} onClick={() => void decide(false)}>{busy === 'deny' ? 'Denying…' : 'Deny'}</button>
        <button type="button" className="btn-approve" disabled={!proposal || busy !== null} onClick={() => void decide(true)}>{busy === 'approve' ? 'Approving…' : 'Approve'}</button>
      </div>
    </div>
  </div>;
}
