import { act, cleanup, fireEvent, render, screen, waitFor, within, type RenderResult } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { LOCAL_HOST_ID, useStore } from '../store';
import type { SessionView } from '../store';
import { SessionsRail } from './SessionsRail';

// Tests that stub store actions must not leak them into the next test.
const realActions = { focus: useStore.getState().focus, reorderAgent: useStore.getState().reorderAgent, deleteAgentLink: useStore.getState().deleteAgentLink, subagentSendToParent: useStore.getState().subagentSendToParent, restartHarness: useStore.getState().restartHarness };

afterEach(() => {
  cleanup();
  useStore.setState({ sessions: {}, order: [], hosts: [], focusedId: null, subagentFolds: {}, ...realActions });
  localStorage.removeItem('tandem.sessionsRail.subagentFolds');
});

function session(): SessionView {
  return {
    id: 'fed~worker~agent-1',
    name: 'Remote agent',
    hostId: 'worker',
    hostName: 'Worker',
    workspace: {
      kind: 'worktree', repo: 'repo', repoPath: '/missing/repo', branch: 'agent-1', cwd: '/managed/agent-1',
    },
    status: 'idle',
    events: [],
    lastSeq: 0,
    pendingApprovals: [],
    turnNotifications: [],
    hasPty: false,
    shellExited: false,
    shellExitMessage: null,
    browserActive: false,
    browserOwner: 'agent',
    browserTakeoverHeld: false,
    takeovers: [],
    sessionConfig: null,
    controlMode: 'transcript',
    adapter: 'acp',
    canHandoff: true,
  } as unknown as SessionView;
}

function touchPointer(type: string, pointerId: number, clientX: number, clientY: number) {
  // jsdom's PointerEvent shim does not retain pointerType, whereas browsers do.
  const event = new MouseEvent(type, { bubbles: true, clientX, clientY });
  Object.defineProperties(event, {
    pointerId: { value: pointerId },
    pointerType: { value: 'touch' },
  });
  return event;
}

describe('SessionsRail close recovery', () => {
  it('clears deletion state when the same session is resumed', async () => {
    const agent = session();
    const closeAgent = vi.fn(async () => {
      useStore.setState({ sessions: {}, order: [] });
      return {};
    });
    useStore.setState({
      sessions: { [agent.id]: agent }, order: [agent.id],
      getClosePreview: vi.fn().mockResolvedValue({ kind: 'worktree' }), closeAgent,
    });
    const view = render(<SessionsRail />);
    fireEvent.click(view.container.querySelector<HTMLButtonElement>('.delete-btn')!);
    await waitFor(() => expect(closeAgent).toHaveBeenCalled());
    await waitFor(() => expect(view.container.querySelector('.session-row')).toBeNull());
    act(() => useStore.setState({ sessions: { [agent.id]: { ...agent } }, order: [agent.id] }));
    expect(view.container.querySelector('.session-row')).toBeTruthy();
    expect(view.container.querySelector('.session-row.deleting')).toBeNull();
    expect(screen.queryByText('Deleting…')).toBeNull();
  });

  it('offers a forced retry when a clean preview belongs to an orphaned worktree', async () => {
    const closeAgent = vi.fn()
      .mockResolvedValueOnce({ error: 'orphaned_worktree: repository no longer exists; close with force:true' })
      .mockResolvedValueOnce({});
    const agent = session();
    useStore.setState({
      sessions: { [agent.id]: agent },
      order: [agent.id],
      focusedId: agent.id,
      hosts: [
        { id: LOCAL_HOST_ID, name: 'This host', status: 'connected', local: true },
        { id: 'worker', name: 'Worker', status: 'connected' },
      ],
      getClosePreview: vi.fn().mockResolvedValue({ kind: 'worktree' }),
      closeAgent,
    });

    const view = render(<SessionsRail />);
    fireEvent.contextMenu(view.container.querySelector('.session-row')!);
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Delete' }));

    expect(await screen.findByText('Orphaned worktree')).toBeTruthy();
    expect(closeAgent).toHaveBeenNthCalledWith(1, agent.id, false, true);

    fireEvent.click(screen.getByRole('button', { name: 'Delete agent' }));
    await waitFor(() => expect(closeAgent).toHaveBeenNthCalledWith(2, agent.id, true, true, false));
  });
});

