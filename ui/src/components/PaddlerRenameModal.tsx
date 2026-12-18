import { useState } from 'react';
import { hostLabel, PADDLER_SLUG } from '../paddlers';
import { paddlerKey, useStore } from '../store';

export function PaddlerRenameModal() {
  const target = useStore((s) => s.paddlerTarget);
  if (!target?.slug) return null;
  return <RenameForm key={paddlerKey(target.hostId, target.slug)} hostId={target.hostId} slug={target.slug} />;
}

function RenameForm({ hostId, slug }: { hostId: string; slug: string }) {
  const paddler = useStore((s) => s.paddlersByHost[hostId]?.paddlers.find((entry) => entry.slug === slug));
  const host = useStore((s) => hostLabel(s.hosts, hostId));
  const rename = useStore((s) => s.renamePaddler);
  const setModal = useStore((s) => s.setModal);
  const [newSlug, setNewSlug] = useState(slug);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const canRename = !!paddler && paddler.status !== 'archived';
  const valid = PADDLER_SLUG.test(newSlug);
  const canSubmit = canRename && valid && newSlug !== slug && !busy;
  const close = () => setModal('none');
  const submit = async () => {
    if (!canSubmit) return;
    setBusy(true);
    setError('');
    try {
      const result = await rename(slug, newSlug, hostId);
      if (result.error) setError(result.error);
    } finally {
      setBusy(false);
    }
  };

  return <div className="modal-scrim" onMouseDown={(e) => { if (e.target === e.currentTarget) close(); }}>
    <div className="modal adapter-modal paddler-modal" role="dialog" aria-modal="true" aria-labelledby="paddler-rename-title" onKeyDown={(e) => { if (e.key === 'Escape') close(); }}>
      <div className="automation-header">
        <div>
          <div className="primary" id="paddler-rename-title">Rename paddler</div>
          <div className="sub"><code>{slug}</code> · {host}</div>
        </div>
        <button type="button" className="automation-close" aria-label="Close rename paddler" onClick={close}>×</button>
      </div>
      <form className="paddler-form" onSubmit={(e) => { e.preventDefault(); void submit(); }}>
        {canRename || busy ? <>
          <label>New slug
            <input value={newSlug} onChange={(e) => { setNewSlug(e.target.value); setError(''); }} disabled={busy} autoFocus spellCheck={false} aria-invalid={!!newSlug && !valid} aria-describedby="paddler-rename-help" />
          </label>
          <div className="paddler-faint" id="paddler-rename-help">Use up to 48 lowercase letters, digits, or dashes. Start with a letter or digit.</div>
        </> : <div className="paddlers-error">{paddler ? 'Archived paddlers cannot be renamed.' : 'This paddler is no longer listed on its host.'}</div>}
        {error && <div className="paddlers-error" role="alert">{error}</div>}
        <div className="paddler-confirm-acts">
          <button type="button" className="btn" disabled={busy} onClick={close}>Cancel</button>
          <button type="submit" className="btn primary" disabled={!canSubmit}>{busy ? 'Renaming…' : 'Rename'}</button>
        </div>
      </form>
    </div>
  </div>;
}
