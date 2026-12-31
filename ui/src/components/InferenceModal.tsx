import { useEffect, useMemo, useState } from 'react';
import { readableHosts } from '../messaging';
import { absoluteTime, relativeFromNow } from '../orchestration';
import { hostLabel } from '../paddlers';
import { LOCAL_HOST_ID, useStore } from '../store';
import type { InferenceFeature, InferenceModel, InferenceProvider, InferenceSetting, InferenceSettings } from '../wire';
import { InferenceUsage } from './InferenceUsage';

const STATE: Record<InferenceFeature['state'], { label: string; chip: string }> = {
  on: { label: 'on', chip: 'done' },
  off: { label: 'off', chip: 'pending' },
  unconfigured: { label: 'not configured', chip: 'pending' },
  error: { label: 'error', chip: 'error' },
};

function sourceText({ name, source }: InferenceSetting): string {
  switch (source?.kind) {
    case 'env': return `environment: ${source.name}`;
    // A setting left out of config.yml can take its value from another one.
    case 'config': return source.name && source.name !== name ? `config.yml, from ${source.name}` : 'config.yml';
    case 'default': return 'default';
    default: return '';
  }
}

function providerText({ kind, name }: InferenceProvider): string {
  if (kind === 'builtin') return name === 'cpu' ? 'Built in, on the CPU' : `Built in, on ${name}`;
  return kind === 'host' ? `${name} (shared by that host)` : name;
}

function Feature({ feature }: { feature: InferenceFeature }) {
  const state = STATE[feature.state] ?? { label: feature.state, chip: 'pending' };
  const routes = feature.routes ?? [];
  const lastAt = feature.last ? new Date(feature.last.at).toISOString() : undefined;
  return <section className="inference-card" aria-label={feature.name}>
    <div className="inference-title"><strong>{feature.name}</strong><span className={`chip ${state.chip}`}>{state.label}</span></div>
    {feature.detail && <p className={feature.state === 'error' ? 'inference-detail error' : 'inference-detail'}>{feature.detail}</p>}
    {(feature.settings ?? []).length > 0 && <dl className="inference-settings">
      {(feature.settings ?? []).map((setting) => <div key={setting.name ?? setting.label}>
        <dt>{setting.label}{setting.name && <code>{setting.name}</code>}</dt>
        <dd>{setting.value ? <span>{setting.value}</span> : <span className="inference-unset">not set</span>}<small>{sourceText(setting)}</small></dd>
      </div>)}
    </dl>}
    {routes.map((route) => <div className="inference-route" key={`${route.kind} ${route.model}`}>
      <div className="inference-label">{routes.length > 1 ? `Tried in order for ${route.model}` : 'Tried in order'}</div>
      {(route.providers ?? []).length === 0
        ? <p className="inference-detail error">No reachable host serves {route.model || 'this model'}.</p>
        : <ol>{(route.providers ?? []).map((provider, i) => <li key={i}>
          {providerText(provider)} <code>{provider.model}</code>{provider.down && <span className="inference-down"> skipped for now after a failure</span>}
        </li>)}</ol>}
    </div>)}
    {feature.state === 'on' && <p className="inference-last">{feature.last
      ? <>Last answered by <strong>{feature.last.provider}</strong> with <code>{feature.last.model}</code>, <span title={absoluteTime(lastAt)}>{relativeFromNow(lastAt)}</span></>
      : 'No answer since Tandem started on this host.'}</p>}
  </section>;
}

function Models({ models }: { models: InferenceModel[] }) {
  return <section className="inference-card" aria-label="Configured models">
    <div className="inference-title"><strong>Models this host can share</strong></div>
    {models.length === 0 && <p className="inference-detail">None. Add them under <code>settings.inference</code>.</p>}
    {models.map((model) => <dl className="inference-settings" key={model.name}>
      <div><dt>{model.model}<code>{model.name}</code></dt><dd><span>{model.endpoint}</span><small>{model.kind}</small></dd></div>
      {model.endpointModel && <div><dt>Name at the endpoint</dt><dd><span>{model.endpointModel}</span></dd></div>}
      <div><dt>API key</dt><dd>{model.apiKeySet ? <span>set</span> : <span className="inference-unset">not set</span>}</dd></div>
      {model.billing && <div><dt>Billing</dt><dd><span>{model.billing}</span></dd></div>}
      {(model.headers ?? []).length > 0 && <div><dt>Headers sent</dt><dd><span>{model.headers?.join(', ')}</span></dd></div>}
      <div><dt>Shared with</dt><dd>{(model.shareWith ?? []).length > 0 ? <span>{model.shareWith?.join(', ')}</span> : <span className="inference-unset">not shared</span>}</dd></div>
    </dl>)}
  </section>;
}

