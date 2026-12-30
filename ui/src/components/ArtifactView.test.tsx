import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { useStore } from '../store';
import type { SessionView } from '../store';
import { artifactDocument } from '../artifactDocument';
import { artifactHash, parseArtifactRoute, type ArtifactEvent } from '../artifacts';
import { ArtifactCard, ArtifactPage } from './ArtifactView';

const initialState = useStore.getState();
const artifact: ArtifactEvent = { kind: 'artifact', artifactId: 'a'.repeat(64), type: 'html', title: 'Latency report', filename: 'latency.html', mimeType: 'text/html', size: 2048, createdAt: 1 };

beforeEach(() => {
  history.replaceState(null, '', '/');
  useStore.setState({ listArtifactRevisions: vi.fn(async () => []) });
  vi.spyOn(globalThis, 'fetch').mockImplementation(async () => new Response('<h1>Report</h1>', { status: 200 }));
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  useStore.setState(initialState, true);
  history.replaceState(null, '', '/');
});

describe('artifact routes', () => {
  it('round-trips federated session IDs', () => {
    const hash = artifactHash('fed~host~api/7', 'abc');
    expect(parseArtifactRoute(hash)).toEqual({ sessionId: 'fed~host~api/7', artifactId: 'abc' });
    expect(parseArtifactRoute('#t=token')).toBeNull();
    expect(parseArtifactRoute('#/artifact/only')).toBeNull();
    expect(parseArtifactRoute(artifactHash('s', 'art-1', 'f00d'))).toEqual({ sessionId: 's', artifactId: 'art-1', revision: 'f00d' });
    expect(parseArtifactRoute('#/artifact/s/a/')).toBeNull();
  });
});

describe('artifactDocument', () => {
  const base = '<base href="about:srcdoc">';
  it('keeps #anchor links in the document without disturbing the doctype', () => {
    expect(artifactDocument('<a href="#x">go</a>')).toBe(`${base}<a href="#x">go</a>`);
    expect(artifactDocument('<!-- c -->\n<!DOCTYPE html><html>')).toBe(`<!-- c -->\n<!DOCTYPE html>${base}<html>`);
    expect(artifactDocument('<base target="_blank"><p>', '<i>')).toBe(`<i>${base}<base target="_blank"><p>`);
  });

  it('leaves documents that need another base alone', () => {
    for (const html of ['<base target="_top" href="https://example.com/">', '<script src="//cdn.example.com/x.js"></script>', '<style>a{background:url(//cdn.example.com/x.png)}</style>']) {
      expect(artifactDocument(html)).toBe(html);
    }
  });
});

