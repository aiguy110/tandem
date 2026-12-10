import { useEffect, useRef, useState } from 'react';
import { LOCAL_HOST_ID, isLocalHost, useStore } from '../store';
import type { IdentityCreateInput, IdentitySessionPolicy } from '../wire';
import { controllableHosts } from '../messaging';
import { IDENTITY_SLUG } from '../identities';

const POLICIES: { value: IdentitySessionPolicy; label: string }[] = [
  { value: 'persistent', label: 'Persistent (one long-lived session)' },
  { value: 'daily', label: 'Daily (rotate on the first wake each day)' },
  { value: 'per-wake', label: 'Per wake (a fresh session each wake)' },
];

// Creates a standing identity: writes its identity.md (+ empty MEMORY.md) in a
// home dir under home-base or a repo, commits it, and registers it.
export function NewIdentityModal() {
  const setModal = useStore((s) => s.setModal);
  const hosts = useStore((s) => s.hosts);
  const dirs = useStore((s) => s.dirs);
  const dirsStatusByHost = useStore((s) => s.dirsStatusByHost);
  const dirsErrorByHost = useStore((s) => s.dirsErrorByHost);
  const dirsByHost = useStore((s) => s.dirsByHost);
  const profilesByHost = useStore((s) => s.profilesByHost);
  const refreshHostDirs = useStore((s) => s.refreshHostDirs);
  const refreshProfiles = useStore((s) => s.refreshProfiles);
  const createIdentity = useStore((s) => s.createIdentity);
  const [hostId, setHostId] = useState(LOCAL_HOST_ID);
  const [slug, setSlug] = useState('');
  const [name, setName] = useState('');
  const [card, setCard] = useState('');
  const [charter, setCharter] = useState('');
  const [home, setHome] = useState('');
  const [workspaces, setWorkspaces] = useState<string[]>([]);
  const [defaultRepo, setDefaultRepo] = useState('');
  const [profile, setProfile] = useState('');
  const [permissionMode, setPermissionMode] = useState('');
  const [sessionPolicy, setSessionPolicy] = useState<IdentitySessionPolicy>('persistent');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const formRef = useRef<HTMLFormElement>(null);
  const targets = controllableHosts(hosts);
  const repos = dirsByHost[hostId] ?? (isLocalHost(hostId) ? dirs : []);
  const profiles = profilesByHost[hostId]?.profiles ?? [];

  useEffect(() => {
    refreshHostDirs(hostId);
    refreshProfiles(hostId);
  }, [hostId, refreshHostDirs, refreshProfiles]);

  const slugValid = IDENTITY_SLUG.test(slug);
  const submit = async () => {
    if (!slugValid) { setError('Slug must be lowercase letters, digits and dashes (up to 48), starting with a letter or digit.'); return; }
    if (!charter.trim()) { setError('Write a charter: what this identity is for and how it works.'); return; }
    const input: IdentityCreateInput = {
      slug,
      name: name.trim() || slug,
      charter,
      ...(card.trim() ? { card: card.trim() } : {}),
      ...(home ? { home } : {}),
      ...(workspaces.length ? { workspaces } : {}),
      ...(defaultRepo ? { defaultRepo } : {}),
      ...(profile ? { profile } : {}),
      ...(permissionMode.trim() ? { permissionMode: permissionMode.trim() } : {}),
      sessionPolicy,
    };
    setBusy(true);
    setError('');
    try {
      const result = await createIdentity(input, isLocalHost(hostId) ? undefined : hostId);
      if (result.error) setError(result.error);
      else if (formRef.current && useStore.getState().modal === 'identity-new') setModal('none');
    } finally {
      setBusy(false);
    }
  };

  return <div className="modal-scrim" onMouseDown={(e) => e.target === e.currentTarget && setModal('none')}>
    <div className="modal adapter-modal identity-modal" role="dialog" aria-modal="true" aria-labelledby="identity-new-title" onKeyDown={(e) => { if (e.key === 'Escape') setModal('none'); }}>
      <div className="automation-header">
        <div><div className="primary" id="identity-new-title">New identity</div><div className="sub">A standing agent with a charter and memory that persist across its sessions. Nothing runs until it is woken or messaged.</div></div>
        <button type="button" className="automation-close" onClick={() => setModal('none')} aria-label="Close new identity">×</button>
      </div>
      <form ref={formRef} className="identity-form" onSubmit={(e) => { e.preventDefault(); if (!busy) void submit(); }}>
        {targets.length > 1 && <label>Host
          <select value={hostId} onChange={(e) => {
            setHostId(e.target.value);
            // Repo paths and profile IDs are per host.
            setHome('');
            setWorkspaces([]);
            setDefaultRepo('');
            setProfile('');
          }}>
            {targets.map((host) => <option key={host.id} value={host.id}>{host.name || host.hostname || host.id}</option>)}
          </select>
        </label>}
        <div className="identity-form-pair">
          <label>Slug
            <input value={slug} onChange={(e) => setSlug(e.target.value)} placeholder="release-captain" autoFocus spellCheck={false} aria-invalid={!!slug && !slugValid} />
          </label>
          <label>Name
            <input value={name} onChange={(e) => setName(e.target.value)} placeholder={slug || 'Release Captain'} />
          </label>
        </div>
        <label>Card
          <input value={card} onChange={(e) => setCard(e.target.value)} placeholder="One line others see in the directory" />
        </label>
        <label>Charter
          <textarea value={charter} onChange={(e) => setCharter(e.target.value)} rows={7} placeholder="What this identity is responsible for, how it works, and when it should ask a human." />
        </label>
        <label>Home
          <select value={home} onChange={(e) => setHome(e.target.value)}>
            <option value="">Home base</option>
            {repos.map((repo) => <option key={repo.path} value={repo.path}>{repo.name} — {repo.path}</option>)}
          </select>
        </label>
        <fieldset className="identity-workspaces">
          <legend>Workspaces</legend>
          {repos.length === 0 && (
            dirsStatusByHost[hostId] === 'error'
              ? <div className="identities-error">{dirsErrorByHost[hostId]}</div>
              : <div className="identities-empty">{dirsStatusByHost[hostId] === 'ready' ? 'No repositories found on this host.' : 'Loading repositories…'}</div>
          )}
          {repos.map((repo) => <label key={repo.path} className="identity-check" title={repo.path}>
            <input
              type="checkbox"
              checked={workspaces.includes(repo.path)}
              onChange={(e) => setWorkspaces((prev) => (e.target.checked ? [...prev, repo.path] : prev.filter((path) => path !== repo.path)))}
            />
            {repo.name}
          </label>)}
        </fieldset>
        <div className="identity-form-pair">
          <label>Default repo
            <select value={defaultRepo} onChange={(e) => setDefaultRepo(e.target.value)}>
              <option value="">First workspace (or home)</option>
              {repos.map((repo) => <option key={repo.path} value={repo.path}>{repo.name}</option>)}
            </select>
          </label>
          <label>Profile
            <select value={profile} onChange={(e) => setProfile(e.target.value)}>
              <option value="">Repo's most recent</option>
              {profiles.map((p) => <option key={p.id} value={p.id}>{p.name}</option>)}
            </select>
          </label>
        </div>
        <div className="identity-form-pair">
          <label>Permission mode
            <input value={permissionMode} onChange={(e) => setPermissionMode(e.target.value)} placeholder="Use the profile’s mode" spellCheck={false} />
          </label>
          <label>Session policy
            <select value={sessionPolicy} onChange={(e) => setSessionPolicy(e.target.value as IdentitySessionPolicy)}>
              {POLICIES.map((policy) => <option key={policy.value} value={policy.value}>{policy.label}</option>)}
            </select>
          </label>
        </div>
        {error && <div className="modal-err">{error}</div>}
        <div className="foot">
          <span>Created as <code>identity.md</code> in a commit.</span>
          <button type="button" className="btn" onClick={() => setModal('none')}>Cancel</button>
          <button type="submit" className="btn primary" disabled={busy}>{busy ? 'Creating…' : 'Create identity'}</button>
        </div>
      </form>
    </div>
  </div>;
}