export function InferenceModal() {
  const hosts = useStore((s) => s.hosts);
  const fetchSettings = useStore((s) => s.fetchInferenceSettings);
  const setModal = useStore((s) => s.setModal);
  const [tab, setTab] = useState<'settings' | 'usage'>('settings');
  const [hostId, setHostId] = useState(LOCAL_HOST_ID);
  const [request, setRequest] = useState(0);
  const [settings, setSettings] = useState<InferenceSettings | null>(null);
  const [error, setError] = useState('');
  const [loading, setLoading] = useState(true);

  const choices = useMemo(() => {
    const rows = readableHosts(hosts).map((host) => ({ id: host.local ? LOCAL_HOST_ID : host.id, label: hostLabel(hosts, host.id) }));
    if (!rows.some((row) => row.id === hostId)) rows.push({ id: hostId, label: hostLabel(hosts, hostId) });
    return rows;
  }, [hosts, hostId]);

  useEffect(() => {
    if (tab !== 'settings') return;
    let active = true;
    setLoading(true);
    setError('');
    fetchSettings(hostId)
      .then((next) => { if (active) setSettings(next); })
      .catch((reason: unknown) => { if (active) setError(reason instanceof Error ? reason.message : String(reason)); })
      .finally(() => { if (active) setLoading(false); });
    return () => { active = false; };
  }, [fetchSettings, hostId, request, tab]);

  const chooseHost = (id: string) => {
    setSettings(null);
    setHostId(id);
  };

  return <div className="modal-scrim" onMouseDown={(e) => { if (e.target === e.currentTarget) setModal('none'); }}>
    <div className="modal inference-modal" role="dialog" aria-modal="true" aria-labelledby="inference-title" onKeyDown={(e) => { if (e.key === 'Escape') setModal('none'); }}>
      <div className="fleet-header">
        <div><div className="primary" id="inference-title">Inference</div><div className="sub">{tab === 'settings'
          ? `Which model each feature uses on ${hostLabel(hosts, hostId)}, and where each setting comes from`
          : 'Model calls and costs by serving host'}</div></div>
        <button type="button" className="fleet-close" onClick={() => setModal('none')} aria-label="Close inference" autoFocus>×</button>
      </div>
      <div className="paddler-tabs" role="tablist" aria-label="Inference">
        {(['settings', 'usage'] as const).map((item) => <button key={item} id={`inference-${item}-tab`} type="button" role="tab"
          aria-selected={tab === item} aria-controls={`inference-${item}-panel`}
          className={tab === item ? 'sel' : undefined} onClick={() => setTab(item)}>
          {item === 'settings' ? 'Settings' : 'Usage'}
        </button>)}
      </div>
      {tab === 'settings' && <div role="tabpanel" id="inference-settings-panel" aria-labelledby="inference-settings-tab">
        {choices.length > 1 && <label className="orch-host">Host
          <select value={hostId} onChange={(e) => chooseHost(e.target.value)}>
            {choices.map((choice) => <option key={choice.id} value={choice.id}>{choice.label}{choice.id === LOCAL_HOST_ID ? ' (local)' : ''}</option>)}
          </select>
        </label>}
        {error && <div className="modal-err" role="alert">Could not read the settings: {error}{hostId !== LOCAL_HOST_ID && '. That host may be offline or run an older Tandem.'}</div>}
        <div className="inference-body" aria-busy={loading}>
          {settings && <>
            {(settings.features ?? []).map((feature) => <Feature key={feature.id} feature={feature} />)}
            <Models models={settings.models ?? []} />
          </>}
          {!settings && loading && <div className="host-metrics-empty">Reading settings and asking other hosts what they share…</div>}
        </div>
        <div className="foot host-metrics-foot">
          <span>Read-only. Change these in config.yml or the environment on that host, then restart Tandem.</span>
          <button type="button" disabled={loading} onClick={() => setRequest((n) => n + 1)}>{loading ? 'Loading…' : 'Refresh'}</button>
        </div>
      </div>}
      {tab === 'usage' && <div role="tabpanel" id="inference-usage-panel" aria-labelledby="inference-usage-tab">
        <InferenceUsage hostId={hostId} hosts={hosts} />
      </div>}
    </div>
  </div>;
}
