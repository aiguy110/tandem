import { cleanup, fireEvent, render, waitFor } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { useStore, type SessionView } from '../../store';
import { BrowserPane } from './BrowserPane';

const initial = useStore.getState();
afterEach(() => {
  cleanup();
  useStore.setState(initial, true);
  vi.restoreAllMocks();
});

it('allows viewing tabs while the agent drives, but requires control to navigate', async () => {
  vi.spyOn(HTMLCanvasElement.prototype, 'getContext').mockReturnValue(null);
  const pages = {
    pages: [{ targetId: 'first', type: 'page', title: 'First', url: 'https://example.test' }, { targetId: 'second', type: 'page', title: 'Second', url: 'about:blank' }],
    selectedTargetId: 'first', canGoBack: true, canGoForward: true,
  };
  const browserPages = vi.fn(async (_sessionId: string, action?: Parameters<typeof initial.browserPages>[1]) => typeof action === 'object' && 'newPage' in action
    ? { ...pages, pages: [...pages.pages, { targetId: 'new', type: 'page', title: '', url: 'about:blank' }], selectedTargetId: 'new' }
    : { ...pages, selectedTargetId: typeof action === 'string' ? action : 'first' });
  const browserNavigate = vi.fn(async () => ({}));
  const session = { id: 'test', browserActive: true, browserOwner: 'agent', takeovers: [] } as unknown as SessionView;
  useStore.setState({ focusedId: 'test', sessions: { test: session }, browserPages, browserNavigate, setBrowserSub: vi.fn(), listSnapshots: vi.fn(async () => []) });
  const view = render(<BrowserPane />);
  const address = view.getByLabelText('Browser URL') as HTMLInputElement;
  await waitFor(() => expect(address.value).toBe('https://example.test'));
  expect(address.disabled).toBe(true);
  expect((view.getByLabelText('Back') as HTMLButtonElement).disabled).toBe(true);
  expect((view.getByRole('button', { name: 'New tab' }) as HTMLButtonElement).disabled).toBe(true);
  fireEvent.click(view.getByRole('tab', { name: 'Second' }));
  await waitFor(() => expect(address.value).toBe(''));
  expect((view.getByRole('tab', { name: 'Second' })).getAttribute('aria-selected')).toBe('true');
  expect(browserPages).toHaveBeenCalledWith('test', 'second');
  expect(browserNavigate).not.toHaveBeenCalled();

  useStore.setState({ sessions: { test: { ...session, browserOwner: 'user' } } });
  await waitFor(() => expect(address.disabled).toBe(false));
  fireEvent.focus(address);
  fireEvent.change(address, { target: { value: 'localhost:3000' } });
  fireEvent.blur(address);
  fireEvent.click(view.getByRole('button', { name: 'Go' }));
  await waitFor(() => expect(browserNavigate).toHaveBeenCalledWith('test', { kind: 'navigate', url: 'http://localhost:3000' }));

  fireEvent.click(view.getByRole('button', { name: 'New tab' }));
  await waitFor(() => expect(view.getByRole('tab', { name: 'about:blank', selected: true })).toBeTruthy());
  expect(browserPages).toHaveBeenCalledWith('test', { newPage: true });
  expect(address.value).toBe('');
  expect(document.activeElement).toBe(address);
});

