import { useEffect, useRef, useState } from 'react';
import { useStore } from '../store';
import type { AgentCatalog, Profile, SpawnOptions } from '../wire';
import { ModelPicker, cycleSelectOnArrow } from './ModelPicker';

// The harness and settings a session launches with, shared by the spawn modal
// and a paddler's default settings.

export interface HarnessChoice {
  id: string;
  name: string;
  agent: string;
  harness?: string;
  hasAcp: boolean;
  hasTerminal: boolean;
}

const FALLBACK_HARNESSES: HarnessChoice[] = [
  { id: 'agent:claude', name: 'Claude', agent: 'claude', hasAcp: true, hasTerminal: true },
  { id: 'agent:codex', name: 'Codex', agent: 'codex', hasAcp: true, hasTerminal: true },
  { id: 'agent:omp', name: 'Oh My Pi', agent: 'omp', hasAcp: true, hasTerminal: true },
];

export function harnessChoices(catalog: AgentCatalog | null): HarnessChoice[] {
  if (!catalog) return FALLBACK_HARNESSES;
  const agentsById = new Map(catalog.agents.map((entry) => [entry.id, entry]));
  const configured = catalog.harnesses.map((harness) => {
    const definition = agentsById.get(harness.agent);
    return {
      id: `harness:${harness.id}`,
      harness: harness.id,
      name: harness.name,
      agent: harness.agent,
      hasAcp: definition?.hasAcp ?? false,
      hasTerminal: definition?.hasTerminal ?? false,
    };
  });
  return [...configured, ...catalog.agents.map((entry) => ({ ...entry, id: `agent:${entry.id}`, agent: entry.id, harness: undefined }))];
}

// The harness entry a profile launches under: its harness id, else its agent.
export function harnessForProfile(harnesses: HarnessChoice[], p: { agent: string; harness?: string }): HarnessChoice | undefined {
  return (p.harness ? harnesses.find((h) => h.harness === p.harness) : undefined)
    ?? harnesses.find((h) => !h.harness && h.agent === p.agent)
    ?? harnesses.find((h) => h.agent === p.agent);
}

// A profile by id or (case-insensitive) name, as paddler.md refers to one.
export function findProfile(profiles: Profile[], ref: string | undefined): Profile | undefined {
  if (!ref) return undefined;
  return profiles.find((p) => p.id === ref) ?? profiles.find((p) => p.name.toLowerCase() === ref.toLowerCase());
}

export interface HarnessDefaults {
  model: string;
  effort: string;
  permission: string;
}

export const EMPTY_HARNESS_DEFAULTS: HarnessDefaults = { model: '', effort: '', permission: '' };

// Drops the settings a harness does not offer; the options only prune, the
// profile (or user) stays the source of truth.
export function offeredSettings(options: SpawnOptions, settings: HarnessDefaults): HarnessDefaults {
  const offers = (category: string, value: string) => options.configOptions
    .find((o) => o.category === category && o.type === 'select')?.options?.some((o) => o.value === value);
  return {
    model: settings.model && offers('model', settings.model) ? settings.model : '',
    effort: settings.effort && offers('thought_level', settings.effort) ? settings.effort : '',
    permission: settings.permission && options.modes?.availableModes.some((m) => m.id === settings.permission) ? settings.permission : '',
  };
}

interface OptionsState {
  options: SpawnOptions | null;
  busy: boolean;
  error: string;
}

const NO_OPTIONS: OptionsState = { options: null, busy: false, error: '' };

// Asks a host what a harness offers in a directory; null asks nothing.
export function useSpawnOptions(
  target: { agent: string; harness?: string; cwd: string; hostId: string } | null,
  onLoaded: (options: SpawnOptions) => void,
): OptionsState {
  const getSpawnOptions = useStore((s) => s.getSpawnOptions);
  const [state, setState] = useState(NO_OPTIONS);
  const loaded = useRef(onLoaded);
  loaded.current = onLoaded;
  const { agent, harness, cwd, hostId } = target ?? {};
  useEffect(() => {
    if (!agent || !cwd) {
      setState(NO_OPTIONS);
      return;
    }
    let cancelled = false;
    setState({ options: null, busy: true, error: '' });
    getSpawnOptions(agent, cwd, harness, hostId).then((options) => {
      if (cancelled) return;
      setState({ options, busy: false, error: '' });
      loaded.current(options);
    }).catch((error: Error) => {
      if (!cancelled) setState({ options: null, busy: false, error: error.message });
    });
    return () => { cancelled = true; };
  }, [agent, harness, cwd, hostId, getSpawnOptions]);
  return state;
}

export function HarnessSettingsFields({ value, onChange, state: { options, busy, error }, harnessName }: {
  value: HarnessDefaults;
  onChange: (change: Partial<HarnessDefaults>) => void;
  state: OptionsState;
  harnessName: string;
}) {
  const disabled = busy || !options;
  const choices = (category: string) => options?.configOptions.find((o) => o.category === category)?.options ?? [];
  const setEffort = (effort: string) => onChange({ effort });
  return <>
    <label>Model<ModelPicker value={value.model} options={choices('model')} onChange={(model) => onChange({ model })} disabled={disabled} defaultLabel="Agent default" /></label>
    <label>Effort<select value={value.effort} onChange={(e) => setEffort(e.target.value)} onKeyDown={(e) => cycleSelectOnArrow(e, setEffort)} disabled={disabled}>
      <option value="">Agent default</option>
      {choices('thought_level').map((o) => <option key={o.value} value={o.value}>{o.name}</option>)}
    </select></label>
    <label>Permissions<select value={value.permission} onChange={(e) => onChange({ permission: e.target.value })} disabled={disabled}>
      <option value="">Agent default</option>
      {options?.modes?.availableModes.map((o) => <option key={o.id} value={o.id}>{o.name}</option>)}
    </select></label>
    {(busy || error) && <div style={{ gridColumn: '1 / -1' }} className={error ? 'modal-err' : 'sub'}>{error || `Querying ${harnessName} ACP options…`}</div>}
  </>;
}
