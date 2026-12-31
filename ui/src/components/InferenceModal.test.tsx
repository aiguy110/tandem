import { cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { useStore } from '../store';
import type { FederationHost, InferenceSettings } from '../wire';
import { InferenceModal } from './InferenceModal';

const original = useStore.getState();
afterEach(() => {
  cleanup();
  useStore.setState({ hosts: original.hosts, fetchInferenceSettings: original.fetchInferenceSettings });
});

const page = (value: string): InferenceSettings => ({
  features: [{
    id: 'turnTriage', name: 'Turn triage', state: 'on',
    settings: [
      { name: 'settings.turnTriage.model', label: 'Model', value, source: { kind: 'config', name: 'settings.turnTriage.model' } },
      { name: 'settings.turnTriage.apiKey', label: 'API key', value: 'set', source: { kind: 'config', name: 'settings.languageModel.apiKey' } },
      { name: 'settings.turnTriage.endpoint', label: 'Endpoint', value: '', source: { kind: 'unset' } },
    ],
    routes: [{ kind: 'decision', model: value, providers: [
      { kind: 'endpoint', name: 'http://gpu:8080', model: value, down: true },
      { kind: 'host', name: 'Laptop', hostId: 'laptop', model: value },
    ] }],
    last: { provider: 'laptop/openrouter', model: 'judge-large', at: Date.now() },
  }],
  models: [{ name: 'settings.inference.decisions[0]', kind: 'decision', model: value, endpoint: 'http://gpu:8080', apiKeySet: true, headers: ['Prefer'], shareWith: [] }],
});

it('shows values, their sources, the fallback order and the last answer', async () => {
  useStore.setState({ hosts: [], fetchInferenceSettings: async () => page('judge') });
  render(<InferenceModal />);
  const card = within(await screen.findByRole('region', { name: 'Turn triage' }));
  expect(card.getByText('config.yml')).toBeTruthy();
  expect(card.getByText('config.yml, from settings.languageModel.apiKey')).toBeTruthy();
  expect(card.getByText('not set')).toBeTruthy();
  const order = card.getAllByRole('listitem').map((item) => item.textContent);
  expect(order[0]).toMatch(/^http:\/\/gpu:8080 .*skipped/);
  expect(order[1]).toMatch(/^Laptop/);
  expect(card.getByText('laptop/openrouter')).toBeTruthy();
  expect(card.getByText('judge-large')).toBeTruthy();
  expect(screen.getByText('not shared')).toBeTruthy();
});

it('drops a slow reply from the host shown before, and explains an older host', async () => {
  let answerLocal: (settings: InferenceSettings) => void = () => {};
  const fetchInferenceSettings = vi.fn((hostId: string) => hostId === 'local'
    ? new Promise<InferenceSettings>((resolve) => { answerLocal = resolve; })
    : Promise.reject(new Error('unknown command')));
  useStore.setState({
    hosts: [{ id: 'local', name: 'Desk', local: true, status: 'connected' }, { id: 'old', name: 'Old', status: 'connected' }] as FederationHost[],
    fetchInferenceSettings,
  });
  render(<InferenceModal />);
  fireEvent.change(screen.getByRole('combobox'), { target: { value: 'old' } });
  expect((await screen.findByRole('alert')).textContent).toMatch(/unknown command.*older Tandem/);
  answerLocal(page('local-only'));
  await Promise.resolve();
  expect(screen.queryByRole('region', { name: 'Turn triage' })).toBeNull();
  expect(fetchInferenceSettings.mock.calls.map(([id]) => id)).toEqual(['local', 'old']);
});