describe('SessionsRail touch context menu', () => {
  it('keeps cards draggable on touch-capable devices', () => {
    const originalMatchMedia = window.matchMedia;
    Object.defineProperty(window, 'matchMedia', {
      configurable: true,
      value: vi.fn().mockReturnValue({ matches: true }),
    });
    const agent = session();
    useStore.setState({ sessions: { [agent.id]: agent }, order: [agent.id] });
    const view = render(<SessionsRail />);

    expect(view.container.querySelector('.session-row')?.getAttribute('draggable')).toBe('true');
    Object.defineProperty(window, 'matchMedia', { configurable: true, value: originalMatchMedia });
  });

  it('selects an unselected row instead of firing the action under a tap', () => {
    const agent = session();
    const focus = vi.fn();
    const getClosePreview = vi.fn().mockResolvedValue({ kind: 'worktree' });
    useStore.setState({ sessions: { [agent.id]: agent }, order: [agent.id], focus, getClosePreview });
    const view = render(<SessionsRail />);
    const tap = (selector: string) => {
      const button = view.container.querySelector<HTMLButtonElement>(selector)!;
      button.dispatchEvent(touchPointer('pointerdown', 1, 0, 0));
      fireEvent.click(button);
    };

    tap('.delete-btn');
    tap('.rename-btn');
    expect(getClosePreview).not.toHaveBeenCalled();
    expect(view.container.querySelector('.session-rename-input')).toBeNull();
    expect(focus).toHaveBeenCalledTimes(2);

    act(() => useStore.setState({ focusedId: agent.id }));
    tap('.rename-btn');
    expect(view.container.querySelector('.session-rename-input')).toBeTruthy();
  });

  it('opens from a stationary touch long-press and suppresses the following row click', async () => {
    vi.useFakeTimers();
    const agent = session();
    const focus = vi.fn();
    useStore.setState({ sessions: { [agent.id]: agent }, order: [agent.id], focus });
    const view = render(<SessionsRail />);
    const row = view.container.querySelector('.session-row')!;

    fireEvent(row, touchPointer('pointerdown', 4, 20, 30));
    await act(async () => { await vi.advanceTimersByTimeAsync(550); });
    fireEvent(row, touchPointer('pointerup', 4, 20, 30));
    fireEvent.click(row);

    expect(screen.getByRole('menu', { name: 'Actions for Remote agent' })).toBeTruthy();
    expect(focus).not.toHaveBeenCalled();
    vi.useRealTimers();
  });

  it('cancels a long-press when the finger starts scrolling', async () => {
    vi.useFakeTimers();
    const agent = session();
    useStore.setState({ sessions: { [agent.id]: agent }, order: [agent.id] });
    const view = render(<SessionsRail />);
    const row = view.container.querySelector('.session-row')!;

    fireEvent(row, touchPointer('pointerdown', 5, 20, 30));
    fireEvent(row, touchPointer('pointermove', 5, 20, 43));
    await act(async () => { await vi.advanceTimersByTimeAsync(550); });

    expect(screen.queryByRole('menu', { name: 'Actions for Remote agent' })).toBeNull();
    vi.useRealTimers();
  });

  it('dismisses the menu only when a mobile drag changes the card position', () => {
    const [first, second] = ['first', 'second'].map((id) => ({
      ...session(), id, name: id, hostId: LOCAL_HOST_ID, hostName: 'This host',
    }));
    useStore.setState({
      sessions: { [first.id]: first, [second.id]: second },
      order: [first.id, second.id],
    });
    const view = render(<SessionsRail />);
    const rows = view.container.querySelectorAll('.session-row');
    const dataTransfer = { setData: vi.fn(), effectAllowed: '', dropEffect: '' };
    const dragStart = new MouseEvent('dragstart', { bubbles: true });
    Object.defineProperty(dragStart, 'dataTransfer', { value: dataTransfer });

    fireEvent.contextMenu(rows[0]!);
    fireEvent(rows[0]!, dragStart);
    fireEvent.dragEnd(rows[0]!);
    expect(screen.getByRole('menu', { name: 'Actions for first' })).toBeTruthy();

    const reorderStart = new MouseEvent('dragstart', { bubbles: true });
    Object.defineProperty(reorderStart, 'dataTransfer', { value: dataTransfer });
    fireEvent(rows[0]!, reorderStart);
    const drop = new MouseEvent('drop', { bubbles: true, clientY: 20 });
    Object.defineProperty(drop, 'dataTransfer', { value: dataTransfer });
    (rows[1] as HTMLElement).getBoundingClientRect = () => ({ top: 0, height: 20 }) as DOMRect;
    fireEvent(rows[1]!, drop);
    fireEvent.dragEnd(rows[0]!);
    fireEvent.contextMenu(rows[0]!);

    expect(screen.getByRole('menu', { name: 'Actions for first' }).classList.contains('closing')).toBe(true);
  });
});