it('closes the requested tab without selecting it, only when the user has control', async () => {
  vi.spyOn(HTMLCanvasElement.prototype, 'getContext').mockReturnValue(null);
  const first = { targetId: 'first', type: 'page', title: 'First', url: 'about:blank' };
  const second = { targetId: 'second', type: 'page', title: 'Second', url: 'https://example.test' };
  const pages = { pages: [first, second], selectedTargetId: first.targetId, canGoBack: false, canGoForward: false };
  const browserPages = vi.fn(async (_sessionId: string, action?: Parameters<typeof initial.browserPages>[1]) =>
    typeof action === 'object' && 'closePage' in action && action.closePage === second.targetId
    ? { ...pages, pages: [first] } : pages);
  const session = { id: 'test', browserActive: true, browserOwner: 'agent' } as unknown as SessionView;
  useStore.setState({ focusedId: 'test', sessions: { test: session }, browserPages, setBrowserSub: vi.fn(), listSnapshots: vi.fn(async () => []) });
  const view = render(<BrowserPane />);
  const close = await view.findByRole('button', { name: 'Close tab: Second' }) as HTMLButtonElement;
  expect(close.disabled).toBe(true);
  fireEvent.click(close);
  expect(view.getByRole('tab', { name: 'Second' })).toBeTruthy();

  useStore.setState({ sessions: { test: { ...session, browserOwner: 'user' } } });
  await waitFor(() => expect(close.disabled).toBe(false));
  fireEvent.click(close);
  await waitFor(() => expect(view.queryByRole('tab', { name: 'Second' })).toBeNull());
  expect(view.getByRole('tab', { name: 'First', selected: true })).toBeTruthy();
});

it('shows a pending page dialog and answers it without taking control', async () => {
  vi.spyOn(HTMLCanvasElement.prototype, 'getContext').mockReturnValue(null);
  const pages = { pages: [{ targetId: 'form', type: 'page', title: 'Application form', url: 'https://example.test/form' }], selectedTargetId: 'form', canGoBack: false, canGoForward: false };
  const answerBrowserDialog = vi.fn(async () => ({}));
  const dialog = { targetId: 'form', type: 'beforeunload', message: '', url: 'https://example.test/form', openedAt: 1 };
  const session = {
    id: 'test', browserActive: true, browserOwner: 'agent', takeovers: [], browserViewId: 'default',
    browserInstances: [{ id: 'default', name: 'Default' }],
    browserStates: { default: { active: true, owner: 'agent', takeoverHeld: false, dialogs: [dialog] } },
  } as unknown as SessionView;
  useStore.setState({ focusedId: 'test', sessions: { test: session }, browserPages: vi.fn(async () => pages), answerBrowserDialog, setBrowserSub: vi.fn(), listSnapshots: vi.fn(async () => []) });
  const view = render(<BrowserPane />);
  const banner = view.getByRole('alertdialog', { name: 'Page dialog: beforeunload' });
  expect(banner.textContent).toContain('Leave page?');
  expect(banner.textContent).toContain('discards unsaved form input');
  await waitFor(() => expect(banner.textContent).toContain('Application form'));
  fireEvent.click(view.getByRole('button', { name: 'Stay on page' }));
  await waitFor(() => expect(answerBrowserDialog).toHaveBeenCalledWith('test', 'default', 'form', false, undefined));
});

it('offers the saved profiles of the host the session runs on', async () => {
  vi.spyOn(HTMLCanvasElement.prototype, 'getContext').mockReturnValue(null);
  const listSnapshots = vi.fn(async (hostId?: string) => hostId === 'laptop'
    ? [{ id: 'snap-remote', name: 'opentabs-loaded', kind: 'profile', ref: 'r', createdAt: 1 }]
    : [{ id: 'snap-local', name: 'local-only', kind: 'profile', ref: 'r', createdAt: 1 }]);
  const session = { id: 'test', hostId: 'laptop', browserActive: false, browserOwner: 'agent', takeovers: [] } as unknown as SessionView;
  useStore.setState({
    focusedId: 'test', sessions: { test: session }, browserPages: vi.fn(async () => ({ pages: [], selectedTargetId: '', canGoBack: false, canGoForward: false })),
    setBrowserSub: vi.fn(), listSnapshots, snapshots: [{ id: 'snap-local', name: 'local-only', kind: 'profile', ref: 'r', createdAt: 1 }],
  });
  const view = render(<BrowserPane />);
  const select = view.getByLabelText('Start from') as HTMLSelectElement;
  await waitFor(() => expect([...select.options].map((o) => o.text)).toEqual(['Fresh profile', 'opentabs-loaded']));
  expect(listSnapshots).toHaveBeenCalledWith('laptop');
});
