import { useEffect, useState } from 'react';
import { isLocalHost, useStore } from '../store';
import { DEFAULT_MEMORY_LIMIT, formatBytes } from '../paddlers';

type FileKind = 'paddler' | 'memory';

// Raw editor for a paddler's paddler.md (frontmatter + charter) and
// MEMORY.md. Saving commits the changed files; sessions pick them up at their
// next start.
export function PaddlerFilesModal() {
  const target = useStore((s) => s.paddlerTarget);
  const paddler = useStore((s) => (target?.slug ? s.paddlersByHost[target.hostId]?.paddlers.find((entry) => entry.slug === target.slug) : undefined));
  const setModal = useStore((s) => s.setModal);
  const getFiles = useStore((s) => s.getPaddlerFiles);
  const updateFiles = useStore((s) => s.updatePaddlerFiles);
  const [file, setFile] = useState<FileKind>(target?.file ?? 'paddler');
  const [loaded, setLoaded] = useState<{ paddlerMd: string; memoryMd: string } | null>(null);
  const [paddlerMd, setPaddlerMd] = useState('');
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
      setPaddlerMd(files.paddlerMd);
      setMemoryMd(files.memoryMd);
    }).catch((err) => { if (live) setError(err instanceof Error ? err.message : String(err)); });
    return () => { live = false; };
  }, [slug, remote, getFiles]);

  if (!slug) return null;
  const limit = paddler?.memoryLimit || DEFAULT_MEMORY_LIMIT;
  const memoryBytes = new TextEncoder().encode(memoryMd).length;
  const paddlerChanged = loaded !== null && paddlerMd !== loaded.paddlerMd;
  const memoryChanged = loaded !== null && memoryMd !== loaded.memoryMd;

  const save = async () => {
    if (!paddlerChanged && !memoryChanged) return;
    setBusy(true);
    setError('');
    try {
      const result = await updateFiles(slug, {
        ...(paddlerChanged ? { paddlerMd } : {}),
        ...(memoryChanged ? { memoryMd } : {}),
      }, remote);
      if (result.error) setError(result.error);
      else if (useStore.getState().paddlerTarget === target) setModal('none');
    } finally {
      setBusy(false);
    }
  };

  return <div className="modal-scrim" onMouseDown={(e) => e.target === e.currentTarget && setModal('none')}>
    <div className="modal adapter-modal paddler-modal" role="dialog" aria-modal="true" aria-labelledby="paddler-files-title" onKeyDown={(e) => { if (e.key === 'Escape') setModal('none'); }}>
      <div className="automation-header">
        <div><div className="primary" id="paddler-files-title">{paddler?.name ?? slug}: files</div><div className="sub">{paddler?.home && `${paddler.home} · `}Changes take effect at the paddler's next session.</div></div>
        <button type="button" className="automation-close" onClick={() => setModal('none')} aria-label="Close paddler files" autoFocus>×</button>
      </div>
      <div className="paddler-tabs" role="group" aria-label="Paddler files">
        <button type="button" aria-pressed={file === 'paddler'} className={file === 'paddler' ? 'sel' : undefined} onClick={() => setFile('paddler')}>paddler.md</button>
        <button type="button" aria-pressed={file === 'memory'} className={file === 'memory' ? 'sel' : undefined} onClick={() => setFile('memory')}>MEMORY.md</button>
      </div>
      <div className="paddler-form">
        {loaded === null && !error && <div className="paddlers-empty">Loading…</div>}
        {loaded !== null && file === 'paddler' && <textarea aria-label="paddler.md" className="paddler-editor" value={paddlerMd} onChange={(e) => setPaddlerMd(e.target.value)} spellCheck={false} />}
        {loaded !== null && file === 'memory' && <>
          <textarea aria-label="MEMORY.md" className="paddler-editor" value={memoryMd} onChange={(e) => setMemoryMd(e.target.value)} spellCheck={false} />
          <div className={`paddler-limit${memoryBytes > limit ? ' paddler-over' : ''}`} title={`${memoryBytes} of ${limit} bytes`}>{formatBytes(memoryBytes)} of {formatBytes(limit)} limit</div>
        </>}
      </div>
      {error && <div className="modal-err">{error}</div>}
      <div className="foot">
        <span>Saved as a commit in the home repo.</span>
        <button type="button" className="btn" onClick={() => setModal('none')}>Cancel</button>
        <button type="button" className="btn primary" disabled={(!paddlerChanged && !memoryChanged) || busy || (memoryChanged && memoryBytes > limit)} onClick={() => void save()}>{busy ? 'Saving…' : 'Save'}</button>
      </div>
    </div>
  </div>;
}