describe('SessionsRail drag-to-reorder indicator', () => {
  const dataTransfer = () => ({ setData: vi.fn(), effectAllowed: '', dropEffect: '' });
  const rowFor = (view: ReturnType<typeof render>, index: number) =>
    view.container.querySelectorAll('.session-row')[index] as HTMLElement;
  // jsdom's DragEvent carries no pointer coordinates and lays nothing out, so
  // dispatch a mouse event under the drag type and give the row a rect.
  const dragEvent = (type: string, clientY: number) => {
    const event = new MouseEvent(type, { bubbles: true, clientY });
    Object.defineProperty(event, 'dataTransfer', { value: dataTransfer() });
    return event;
  };
  const over = (row: HTMLElement, half: 'top' | 'bottom', type: 'dragover' | 'drop') => {
    row.getBoundingClientRect = () => ({ top: 0, height: 20 }) as DOMRect;
    fireEvent(row, dragEvent(type, half === 'top' ? 4 : 16));
  };

  function railWithThree() {
    const sessions = ['a', 'b', 'c'].map((suffix) => ({
      ...session(), id: suffix, name: suffix, hostId: LOCAL_HOST_ID, hostName: 'This host',
    }));
    const reorderAgent = vi.fn();
    useStore.setState({
      sessions: Object.fromEntries(sessions.map((s) => [s.id, s])),
      order: ['a', 'b', 'c'],
      hosts: [{ id: LOCAL_HOST_ID, name: 'This host', status: 'connected', local: true }],
      reorderAgent,
    });
    const view = render(<SessionsRail />);
    fireEvent(rowFor(view, 1), dragEvent('dragstart', 0));
    return { view, reorderAgent };
  }

  it('shows one line per crack and none for the dragged card’s own slots', () => {
    const { view } = railWithThree();

    // The crack above the dragged row, reached from the row above's bottom
    // half or the dragged row itself: no move to promise, so no line.
    over(rowFor(view, 0), 'bottom', 'dragover');
    expect(view.container.querySelector('.drop-before, .drop-after')).toBeNull();
    // The crack below the dragged row, reached from the next row's top half.
    over(rowFor(view, 2), 'top', 'dragover');
    expect(view.container.querySelector('.drop-before, .drop-after')).toBeNull();

    // A real destination renders exactly one line, on the row below the crack.
    over(rowFor(view, 0), 'top', 'dragover');
    expect(view.container.querySelectorAll('.drop-before, .drop-after')).toHaveLength(1);
    expect(rowFor(view, 0).className).toContain('drop-before');
    // Past the last row the line has nowhere below it and hugs that row.
    over(rowFor(view, 2), 'bottom', 'dragover');
    expect(rowFor(view, 2).className).toContain('drop-after');
  });

  it('ignores a release on a crack the dragged card already occupies', () => {
    const { view, reorderAgent } = railWithThree();

    over(rowFor(view, 0), 'bottom', 'drop');
    expect(reorderAgent).not.toHaveBeenCalled();
  });

  it('reorders against the row below the crack the line was drawn at', () => {
    const { view, reorderAgent } = railWithThree();

    over(rowFor(view, 0), 'top', 'drop');
    expect(reorderAgent).toHaveBeenCalledWith('b', 'a', false);
  });

  it('docks linked sessions and drags them as one block that nothing drops into', () => {
    const sessions = ['a', 'b', 'c', 'd'].map((suffix) => ({
      ...session(), id: suffix, name: suffix, hostId: LOCAL_HOST_ID, hostName: 'This host',
      linkedFrom: suffix === 'd' ? [{ from: { host: LOCAL_HOST_ID, agent: 'a' }, paused: true }] : undefined,
    }));
    const reorderAgent = vi.fn();
    useStore.setState({
      sessions: Object.fromEntries(sessions.map((s) => [s.id, s])),
      order: ['a', 'b', 'c', 'd'],
      hosts: [{ id: LOCAL_HOST_ID, name: 'This host', status: 'connected', local: true }],
      reorderAgent,
    });
    const view = render(<SessionsRail />);
    const names = () => [...view.container.querySelectorAll('.session-row .name-text')].map((node) => node.textContent);
    // 'd' docks under 'a' in one card, and that order is persisted once.
    expect(names()).toEqual(['a', 'd', 'b', 'c']);
    expect(view.container.querySelectorAll('.link-group .session-row')).toHaveLength(2);
    expect(reorderAgent.mock.calls).toEqual([['d', 'a', true]]);
    reorderAgent.mockClear();

    // Another card hovering inside the block snaps to its edge: the top half
    // of the block's second row means above the whole block.
    fireEvent(rowFor(view, 3), dragEvent('dragstart', 0));
    over(rowFor(view, 1), 'top', 'dragover');
    expect(rowFor(view, 0).className).toContain('drop-before');
    fireEvent(rowFor(view, 3), dragEvent('dragend', 0));

    // Dragging either member carries the whole block.
    fireEvent(rowFor(view, 1), dragEvent('dragstart', 0));
    expect(rowFor(view, 0).className).toContain('dragging');
    over(rowFor(view, 3), 'bottom', 'drop');
    expect(reorderAgent.mock.calls).toEqual([['a', 'c', true], ['d', 'a', true]]);
  });
});

