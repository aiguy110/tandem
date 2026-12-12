import { useEffect, useRef, useState } from 'react';
import { useStore } from '../store';
import type { CollectionDoc, CollectionSummary } from '../wire';

// Read-only view of a paddler's collections: pick a collection, then page
// through its documents, most recently updated first.
export function PaddlerCollectionsModal() {
  const target = useStore((s) => s.paddlerTarget);
  const paddler = useStore((s) => (target?.slug ? s.paddlersByHost[target.hostId]?.paddlers.find((entry) => entry.slug === target.slug) : undefined));
  const setModal = useStore((s) => s.setModal);
  const getCollections = useStore((s) => s.getPaddlerCollections);
  const [collections, setCollections] = useState<CollectionSummary[] | null>(null);
  const [selected, setSelected] = useState<string | null>(null);
  const [docs, setDocs] = useState<CollectionDoc[] | null>(null);
  const [cursor, setCursor] = useState<string | undefined>();
  const [open, setOpen] = useState<string | null>(null);
  const [error, setError] = useState('');
  const generation = useRef(0);
  const slug = target?.slug;

  const load = async (collection: string | null, after?: string) => {
    if (!slug) return;
    const gen = ++generation.current;
    setError('');
    try {
      const page = await getCollections(slug, collection ?? undefined, after);
      if (gen !== generation.current) return;
      setCollections(page.collections);
      if (collection) {
        setDocs((prev) => (after && prev ? [...prev, ...(page.docs ?? [])] : page.docs ?? []));
        setCursor(page.nextCursor);
      }
    } catch (err) {
      if (gen === generation.current) setError(err instanceof Error ? err.message : String(err));
    }
  };
  useEffect(() => { void load(null); }, [slug]);
  useEffect(() => () => { generation.current++; }, []);

  if (!slug) return null;
  const choose = (name: string) => {
    setSelected(name);
    setDocs(null);
    setCursor(undefined);
    setOpen(null);
    void load(name);
  };

  return <div className="modal-scrim" onMouseDown={(e) => e.target === e.currentTarget && setModal('none')}>
    <div className="modal adapter-modal paddler-modal" role="dialog" aria-modal="true" aria-labelledby="paddler-collections-title" onKeyDown={(e) => {
      if (e.key !== 'Escape') return;
      if (selected) { e.stopPropagation(); setSelected(null); setDocs(null); } else setModal('none');
    }}>
      <div className="automation-header">
        <div>
          <div className="primary" id="paddler-collections-title">{paddler?.name ?? slug}: {selected ? <>collection <code>{selected}</code></> : 'collections'}</div>
          <div className="sub">{selected ? 'Documents, most recently updated first. Read-only.' : 'Durable JSON documents this paddler keeps with its collection tools.'}</div>
        </div>
        <button type="button" className="automation-close" onClick={() => setModal('none')} aria-label="Close collections" autoFocus>×</button>
      </div>
      {selected && <div className="paddler-confirm-acts"><button type="button" className="btn" onClick={() => { setSelected(null); setDocs(null); void load(null); }}>← All collections</button></div>}
      <div className="rows adapter-rows">
        {!selected && collections === null && !error && <div className="empty">Loading collections…</div>}
        {!selected && collections?.length === 0 && <div className="empty">No collections yet.</div>}
        {!selected && collections?.map((c) => <div className="adapter-row" key={c.name}>
          <div className="adapter-main">
            <div className="adapter-heading"><code>{c.name}</code>{c.private && <span className="paddler-status"> private</span>}</div>
            <div className="adapter-installed">{c.count} document{c.count === 1 ? '' : 's'} · updated {new Date(c.updatedAt).toLocaleString()}</div>
          </div>
          <div className="adapter-controls"><button type="button" onClick={() => choose(c.name)}>Open</button></div>
        </div>)}
        {selected && docs === null && !error && <div className="empty">Loading documents…</div>}
        {selected && docs?.length === 0 && <div className="empty">This collection is empty.</div>}
        {selected && docs?.map((doc) => <div className="adapter-row" key={doc.id}>
          <div className="adapter-main">
            <div className="adapter-heading"><code>{doc.id}</code></div>
            <div className="adapter-installed">revision {doc.revision} · updated {new Date(doc.updatedAt).toLocaleString()}</div>
            {open === doc.id && <pre className="collection-doc-json">{JSON.stringify(doc.data, null, 2)}</pre>}
          </div>
          <div className="adapter-controls"><button type="button" onClick={() => setOpen(open === doc.id ? null : doc.id)}>{open === doc.id ? 'Hide' : 'Show'}</button></div>
        </div>)}
        {selected && cursor && <div className="paddler-confirm-acts"><button type="button" className="btn" onClick={() => void load(selected, cursor)}>Load more</button></div>}
      </div>
      {error && <div className="modal-err">{error}</div>}
    </div>
  </div>;
}
