import { useEffect, useState } from 'react';
import type { FormEvent } from 'react';
import { isLocalHost, useStore } from '../store';
import type { AgentCatalog, BrowserSnapshot, PaddlerSettings, PaddlerView, Profile } from '../wire';
import { paddlerRepo } from '../paddlers';
import { EMPTY_HARNESS_DEFAULTS, findProfile, harnessChoices, harnessForProfile, HarnessSettingsFields, offeredSettings, useSpawnOptions } from './launchSettings';
import type { HarnessDefaults } from './launchSettings';

// Settings for one session, in place of the paddler's own.
interface OneSession {
  settings?: PaddlerSettings;
  // Called with null when nothing differs from the paddler's defaults.
  onApply: (settings: PaddlerSettings | null) => void;
}

// What new sessions of a paddler start with: repo, harness and settings, and
// browser. Stored in paddler.md, or with oneSession handed to its onApply.
export function PaddlerSettingsForm({ hostId, paddler, oneSession }: { hostId: string; paddler: PaddlerView; oneSession?: OneSession }) {
  const catalog = useStore((s) => (isLocalHost(hostId) ? s.agentCatalog : s.agentCatalogByHost[hostId] ?? null));
  const profiles = useStore((s) => s.profilesByHost[hostId]?.profiles);
  const refreshAgentCatalog = useStore((s) => s.refreshAgentCatalog);
  const refreshProfiles = useStore((s) => s.refreshProfiles);
  const refreshHostDirs = useStore((s) => s.refreshHostDirs);
  useEffect(() => {
    refreshAgentCatalog(hostId);
    refreshProfiles(hostId);
    refreshHostDirs(hostId);
  }, [hostId, refreshAgentCatalog, refreshProfiles, refreshHostDirs]);

  if (paddler.error) return <div className="paddlers-empty">Fix the charter file first; its settings can't be read.</div>;
  if (!catalog || !profiles) return <div className="paddlers-empty" role="status">Loading launch settings…</div>;
  const profile = findProfile(profiles, paddler.profile);
  // Start over from the saved values whenever they change.
  return <Form key={JSON.stringify([profile?.id, paddler.profile, paddler.permissionMode, paddler.browser, paddler.defaultRepo])}
    hostId={hostId} paddler={paddler} catalog={catalog} profiles={profiles} profile={profile} oneSession={oneSession} />;
}