describe('SessionsRail linked sessions', () => {
  const local = (id: string, extra: Partial<SessionView> = {}) => ({ ...session(), id, name: id, hostId: LOCAL_HOST_ID, hostName: 'This host', ...extra }) as SessionView;
  const hosts = [
    { id: LOCAL_HOST_ID, name: 'This host', status: 'connected' as const, local: true },
    { id: 'worker', name: 'Worker', status: 'connected' as const, nodeId: 'worker' },
  ];
  // jsdom has no layout: place the rail's viewport and its rows by class so a
  // revealed row sits below the fold, and record the scroll and pulse.
  const scrollBy = vi.fn();
  const animate = vi.fn();
  const rect = (top: number, bottom: number) => ({ top, bottom, left: 0, right: 200, width: 200, height: bottom - top, x: 0, y: top, toJSON: () => ({}) }) as DOMRect;
  const originalRect = Element.prototype.getBoundingClientRect;
  beforeEach(() => {
    scrollBy.mockClear();
    animate.mockClear();
    Element.prototype.scrollBy = scrollBy;
    Object.defineProperty(Element.prototype, 'animate', { configurable: true, writable: true, value: animate });
    Element.prototype.getBoundingClientRect = function (this: Element) {
      if (this.classList.contains('rail-expanded')) return rect(0, 300);
      if (this.classList.contains('session-row')) return rect(500, 540);
      return originalRect.call(this);
    };
  });
  afterEach(() => {
    delete (Element.prototype as Partial<Element>).scrollBy;
    delete (Element.prototype as Partial<Element>).animate;
    Element.prototype.getBoundingClientRect = originalRect;
  });

  it('unlinks a session from its context menu, both directions', async () => {
    const deleteAgentLink = vi.fn().mockResolvedValue({});
    useStore.setState({
      sessions: {
        a: local('a', { linkedFrom: [{ from: { host: LOCAL_HOST_ID, agent: 'b' } }] }),
        b: local('b', { linkedFrom: [{ from: { host: LOCAL_HOST_ID, agent: 'a' } }] }),
      },
      order: ['a', 'b'], hosts, deleteAgentLink, reorderAgent: vi.fn(),
    });
    const view = render(<SessionsRail />);
    fireEvent.contextMenu(view.container.querySelectorAll('.session-row')[0]!, { clientX: 10, clientY: 10 });
    fireEvent.click(screen.getByRole('menuitem', { name: 'Unlink' }));
    await waitFor(() => expect(screen.queryByRole('menuitem', { name: 'Unlink' })).toBeNull());
    expect(deleteAgentLink.mock.calls).toEqual([
      ['a', expect.objectContaining({ host: LOCAL_HOST_ID, agent: 'b' }), 'session'],
      ['b', expect.objectContaining({ host: LOCAL_HOST_ID, agent: 'a' }), 'session'],
    ]);
  });

  it('jumps straight to a lone cross-host peer when its chip is clicked', () => {
    const focus = vi.fn();
    useStore.setState({
      sessions: {
        a: local('a', { linkedFrom: [{ from: { host: 'worker', agent: 'x' } }] }),
        'fed~worker~x': { ...session(), id: 'fed~worker~x', name: 'x' } as SessionView,
      },
      order: ['a', 'fed~worker~x'], hosts, focus, reorderAgent: vi.fn(),
    });
    render(<SessionsRail />);
    fireEvent.click(screen.getAllByRole('button', { name: /on other hosts/ })[0]);
    expect(focus).toHaveBeenCalledWith('fed~worker~x');
    expect(document.body.querySelector('.link-remote-list')).toBeNull();
  });

  it('lists several cross-host peers in a viewport-clamped, pulsing popover that focuses them', () => {
    const focus = vi.fn();
    useStore.setState({
      sessions: {
        a: local('a', { linkedFrom: [{ from: { host: 'worker', agent: 'x' } }, { from: { host: 'worker', agent: 'y' } }] }),
        'fed~worker~x': { ...session(), id: 'fed~worker~x', name: 'x' } as SessionView,
        'fed~worker~y': { ...session(), id: 'fed~worker~y', name: 'y' } as SessionView,
      },
      order: ['a', 'fed~worker~x', 'fed~worker~y'], hosts, focus, reorderAgent: vi.fn(),
    });
    render(<SessionsRail />);
    const chips = screen.getAllByRole('button', { name: /2 sessions on other hosts/ });
    chips[0].getBoundingClientRect = () => ({ left: -40, bottom: 30 }) as DOMRect;
    fireEvent.click(chips[0]);
    expect(focus).not.toHaveBeenCalled();
    const list = document.body.querySelector<HTMLElement>('.link-remote-list')!;
    expect(list.style.left).toBe('8px');
    const pulse = list.querySelector('.link-pulse-list');
    expect(pulse).not.toBeNull();
    // A second click keeps the list open and restarts the pulse.
    fireEvent.click(chips[0]);
    expect(document.body.querySelector('.link-remote-list .link-pulse-list')).not.toBe(pulse);
    fireEvent.click(within(list).getByRole('menuitem', { name: /x/ }));
    expect(focus).toHaveBeenCalledWith('fed~worker~x');
  });

  it('opens the folded host section of a peer chosen from the list, scrolls to it, then pulses it', () => {
    localStorage.setItem('tandem.sessionsRail.collapsedHosts', '["worker"]');
    try {
      const focus = vi.fn();
      useStore.setState({
        sessions: {
          a: local('a', { linkedFrom: [{ from: { host: 'worker', agent: 'x' } }] }),
          'fed~worker~x': { ...session(), id: 'fed~worker~x', name: 'x' } as SessionView,
        },
        order: ['a', 'fed~worker~x'], hosts, focus, reorderAgent: vi.fn(),
      });
      render(<SessionsRail />);
      expect(screen.queryByRole('button', { name: 'Rename x' })).toBeNull();
      fireEvent.click(screen.getByRole('button', { name: /on other hosts/ }));
      expect(focus).toHaveBeenCalledWith('fed~worker~x');
      const row = screen.getByRole('button', { name: 'Rename x' }).closest('.session-row');
      const scroller = row!.closest('.rail-expanded')!;
      // Bottom edge past the viewport's, plus a small margin.
      expect(scrollBy.mock.calls).toEqual([[{ top: 248, behavior: 'smooth' }]]);
      expect(scrollBy.mock.contexts).toEqual([scroller]);
      expect(animate).not.toHaveBeenCalled();
      fireEvent(scroller, new Event('scrollend'));
      expect(animate.mock.contexts).toEqual([row]);
      expect(localStorage.getItem('tandem.sessionsRail.collapsedHosts')).toBe('[]');
    } finally {
      localStorage.removeItem('tandem.sessionsRail.collapsedHosts');
    }
  });
});