describe('ArtifactCard', () => {
  it('previews in a script-only sandbox and opens the artifact page', async () => {
    render(<ArtifactCard sessionId="sess-1" artifact={artifact} />);
    const frame = await screen.findByTitle('Preview of Latency report');
    expect(frame.getAttribute('sandbox')).toBe('allow-scripts');
    expect(frame.getAttribute('srcdoc')).toBe('<h1>Report</h1>');
    const [url, init] = vi.mocked(fetch).mock.calls[0];
    expect(url).toBe(`/api/agents/sess-1/assets/${artifact.artifactId}`);
    expect(init).toBeDefined();
    fireEvent.click(screen.getByRole('button', { name: 'Open Latency report' }));
    expect(parseArtifactRoute(window.location.hash)).toEqual({ sessionId: 'sess-1', artifactId: artifact.artifactId });
  });

  it('previews and opens the exact revision it announced', async () => {
    render(<ArtifactCard sessionId="sess-1" artifact={{ ...artifact, artifactId: 'art-1', revision: 'beef', revisionNumber: 3 }} />);
    await screen.findByTitle('Preview of Latency report');
    expect(vi.mocked(fetch).mock.calls[0][0]).toBe('/api/agents/sess-1/artifacts/art-1/beef');
    expect(screen.getByText('rev 3')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Open Latency report' }));
    expect(parseArtifactRoute(window.location.hash)).toEqual({ sessionId: 'sess-1', artifactId: 'art-1', revision: 'beef' });
  });
});

describe('ArtifactPage', () => {
  it('shows the artifact full-page without same-origin access', async () => {
    useStore.setState({ sessions: { 'sess-2': { id: 'sess-2', name: 'planner', events: [{ seq: 4, event: artifact }] } as unknown as SessionView } });
    render(<ArtifactPage route={{ sessionId: 'sess-2', artifactId: artifact.artifactId }} />);
    expect(screen.getByText('Latency report')).toBeTruthy();
    const frame = await screen.findByTitle('Latency report');
    expect(frame.getAttribute('sandbox')).not.toContain('allow-same-origin');
    expect(frame.getAttribute('srcdoc')).toBe(artifactDocument('<h1>Report</h1>'));
    await waitFor(() => expect((screen.getByRole('button', { name: 'Download' }) as HTMLButtonElement).disabled).toBe(false));
  });

  it('Back leaves a directly-opened artifact route', () => {
    history.replaceState(null, '', artifactHash('sess-2', 'abc'));
    render(<ArtifactPage route={{ sessionId: 'sess-2', artifactId: 'abc' }} />);
    act(() => { fireEvent.click(screen.getByRole('button', { name: /Back/ })); });
    expect(window.location.hash).toBe('');
  });

  it('picks another revision from the header without adding history', async () => {
    const rev = (n: number, revision: string) => ({ artifactId: 'art-1', revision, revisionNumber: n, title: `Plan v${n}`, filename: 'plan.html', size: 10, contentSha256: `sha${n}`, sessionId: 'sess-3', sessionName: `s${n}`, createdAt: n * 1000 });
    const listArtifactRevisions = vi.fn(async () => [rev(2, 'r2'), rev(1, 'r1')]);
    useStore.setState({ listArtifactRevisions });
    history.replaceState({ tandemArtifact: true }, '', artifactHash('sess-3', 'art-1', 'r1'));
    const { rerender } = render(<ArtifactPage route={{ sessionId: 'sess-3', artifactId: 'art-1', revision: 'r1' }} />);
    const picker = await screen.findByRole('combobox', { name: 'Revision' }) as HTMLSelectElement;
    expect(picker.value).toBe('r1');
    expect(screen.getByText('Plan v1')).toBeTruthy();
    expect(vi.mocked(fetch).mock.calls[0][0]).toBe('/api/agents/sess-3/artifacts/art-1/r1');
    fireEvent.change(picker, { target: { value: 'r2' } });
    const route = parseArtifactRoute(window.location.hash)!;
    expect(route).toEqual({ sessionId: 'sess-3', artifactId: 'art-1', revision: 'r2' });
    expect((history.state as { tandemArtifact?: boolean }).tandemArtifact).toBe(true);
    rerender(<ArtifactPage route={route} />);
    await screen.findByText('Plan v2');
    await waitFor(() => expect(vi.mocked(fetch).mock.calls.some(([url]) => url === '/api/agents/sess-3/artifacts/art-1/r2')).toBe(true));
  });

  it('sends a quoted review to the displayed revision’s publisher, not the route session', async () => {
    const prompt = vi.fn().mockResolvedValueOnce({ error: 'Temporarily unavailable' }).mockResolvedValueOnce({ disposition: 'queued' });
    const revision = { artifactId: 'art-review', revision: 'review-r2', revisionNumber: 2, title: 'Proposal', filename: 'proposal.html', size: 10, contentSha256: 'sha', sessionId: 'new-author', createdAt: 1 };
    const publisherId = 'fed~workbench~new-author';
    useStore.setState({
      conn: 'connected',
      hosts: [{ id: 'workbench', name: 'Workbench', status: 'connected', access: 'operate' }],
      sessions: { [publisherId]: { id: publisherId, name: 'New author' } as SessionView },
      prompt,
      listArtifactRevisions: async () => [revision],
    });
    render(<ArtifactPage route={{ sessionId: 'fed~workbench~old-author', artifactId: revision.artifactId, revision: revision.revision }} />);
    await screen.findByTitle('Proposal');
    fireEvent.click(screen.getByRole('button', { name: 'Review' }));
    expect(screen.getByText('To New author')).toBeTruthy();
    const comment = screen.getByLabelText('Comment 1') as HTMLTextAreaElement;
    fireEvent.change(comment, { target: { value: 'Show the reconnect path.' } });
    fireEvent.change(screen.getByLabelText('Quote or section (optional)'), { target: { value: 'Relay fallback' } });
    fireEvent.click(screen.getByRole('button', { name: 'Add comment' }));
    fireEvent.change(screen.getByLabelText('Comment 2'), { target: { value: 'Approve the rest.' } });
    const send = screen.getByRole('button', { name: 'Send feedback' });
    fireEvent.click(send);
    await screen.findByRole('alert');
    expect(comment.value).toBe('Show the reconnect path.');
    fireEvent.click(send);
    await screen.findByText('Feedback queued.');
    expect(prompt).toHaveBeenCalledTimes(2);
    expect(prompt).toHaveBeenLastCalledWith(publisherId, [
      { type: 'text', text: 'Review feedback for artifact art-review, revision review-r2 (rev 2).' },
      { type: 'quote', refSeq: 0, role: 'artifact', quote: 'Relay fallback', comment: 'Show the reconnect path.' },
      { type: 'text', text: 'Approve the rest.' },
    ], { keepDraft: true });
    expect(comment.value).toBe('');
  });

  it('only accepts a requested quote from the artifact frame and never sends on its behalf', async () => {
    const prompt = vi.fn();
    const revision = { artifactId: 'art-selection', revision: 's1', revisionNumber: 1, title: 'Selectable plan', filename: 'plan.html', size: 10, contentSha256: 'sha', sessionId: 'author', createdAt: 1 };
    useStore.setState({
      conn: 'connected', prompt, listArtifactRevisions: async () => [revision],
      sessions: { author: { id: 'author', name: 'Author' } as SessionView },
    });
    render(<ArtifactPage route={{ sessionId: 'author', artifactId: revision.artifactId, revision: revision.revision }} />);
    const iframe = await screen.findByTitle('Selectable plan') as HTMLIFrameElement;
    const source = iframe.contentWindow!;
    const post = vi.spyOn(source, 'postMessage').mockImplementation(() => {});
    fireEvent.click(screen.getByRole('button', { name: 'Review' }));
    const quote = screen.getByLabelText('Quote or section (optional)') as HTMLTextAreaElement;
    const receive = (source: Window, data: object) =>
      act(() => { window.dispatchEvent(new MessageEvent('message', { source, origin: 'null', data })); });
    receive(source, { type: 'tandem:artifact-selection', id: 1, quote: 'Unsolicited' });
    expect(quote.value).toBe('');
    fireEvent.click(screen.getByRole('button', { name: 'Quote selection' }));
    const request = post.mock.calls[0][0];
    receive(window, { ...request, quote: 'Wrong frame' });
    expect(quote.value).toBe('');
    receive(source, { ...request, quote: 'Selected text' });
    expect(quote.value).toBe('Selected text');
    receive(source, { ...request, quote: 'Replay' });
    expect(quote.value).toBe('Selected text');
    expect(prompt).not.toHaveBeenCalled();
  });

  it('matches a pre-revision link to its revision by content hash', async () => {
    const sha = 'c'.repeat(64);
    useStore.setState({ listArtifactRevisions: vi.fn(async () => [
      { artifactId: sha, revision: 'r2', revisionNumber: 2, title: 'New', filename: 'a.html', size: 1, contentSha256: 'x', sessionId: 's', createdAt: 2 },
      { artifactId: sha, revision: 'r1', revisionNumber: 1, title: 'Old', filename: 'a.html', size: 1, contentSha256: sha, sessionId: 's', createdAt: 1 },
    ]) });
    render(<ArtifactPage route={{ sessionId: 'sess-4', artifactId: sha }} />);
    const picker = await screen.findByRole('combobox', { name: 'Revision' }) as HTMLSelectElement;
    expect(picker.value).toBe('r1');
    expect(vi.mocked(fetch).mock.calls[0][0]).toBe(`/api/agents/sess-4/assets/${sha}`);
  });
});