function Form({ hostId, paddler, catalog, profiles, profile, oneSession }: {
  hostId: string;
  paddler: PaddlerView;
  catalog: AgentCatalog;
  profiles: Profile[];
  profile?: Profile;
  oneSession?: OneSession;
}) {
  const dirs = useStore((s) => (isLocalHost(hostId) ? s.dirs : s.dirsByHost[hostId])) ?? [];
  const listSnapshots = useStore((s) => s.listSnapshots);
  const save = useStore((s) => s.updatePaddlerSettings);
  const refreshProfiles = useStore((s) => s.refreshProfiles);
  const showToast = useStore((s) => s.showToast);
  const harnesses = harnessChoices(catalog).filter((h) => h.hasAcp);
  const savedHarness = profile && harnessForProfile(harnesses, profile);
  const savedSettings: HarnessDefaults = profile
    ? { model: profile.model, effort: profile.effort, permission: paddler.permissionMode || profile.permission }
    : EMPTY_HARNESS_DEFAULTS;
  const unusable = !!paddler.profile && !savedHarness;

  const [defaultRepo, setDefaultRepo] = useState(paddler.defaultRepo ?? '');
  // One session's settings chosen earlier, reopened.
  const chosen = oneSession?.settings;
  const chosenHarness = chosen?.launch?.agent
    ? harnessForProfile(harnesses, { agent: chosen.launch.agent, harness: chosen.launch.harness }) : undefined;
  const [harnessId, setHarnessId] = useState((chosen?.launch ? chosenHarness : savedHarness)?.id ?? '');
  const [settings, setSettings] = useState<HarnessDefaults>(chosen?.launch
    ? { model: chosen.launch.profile.model ?? '', effort: chosen.launch.profile.effort ?? '', permission: chosen.launch.profile.permission ?? '' }
    : savedSettings);
  // The profile the settings came from: kept while they still match it, and
  // the source of the browser state it carries.
  const [base, setBase] = useState(chosen?.launch ? profiles.find((p) => p.id === chosen.launch?.profile.id) : profile);
  const [browser, setBrowser] = useState(chosen?.browser ?? paddler.browser ?? '');
  const [snapshots, setSnapshots] = useState<BrowserSnapshot[]>([]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');

  useEffect(() => {
    let cancelled = false;
    listSnapshots(hostId).then((list) => { if (!cancelled) setSnapshots(list); }).catch(() => undefined);
    return () => { cancelled = true; };
  }, [hostId, listSnapshots]);

  const harness = harnesses.find((h) => h.id === harnessId);
  const optionsState = useSpawnOptions(
    harness ? { agent: harness.agent, harness: harness.harness, cwd: defaultRepo || paddlerRepo({ ...paddler, defaultRepo: undefined }), hostId } : null,
    (options) => setSettings((current) => offeredSettings(options, current)),
  );

  const pickHarness = (id: string) => {
    setHarnessId(id);
    const next = harnesses.find((h) => h.id === id);
    // Profiles are listed most recently used first.
    const latest = next && profiles.find((p) => p.agent === next.agent && (p.harness ?? '') === (next.harness ?? ''));
    setBase(latest);
    setSettings(latest ? { model: latest.model, effort: latest.effort, permission: latest.permission } : EMPTY_HARNESS_DEFAULTS);
  };
  const applyProfile = (id: string) => {
    const picked = profiles.find((p) => p.id === id);
    const entry = picked && harnessForProfile(harnesses, picked);
    if (!picked || !entry) return;
    setBase(picked);
    setHarnessId(entry.id);
    setSettings({ model: picked.model, effort: picked.effort, permission: picked.permission });
  };

  const launchChanged = unusable || harnessId !== (savedHarness?.id ?? '')
    || (!!harness && (settings.model !== savedSettings.model || settings.effort !== savedSettings.effort
      || settings.permission !== savedSettings.permission || base?.id !== profile?.id));
  const change: PaddlerSettings = {
    ...(defaultRepo !== (paddler.defaultRepo ?? '') ? { defaultRepo } : {}),
    ...(browser !== (paddler.browser ?? '') ? { browser } : {}),
    ...(launchChanged ? {
      launch: harness
        ? { agent: harness.agent, harness: harness.harness, profile: { id: base?.id, ...settings, snapshot: base?.snapshotId || undefined } }
        : { profile: {} },
    } : {}),
  };
  const dirty = Object.keys(change).length > 0;

  const submit = async (event: FormEvent) => {
    event.preventDefault();
    if (oneSession) {
      oneSession.onApply(dirty ? change : null);
      return;
    }
    if (!dirty || busy) return;
    setBusy(true);
    setError('');
    try {
      const result = await save(paddler.slug, change, isLocalHost(hostId) ? undefined : hostId);
      if (result.error) setError(result.error);
      else {
        refreshProfiles(hostId);
        showToast(`Saved. New sessions of ${paddler.name} use these settings.`);
      }
    } finally {
      setBusy(false);
    }
  };

  const fallbackRepo = paddlerRepo({ ...paddler, defaultRepo: undefined });
  const savedBrowser = snapshots.find((s) => s.id === paddler.browser || s.name.toLowerCase() === paddler.browser?.toLowerCase());
  const profileBrowser = harness && base?.snapshotId ? snapshots.find((s) => s.id === base.snapshotId)?.name ?? base.snapshotId : undefined;
  return <form className="paddler-form paddler-settings" onSubmit={(event) => void submit(event)}>
    {!oneSession && <label>Default repo
      <select value={defaultRepo} disabled={busy} onChange={(e) => setDefaultRepo(e.target.value)}>
        <option value="">{paddler.workspaces.length ? 'First workspace' : 'Home'} — {fallbackRepo}</option>
        {paddler.defaultRepo && !dirs.some((d) => d.path === paddler.defaultRepo) && <option value={paddler.defaultRepo}>{paddler.defaultRepo}</option>}
        {dirs.map((d) => <option key={d.path} value={d.path}>{d.name} — {d.path}</option>)}
      </select>
    </label>}
    {unusable && <div className="paddlers-error" role="alert">The saved launch profile “{profile?.name ?? paddler.profile}” is not available on this host, so new sessions can't start. Choose a harness and save.</div>}
    <div className="paddler-form-pair">
      <label>Harness
        <select value={harnessId} disabled={busy} onChange={(e) => pickHarness(e.target.value)}>
          <option value="">Automatic — last used in the repo</option>
          {harnesses.map((h) => <option key={h.id} value={h.id}>{h.name}</option>)}
        </select>
      </label>
      <label>Saved profile
        <select value={base && harness ? base.id : ''} disabled={busy} onChange={(e) => applyProfile(e.target.value)}>
          <option value="" disabled>Fill in from a saved profile…</option>
          {profiles.filter((p) => harnessForProfile(harnesses, p)).map((p) => <option key={p.id} value={p.id}>{p.name}</option>)}
        </select>
      </label>
      {harness && <HarnessSettingsFields value={settings} state={optionsState} harnessName={harness.name}
        onChange={(next) => setSettings((current) => ({ ...current, ...next }))} />}
      <label>Browser starts from
        <select value={savedBrowser && browser === paddler.browser ? savedBrowser.id : browser} disabled={busy} onChange={(e) => setBrowser(e.target.value === savedBrowser?.id ? paddler.browser! : e.target.value)}>
          <option value="">{profileBrowser ? `The profile's: ${profileBrowser}` : harness ? 'Fresh profile' : "The launch profile's"}</option>
          {paddler.browser && !savedBrowser && <option value={paddler.browser}>{paddler.browser}</option>}
          {snapshots.map((s) => <option key={s.id} value={s.id}>{s.name}</option>)}
        </select>
      </label>
    </div>
    {paddler.sandbox && <p className="paddler-details-card">Sessions run in sandbox <code>{paddler.sandbox}</code>, set in the charter file. They start with an empty directory, not a checkout of the default repo.</p>}
    {!harness && paddler.permissionMode && <p className="paddler-details-card">Permission mode <code>{paddler.permissionMode}</code> from the charter file applies whichever harness is used.</p>}
    {error && <div className="paddlers-error" role="alert">{error}</div>}
    <div className="paddler-details-acts">
      {oneSession ? <>
        <button type="submit" className="btn primary" disabled={launchChanged && optionsState.busy}>Use for this message</button>
        {chosen && <button type="button" className="btn ghost" onClick={() => oneSession.onApply(null)}>Paddler's defaults</button>}
        <span className="paddler-faint">The message starts a session of its own. {paddler.name}'s defaults stay as they are.</span>
      </> : <>
        <button type="submit" className="btn primary" disabled={!dirty || busy || (launchChanged && optionsState.busy)}>{busy ? 'Saving…' : 'Save'}</button>
        <span className="paddler-faint">Used by sessions started from now on. Running sessions keep theirs.</span>
      </>}
    </div>
  </form>;
}