describe('SessionsRail drop animation', () => {
  const dataTransfer = () => ({ setData: vi.fn(), effectAllowed: '', dropEffect: '' });
  const dragEvent = (type: string, clientY: number) => {
    const event = new MouseEvent(type, { bubbles: true, clientY });
    Object.defineProperty(event, 'dataTransfer', { value: dataTransfer() });
    return event;
  };
  // jsdom lays nothing out, so give every row a 40px slot derived from where
  // it currently sits among its siblings — the reorder then moves it for real.
  const layOutRows = (view: ReturnType<typeof render>) => {
    for (const node of view.container.querySelectorAll('.session-row')) {
      const row = node as HTMLElement;
      row.getBoundingClientRect = () =>
        ({ top: [...row.parentElement!.children].indexOf(row) * 40, height: 40 }) as DOMRect;
    }
  };

  it('slides the displaced cards, leaving the dropped one where the pointer left it', () => {
    const animate = vi.fn();
    Object.defineProperty(Element.prototype, 'animate', { configurable: true, writable: true, value: animate });
    const sessions = ['a', 'b', 'c'].map((suffix) => ({
      ...session(), id: suffix, name: suffix, hostId: LOCAL_HOST_ID, hostName: 'This host',
    }));
    useStore.setState({
      sessions: Object.fromEntries(sessions.map((s) => [s.id, s])),
      order: ['a', 'b', 'c'],
      hosts: [{ id: LOCAL_HOST_ID, name: 'This host', status: 'connected', local: true }],
    });
    const view = render(<SessionsRail />);
    layOutRows(view);
    const rows = () => [...view.container.querySelectorAll('.session-row')].map((row) => row.querySelector('.name')?.textContent?.trim());

    const last = view.container.querySelectorAll('.session-row')[2] as HTMLElement;
    fireEvent(last, dragEvent('dragstart', 0));
    // The top half of the first row: 'c' goes to the front, 'a' and 'b' shift down.
    fireEvent(view.container.querySelectorAll('.session-row')[0]!, dragEvent('drop', 4));

    expect(useStore.getState().order).toEqual(['c', 'a', 'b']);
    expect(rows()[0]).toContain('c');
    // 'a' and 'b' each drop a slot from where they were; 'c' is already under
    // the pointer at the front, so it is not animated at all.
    const offsets = animate.mock.calls.map(([frames]) => (frames as Keyframe[])[0].transform);
    expect(offsets).toEqual(['translateY(-40px)', 'translateY(-40px)']);
    for (const [frames] of animate.mock.calls) expect((frames as Keyframe[])[1].transform).toBe('translateY(0)');
  });

  it('slides cards into a deleted row and keeps hover actions mounted', async () => {
    const animate = vi.fn();
    Object.defineProperty(Element.prototype, 'animate', { configurable: true, writable: true, value: animate });
    const sessions = ['a', 'b', 'c'].map((suffix) => ({
      ...session(), id: suffix, name: suffix, hostId: LOCAL_HOST_ID, hostName: 'This host',
    }));
    const closeAgent = vi.fn(async (id: string) => {
      const state = useStore.getState();
      const remaining = { ...state.sessions };
      delete remaining[id];
      useStore.setState({ sessions: remaining, order: state.order.filter((candidate) => candidate !== id) });
      return {};
    });
    useStore.setState({
      sessions: Object.fromEntries(sessions.map((s) => [s.id, s])),
      order: ['a', 'b', 'c'],
      hosts: [{ id: LOCAL_HOST_ID, name: 'This host', status: 'connected', local: true }],
      getClosePreview: vi.fn().mockResolvedValue({ kind: 'worktree' }),
      closeAgent,
    });
    const view = render(<SessionsRail />);
    layOutRows(view);

    // Actions remain in the DOM and CSS owns their hover visibility. That lets
    // :hover transfer to c when it animates under the stationary pointer.
    expect(view.container.querySelectorAll('.session-actions')).toHaveLength(3);
    fireEvent.click(view.container.querySelectorAll<HTMLButtonElement>('.delete-btn')[1]!);

    await waitFor(() => expect(closeAgent).toHaveBeenCalledWith('b', false, true));
    await waitFor(() => expect(view.container.querySelectorAll('.session-row')).toHaveLength(2));
    expect(view.container.querySelectorAll('.session-actions')).toHaveLength(2);
    expect(animate).toHaveBeenCalledTimes(1);
    expect((animate.mock.calls[0]![0] as Keyframe[])[0].transform).toBe('translateY(40px)');
  });
});

