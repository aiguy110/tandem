import { useEffect, useState } from 'react';
import { isLocalHost, useStore } from '../store';
import { DEFAULT_MEMORY_LIMIT, formatBytes } from '../identities';

type FileKind = 'identity' | 'memory';

// Raw editor for an identity's identity.md (frontmatter + charter) and
// MEMORY.md. Saving commits the changed files; sessions pick them up at their
// next start.
export function IdentityFilesModal() {
  const target = useStore((s) => s.identityTarget);
  const identity = useStore((s) => (target?.slug ? s.identitiesByHost[target.hostId]?.identities.find((entry) => entry.slug === target.slug) : undefined));
  const setModal = useStore((s) => s.setModal);
  const getFiles = useStore((s) => s.getIdentityFiles);
  const updateFiles = useStore((s) => s.updateIdentityFiles);
  const [file, setFile] = useState<FileKind>(target?.file ?? 'identity');
  const [loaded, setLoaded] = useState<{ identityMd: string; memoryMd: string } | null>(null);
  const [identityMd, setIdentityMd] = useState('');
  const [memoryMd, setMemoryMd] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const slug = target?.slug;
  const remote = target && !isLocalHost(target.hostId) ? target.hostId : undefined;

  useEffect(() => {
    if (!slug) return;
    let live = true;
    getFiles(slug, remote).then((files) => {
      if (!live) return;
      setLoaded(files);
      setIdentityMd(files.identityMd);
      setMemoryMd(files.memoryMd);
    }).catch((err) => { if (live) setError(err instanceof Error ? err.message : String(err)); });
    return () => { live = false; };
  }, [slug, remote, getFiles]);

  if (!slug) return null;
  const limit = identity?.memoryLimit || DEFAULT_MEMORY_LIMIT;
  const memoryBytes = new TextEncoder().encode(memoryMd).length;
  const identityChanged = loaded !== null && identityMd !== loaded.identityMd;
  const memoryChanged = loaded !== null && memoryMd !== loaded.memoryMd;

  const save = async () => {
    if (!identityChanged && !memoryChanged) return;
    setBusy(true);
    setError('');
    try {
      const result = await updateFiles(slug, {
        ...(identityChanged ? { identityMd } : {}),
        ...(memoryChanged ? { memoryMd } : {}),
      }, remote);
      if (result.error) setError(result.error);
      else if (useStore.getState().identityTarget === target) setModal('none');
    } finally {
      setBusy(false);
    }
  };

  return <div className="modal-scrim" onMouseDown={(e) => e.target === e.currentTarget && setModal('none')}>
    <div className="modal adapter-modal identity-modal" role="dialog" aria-modal="true" aria-labelledby="identity-files-title" onKeyDown={(e) => { if (e.key === 'Escape') setModal('none'); }}>
      <div className="automation-header">
        <div><div className="primary" id="identity-files-title">{identity?.name ?? slug}: files</div><div className="sub">{identity?.home && `${identity.home} · `}Changes take effect at the identity's next session.</div></div>
        <button type="button" className="automation-close" onClick={() => setModal('none')} aria-label="Close identity files" autoFocus>×</button>
      </div>
      <div className="identity-tabs" role="group" aria-label="Identity files">
        <button type="button" aria-pressed={file === 'identity'} className={file === 'identity' ? 'sel' : undefined} onClick={() => setFile('identity')}>identity.md</button>
        <button type="button" aria-pressed={file === 'memory'} className={file === 'memory' ? 'sel' : undefined} onClick={() => setFile('memory')}>MEMORY.md</button>
      </div>
      <div className="identity-form">
        {loaded === null && !error && <div className="identities-empty">Loading…</div>}
        {loaded !== null && file === 'identity' && <textarea aria-label="identity.md" className="identity-editor" value={identityMd} onChange={(e) => setIdentityMd(e.target.value)} spellCheck={false} />}
        {loaded !== null && file === 'memory' && <>
          <textarea aria-label="MEMORY.md" className="identity-editor" value={memoryMd} onChange={(e) => setMemoryMd(e.target.value)} spellCheck={false} />
          <div className={`identity-limit${memoryBytes > limit ? ' identity-over' : ''}`} title={`${memoryBytes} of ${limit} bytes`}>{formatBytes(memoryBytes)} of {formatBytes(limit)} limit</div>
        </>}
      </div>
      {error && <div className="modal-err">{error}</div>}
      <div className="foot">
        <span>Saved as a commit in the home repo.</span>
        <button type="button" className="btn" onClick={() => setModal('none')}>Cancel</button>
        <button type="button" className="btn primary" disabled={(!identityChanged && !memoryChanged) || busy || (memoryChanged && memoryBytes > limit)} onClick={() => void save()}>{busy ? 'Saving…' : 'Save'}</button>
      </div>
    </div>
  </div>;
}
