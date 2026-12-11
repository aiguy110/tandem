import { useEffect, useRef, useState } from 'react';
import { isLocalHost, useStore } from '../store';
import type { PaddlerCommit } from '../wire';

// The home dir's git log, newest first. Revert restores the files to their
// state before a commit, as a new commit.
export function PaddlerHistoryModal() {
  const target = useStore((s) => s.paddlerTarget);
  const paddler = useStore((s) => (target?.slug ? s.paddlersByHost[target.hostId]?.paddlers.find((entry) => entry.slug === target.slug) : undefined));
  const setModal = useStore((s) => s.setModal);
  const getHistory = useStore((s) => s.getPaddlerHistory);
  const revert = useStore((s) => s.revertPaddler);
  const [commits, setCommits] = useState<PaddlerCommit[] | null>(null);
  const [confirm, setConfirm] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const generation = useRef(0);
  const slug = target?.slug;
  const remote = target && !isLocalHost(target.hostId) ? target.hostId : undefined;

  const load = async () => {
    if (!slug) return;
    const gen = ++generation.current;
    try {
      const next = await getHistory(slug, remote);
      if (gen === generation.current) setCommits(next);
    } catch (err) {
      if (gen === generation.current) setError(err instanceof Error ? err.message : String(err));
    }
  };
  useEffect(() => { void load(); }, [slug, remote]);
  useEffect(() => () => { generation.current++; }, []);

  if (!slug) return null;
  const runRevert = async (sha: string) => {
    setBusy(true);
    setError('');
    try {
      const result = await revert(slug, sha, remote);
      if (result.error) { setError(result.error); return; }
      setConfirm(null);
      await load();
    } finally {
      setBusy(false);
    }
  };

  return <div className="modal-scrim" onMouseDown={(e) => e.target === e.currentTarget && setModal('none')}>
    <div className="modal adapter-modal paddler-modal" role="dialog" aria-modal="true" aria-labelledby="paddler-history-title" onKeyDown={(e) => {
      if (e.key !== 'Escape') return;
      if (confirm) { e.stopPropagation(); setConfirm(null); } else setModal('none');
    }}>
      <div className="automation-header">
        <div><div className="primary" id="paddler-history-title">{paddler?.name ?? slug}: history</div><div className="sub">Commits touching {paddler?.home ?? 'the home directory'}, newest first.</div></div>
        <button type="button" className="automation-close" onClick={() => setModal('none')} aria-label="Close paddler history" autoFocus>×</button>
      </div>
      <div className="rows adapter-rows">
        {commits === null && !error && <div className="empty">Loading history…</div>}
        {commits?.length === 0 && <div className="empty">No commits yet.</div>}
        {commits?.map((commit) => <div className="adapter-row paddler-commit" key={commit.sha}>
          <div className="adapter-main">
            <div className="adapter-heading"><code>{commit.sha.slice(0, 8)}</code> <span className="paddler-commit-subject">{commit.subject}</span></div>
            <div className="adapter-installed">{new Date(commit.at).toLocaleString()}</div>
            {confirm === commit.sha && <div className="paddler-confirm" role="alertdialog" aria-label={`Revert ${commit.sha.slice(0, 8)}`}>
              <p>Restore the paddler's files to their state before this commit? This creates a new commit.</p>
              <div className="paddler-confirm-acts">
                <button type="button" className="btn" disabled={busy} onClick={() => setConfirm(null)}>Cancel</button>
                <button type="button" className="btn danger" disabled={busy} onClick={() => void runRevert(commit.sha)}>{busy ? 'Reverting…' : 'Revert'}</button>
              </div>
            </div>}
          </div>
          <div className="adapter-controls">
            <button type="button" disabled={busy || confirm === commit.sha} onClick={() => { setError(''); setConfirm(commit.sha); }}>Revert</button>
          </div>
        </div>)}
      </div>
      {error && <div className="modal-err">{error}</div>}
    </div>
  </div>;
}