describe('SessionsRail agent messaging', () => {
  it('shows a ticking waiting-on line and an open-asks badge', () => {
    vi.useFakeTimers();
    try {
      vi.setSystemTime(new Date('2026-01-01T00:10:00Z'));
      const agent = {
        ...session(),
        waitingOn: [{ requestId: 'req_1', to: { host: 'node-b', agent: 'sess-b', name: 'api-worker' }, since: '2026-01-01T00:07:00Z', deadline: '2026-01-01T00:37:00Z' }],
        openAsks: 2,
      };
      useStore.setState({ sessions: { [agent.id]: agent }, order: [agent.id], focusedId: agent.id, hosts: [{ id: LOCAL_HOST_ID, name: 'This host', status: 'connected', local: true }, { id: 'worker', name: 'Worker', status: 'connected' }] });

      const view = render(<SessionsRail />);
      expect(view.container.querySelector('.session-waiting')?.textContent).toBe('⏳ waiting on @api-worker · 3m 00s');
      expect(view.container.querySelector('.session-ask-badge')?.textContent).toBe('✉ 2');

      act(() => { vi.advanceTimersByTime(5000); });
      expect(view.container.querySelector('.session-waiting')?.textContent).toBe('⏳ waiting on @api-worker · 3m 05s');
    } finally {
      vi.useRealTimers();
    }
  });

  it('focuses and reveals the session a waiting-on name refers to', () => {
    const peer = { ...session(), id: 'fed~worker~sess-b', name: 'api-worker' };
    const agent = {
      ...session(),
      waitingOn: [{ requestId: 'req_1', to: { host: 'worker', agent: 'sess-b', name: 'api-worker' }, since: '2026-01-01T00:07:00Z', deadline: '2026-01-01T00:37:00Z' }],
    };
    useStore.setState({ sessions: { [agent.id]: agent, [peer.id]: peer }, order: [agent.id, peer.id], focusedId: agent.id, hosts: [{ id: LOCAL_HOST_ID, name: 'This host', status: 'connected', local: true }, { id: 'worker', name: 'Worker', status: 'connected' }] });
    const view = render(<SessionsRail />);
    fireEvent.click(view.getByRole('button', { name: '@api-worker' }));
    expect(useStore.getState().focusedId).toBe(peer.id);
    expect(useStore.getState().railReveal?.id).toBe(peer.id);
  });

  it('omits both indicators when nothing is pending', () => {
    const agent = { ...session(), waitingOn: [], openAsks: 0 };
    useStore.setState({ sessions: { [agent.id]: agent }, order: [agent.id], focusedId: agent.id });
    const view = render(<SessionsRail />);
    expect(view.container.querySelector('.session-waiting')).toBeNull();
    expect(view.container.querySelector('.session-ask-badge')).toBeNull();
  });
});

describe('SessionsRail harness build', () => {
  it('moves an outdated build with a harness restart', async () => {
    const restartHarness = vi.fn().mockResolvedValue({});
    const agent = { ...session(), build: { pinned: '19.4.1+fork.cda8601c56e2', current: '19.4.2+fork.67b5fed39334', currentInstalled: true, outdated: true } };
    useStore.setState({ sessions: { [agent.id]: agent }, order: [agent.id], focusedId: agent.id, restartHarness });
    const view = render(<SessionsRail />);

    fireEvent.contextMenu(view.container.querySelector('.session-row')!);
    fireEvent.click(screen.getByRole('menuitem', { name: 'Restart on current build' }));
    await waitFor(() => expect(restartHarness).toHaveBeenCalledWith(agent.id));
  });

  it('offers a plain restart for a session on the current build', () => {
    const agent = { ...session(), build: { pinned: '0.0.33', current: '0.0.33', currentInstalled: true } };
    useStore.setState({ sessions: { [agent.id]: agent }, order: [agent.id], focusedId: agent.id });
    const view = render(<SessionsRail />);
    fireEvent.contextMenu(view.container.querySelector('.session-row')!);
    expect(screen.getByRole('menuitem', { name: 'Restart harness' })).toBeTruthy();
  });
});

describe('SessionsRail host headers', () => {
  afterEach(() => localStorage.clear());

  it('keeps empty fleet hosts visible after the last session closes', () => {
    const remote = session();
    useStore.setState({
      sessions: { [remote.id]: remote }, order: [remote.id],
      hosts: [
        { id: LOCAL_HOST_ID, hostname: 'bifrost', local: true, status: 'connected' },
        { id: 'worker', name: 'Worker', status: 'connected' },
        { id: 'offline', name: 'Offline worker', status: 'offline' },
        { id: 'accepted', name: 'Accepted worker', status: 'accepted' },
        { id: 'pending', name: 'Pending worker', status: 'pending' },
        { id: 'rejected', name: 'Rejected worker', status: 'rejected' },
      ],
    });
    const view = render(<SessionsRail />);
    const headers = () => [...view.container.querySelectorAll('.session-host-divider')];
    expect(headers().map((header) => header.querySelector('.session-host-name')?.textContent))
      .toEqual(['bifrost', 'Worker', 'Offline worker', 'Accepted worker']);
    expect(headers().map((header) => header.querySelector('.session-host-count')?.textContent))
      .toEqual(['0', '1', '0', '0']);

    act(() => useStore.setState({ sessions: {}, order: [] }));
    expect(headers()).toHaveLength(4);
    expect(headers().map((header) => header.querySelector('.session-host-count')?.textContent))
      .toEqual(['0', '0', '0', '0']);
    expect(screen.queryByText('No sessions yet.')).toBeNull();
    fireEvent.click(headers()[1]);
    expect(headers()[1].getAttribute('aria-expanded')).toBe('false');
    fireEvent.contextMenu(headers()[1]);
    expect(screen.getByRole('menuitem', { name: 'Spawn agent here' })).not.toBeNull();
    fireEvent.click(headers()[1]);
    fireEvent.click(screen.getByRole('button', { name: 'Spawn agent on Worker' }));
    expect(useStore.getState()).toMatchObject({ modal: 'spawn', spawnHostId: 'worker' });
  });

  it('labels the local host by hostname, counts sessions, and collapses on click', () => {
    const remote = session();
    const local = { ...session(), id: 'local-1', name: 'Local agent', hostId: LOCAL_HOST_ID, hostName: undefined };
    useStore.setState({
      sessions: { [remote.id]: remote, [local.id]: local },
      // Duplicate summaries must never produce duplicate React keys or ghost rows.
      order: [local.id, local.id, remote.id],
      focusedId: null,
      hosts: [
        { id: LOCAL_HOST_ID, name: 'This host', hostname: 'bifrost', status: 'connected', local: true },
        { id: 'worker', name: 'Worker', status: 'offline' },
      ],
    });
    const view = render(<SessionsRail />);
    const headers = view.container.querySelectorAll('.session-host-divider');
    expect(headers[0].querySelector('.session-host-name')?.textContent).toBe('bifrost');
    expect(headers[0].querySelector('.session-host-local')?.textContent).toBe('(local)');
    expect(headers[0].querySelector('.session-host-count')?.textContent).toBe('1');
    expect(headers[1].querySelector('.session-host-local')).toBeNull();
    expect(headers[1].querySelector('.session-host-dot')?.getAttribute('title')).toMatch(/^Offline/);

    expect(view.container.querySelectorAll('.session-row')).toHaveLength(2);
    fireEvent.click(screen.getByText('Local agent'));
    expect(useStore.getState().focusedId).toBe(local.id);
    fireEvent.click(headers[0]);
    expect(screen.queryByText('Local agent')).toBeNull();
    expect(screen.queryByText('Remote agent')).not.toBeNull();
    fireEvent.click(headers[1]);
    expect(screen.queryByText('Remote agent')).toBeNull();
    expect(headers[1].getAttribute('aria-expanded')).toBe('false');
    fireEvent.click(headers[1]);
    expect(screen.queryByText('Remote agent')).not.toBeNull();
  });
});

it('splits host counts into read and unread sessions, including manual reminders', () => {
  const read = session();
  const unread = { ...session(), id: 'unread', manuallyUnread: true };
  useStore.setState({
    sessions: { [read.id]: read, [unread.id]: unread },
    order: [read.id, unread.id],
    hosts: [{ id: 'worker', name: 'Worker', status: 'connected' }],
  });
  render(<SessionsRail />);
  expect(screen.getByLabelText('1 read, 1 unread sessions').textContent).toBe('1+1');
  act(() => useStore.getState().focus(unread.id));
  expect(screen.getByLabelText('2 read, 0 unread sessions').textContent).toBe('2');
});

describe('SessionsRail subagent children', () => {
  // A local session; `parent` plus `subagent` make it a subagent child.
  function local(id: string, overrides: Partial<SessionView> = {}): SessionView {
    return { ...session(), id, name: id, hostId: undefined, hostName: undefined, ...overrides };
  }
  function child(id: string, parentId: string, state: 'running' | 'idle', overrides: Partial<SessionView> = {}): SessionView {
    return local(id, {
      parentId,
      subagent: { externalId: `ext/${id}`, title: `Task ${id}`, description: `Does ${id}`, state, canPrompt: false },
      status: state === 'running' ? 'working' : 'idle',
      ...overrides,
    });
  }
  function show(sessions: SessionView[], order = sessions.map((s) => s.id)) {
    useStore.setState({ sessions: Object.fromEntries(sessions.map((s) => [s.id, s])), order });
    return render(<SessionsRail />);
  }
  const rowNames = (view: RenderResult) =>
    [...view.container.querySelectorAll('.session-row .name')].map((name) => name.firstChild?.textContent);

  it('nests children (and grandchildren) under their parent as read-only rows', () => {
    // The daemon order interleaves children with unrelated sessions; the rail
    // still draws each child directly beneath its parent.
    useStore.setState({ focusedId: 'grandkid' });
    const view = show(
      [local('root'), local('other'), child('kid', 'root', 'running'), child('grandkid', 'kid', 'running')],
      ['kid', 'root', 'grandkid', 'other'],
    );

    expect(rowNames(view)).toEqual(['root', 'Task kid', 'Task grandkid', 'other']);
    expect(view.container.querySelector('[aria-label="Subagents of root"] [aria-label="Subagents of kid"]')).toBeTruthy();
    const kid = view.container.querySelectorAll<HTMLElement>('.session-row')[1];
    expect(kid.className).toContain('subagent');
    expect(kid.getAttribute('draggable')).toBe('false');
    expect(kid.querySelector('.delete-btn, .rename-btn')).toBeNull();
    expect(kid.textContent).toContain('running');
    expect(kid.textContent).toContain('Does kid');
    fireEvent.contextMenu(kid);
    expect(screen.queryByRole('menuitem', { name: 'Delete' })).toBeNull();
    expect(screen.queryByRole('menuitem', { name: 'Edit name' })).toBeNull();
    expect(screen.getByRole('menuitem', { name: 'View details' })).toBeTruthy();
    expect(screen.queryByRole('menuitem', { name: 'Send result to parent' })).toBeNull();
    // Only top-level sessions are counted.
    expect(view.container.querySelector('.rail-head .count')?.textContent).toBe('2');
  });

  it('expands children only while their tree is focused, and remembers the user’s choice', () => {
    const view = show([local('root'), child('kid', 'root', 'idle', { subagent: { externalId: 'ext/kid', state: 'idle', stopReason: 'error', canPrompt: false } }), local('other')]);
    expect(rowNames(view)).toEqual(['root', 'other']);

    act(() => useStore.setState({ focusedId: 'root' }));
    expect(rowNames(view)).toEqual(['root', 'kid', 'other']);
    act(() => useStore.setState({ focusedId: 'kid' }));
    expect(rowNames(view)).toEqual(['root', 'kid', 'other']);
    act(() => useStore.setState({ focusedId: 'other' }));
    expect(rowNames(view)).toEqual(['root', 'other']);

    fireEvent.click(screen.getByRole('button', { name: 'Show 1 subagent' }));
    // Untitled children fall back to the session name and show how they stopped.
    expect(rowNames(view)).toEqual(['root', 'kid', 'other']);
    expect(view.container.querySelectorAll('.session-row')[1].textContent).toContain('error');
    expect(JSON.parse(localStorage.getItem('tandem.sessionsRail.subagentFolds')!)).toEqual({ root: false });

    // Focusing the tree would expand it by default; the stored choice still wins.
    fireEvent.click(screen.getByRole('button', { name: 'Hide 1 subagent' }));
    act(() => useStore.setState({ focusedId: 'root' }));
    expect(rowNames(view)).toEqual(['root', 'other']);
  });

  it('rolls hidden children’s unread turns and approvals up onto the folded parent', () => {
    const approval = { reqId: 'r1', toolCallId: 't1', title: 'Run', options: [] };
    const view = show([
      local('root'),
      child('a', 'root', 'idle', { turnNotifications: [{ seq: 4, severity: 'success', createdAt: 1 }] as SessionView['turnNotifications'] }),
      child('b', 'a', 'idle', { pendingApprovals: [approval] as SessionView['pendingApprovals'] }),
    ]);
    const rollup = view.container.querySelector('.subagent-rollup');
    expect(rollup?.textContent).toBe('↳2');
    expect(rollup?.className).toContain('sev-attention');

    // Expanding the root moves the badge down to the still-folded child.
    fireEvent.click(screen.getByRole('button', { name: 'Show 2 subagents' }));
    const rollups = view.container.querySelectorAll('.subagent-rollup');
    expect(rollups).toHaveLength(1);
    expect(rollups[0].closest('.session-row')?.textContent).toContain('Task a');
    expect(rollups[0].textContent).toBe('↳1');
  });

  it("sends a live child's result to its parent from the context menu", async () => {
    const subagentSendToParent = vi.fn().mockResolvedValue({ error: 'no result yet' });
    useStore.setState({ subagentSendToParent, focusedId: 'kid' });
    const view = show([local('root'), child('kid', 'root', 'running', { subagent: { externalId: 'ext/kid', state: 'running', canPrompt: true, canSendToParent: true } })]);
    fireEvent.contextMenu(view.container.querySelectorAll('.session-row')[1]);
    fireEvent.click(screen.getByRole('menuitem', { name: 'Send result to parent' }));
    expect(subagentSendToParent).toHaveBeenCalledWith('kid');
    expect(await screen.findByText('no result yet')).toBeTruthy();
  });

  it('keeps a child whose parent is not listed as a top-level row', () => {
    const view = show([local('other'), child('orphan', 'gone', 'running')]);
    expect(rowNames(view)).toEqual(['other', 'Task orphan']);
    expect(view.container.querySelector('.session-children')).toBeNull();
  });
});
