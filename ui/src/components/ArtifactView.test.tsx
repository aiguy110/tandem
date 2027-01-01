import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { useStore } from '../store';
import type { SessionView } from '../store';
import { artifactDocument } from '../artifactDocument';
import { artifactHash, parseArtifactRoute, type ArtifactEvent } from '../artifacts';
import { ArtifactCard, ArtifactPage } from './ArtifactView';

// jsdom has no canvas; the drawing itself is checked in a browser.
vi.mock('./PdfView', () => ({
  PdfPreview: ({ pdf }: { pdf: Blob }) => <span>thumbnail of {pdf.size} bytes</span>,
  PdfDocument: ({ title }: { title: string }) => <div className="pdf-view" role="document" aria-label={title}><span>Pay to the order of Example</span></div>,
}));

const initialState = useStore.getState();
const artifact: ArtifactEvent = { kind: 'artifact', artifactId: 'a'.repeat(64), type: 'html', title: 'Latency report', filename: 'latency.html', mimeType: 'text/html', size: 2048, createdAt: 1 };

function comparisonHistory(artifactId: string, count = 3) {
  const sessionId = 'artifact-reader';
  const revisions = Array.from({ length: count }, (_, i) => {
    const n = count - i;
    return { artifactId, revision: `r${n}`, revisionNumber: n, title: `Plan v${n}`, filename: `plan-v${n}.html`, type: 'html' as const, mimeType: 'text/html', size: 10, contentSha256: `sha${n}`, sessionId: `author${n}`, createdAt: n * 1000 };
  });
  useStore.setState({ listArtifactRevisions: async () => revisions });
  vi.mocked(fetch).mockImplementation(async (url) => new Response(`<h1>Document ${String(url).split('/').at(-1)}</h1>`));
  return (revision: string) => ({ sessionId, artifactId, revision });
}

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

describe('PDF artifacts', () => {
  const pdfBytes = '%PDF-1.7 dummy';
  const servePdf = () => vi.mocked(fetch).mockImplementation(async () => new Response(pdfBytes, { headers: { 'Content-Type': 'application/pdf' } }));

  it('previews a PDF card without a frame and downloads the original bytes', async () => {
    servePdf();
    const blobs: Blob[] = [];
    URL.createObjectURL = (blob: Blob) => { blobs.push(blob); return 'blob:pdf'; };
    URL.revokeObjectURL = () => {};
    vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {});
    const { container } = render(<ArtifactCard sessionId="sess-pdf" artifact={{ ...artifact, artifactId: 'pdf-card', revision: 'p1', type: 'pdf', filename: 'form.pdf', mimeType: 'application/pdf' }} />);
    expect(await screen.findByText(`thumbnail of ${pdfBytes.length} bytes`)).toBeTruthy();
    expect(screen.getByText('PDF')).toBeTruthy();
    expect(container.querySelector('iframe')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Download' }));
    expect(blobs.map((blob) => blob.type)).toEqual(['application/pdf']);
    expect(await blobs[0].text()).toBe(pdfBytes);
  });

  it('opens a PDF whose metadata is not loaded', async () => {
    servePdf();
    const { container } = render(<ArtifactPage route={{ sessionId: 'sess-pdf', artifactId: 'art-unknown' }} />);
    await screen.findByRole('document', { name: 'Artifact' });
    expect(container.querySelector('iframe')).toBeNull();
    expect(screen.getByRole('button', { name: 'Download' }).getAttribute('title')).toBe('Download artifact-art-unkn.pdf');
  });

  it('compares PDF revisions side by side only', async () => {
    const route = comparisonHistory('compare-pdf')('r3');
    servePdf();
    render(<ArtifactPage route={route} />);
    await screen.findByRole('document', { name: 'Plan v3' });
    fireEvent.click(screen.getByRole('button', { name: 'Compare' }));
    expect(await screen.findByRole('document', { name: 'Older · rev 2: Plan v2' })).toBeTruthy();
    expect(await screen.findByRole('document', { name: 'Newer · rev 3: Plan v3' })).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Inline' })).toBeNull();
  });

  it('quotes text selected in the PDF, and only there', async () => {
    const route = comparisonHistory('review-pdf', 1)('r1');
    servePdf();
    render(<ArtifactPage route={route} />);
    const text = await screen.findByText('Pay to the order of Example');
    fireEvent.click(screen.getByRole('button', { name: 'Review' }));
    const quote = screen.getByLabelText('Quote or section (optional)') as HTMLTextAreaElement;
    const button = screen.getByRole('button', { name: 'Quote selection' });
    window.getSelection()!.selectAllChildren(screen.getByText(/^Review ·/));
    fireEvent.click(button);
    expect(quote.value).toBe('');
    expect(screen.getByText('Select text in the document first, or type a reference below.')).toBeTruthy();
    window.getSelection()!.selectAllChildren(text);
    fireEvent.click(button);
    expect(quote.value).toBe('Pay to the order of Example');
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
    const rev = (n: number, revision: string) => ({ artifactId: 'art-1', revision, revisionNumber: n, title: `Plan v${n}`, filename: 'plan.html', type: 'html' as const, mimeType: 'text/html', size: 10, contentSha256: `sha${n}`, sessionId: 'sess-3', sessionName: `s${n}`, createdAt: n * 1000 });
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

  it('opens a side-by-side comparison to the previous revision without changing the route', async () => {
    const route = comparisonHistory('compare-latest')('r3');
    const hash = artifactHash(route.sessionId, route.artifactId, route.revision);
    history.replaceState(null, '', hash);
    const { container } = render(<ArtifactPage route={route} />);

    fireEvent.click(await screen.findByRole('button', { name: 'Compare' }));
    const picker = screen.getByRole('combobox', { name: 'Compare with revision' }) as HTMLSelectElement;
    expect(picker.value).toBe('r2');
    const older = await screen.findByTitle('Older · rev 2: Plan v2');
    const newer = await screen.findByTitle('Newer · rev 3: Plan v3');
    expect([...container.querySelectorAll('iframe')]).toEqual([older, newer]);
    for (const [frame, revision] of [[older, 'r2'], [newer, 'r3']] as const) {
      expect(frame.getAttribute('sandbox')).toBe('allow-scripts');
      expect(frame.getAttribute('srcdoc')).toBe(artifactDocument(`<h1>Document ${revision}</h1>`));
    }
    expect(window.location.hash).toBe(hash);
  });

  it('defaults a non-latest revision to its previous revision and the earliest to its next revision', async () => {
    const route = comparisonHistory('compare-adjacent');
    const { rerender } = render(<ArtifactPage route={route('r2')} />);
    const compare = await screen.findByRole('button', { name: 'Compare' });
    fireEvent.click(compare);
    expect(await screen.findByTitle('Older · rev 1: Plan v1')).toBeTruthy();
    expect(await screen.findByTitle('Newer · rev 2: Plan v2')).toBeTruthy();

    fireEvent.click(compare);
    expect(screen.queryByRole('combobox', { name: 'Compare with revision' })).toBeNull();
    expect(await screen.findByTitle('Plan v2')).toBeTruthy();
    fireEvent.change(screen.getByRole('combobox', { name: 'Revision' }), { target: { value: 'r1' } });
    rerender(<ArtifactPage route={parseArtifactRoute(window.location.hash)!} />);
    fireEvent.click(compare);
    expect((screen.getByRole('combobox', { name: 'Compare with revision' }) as HTMLSelectElement).value).toBe('r2');
    expect(await screen.findByTitle('Older · rev 1: Plan v1')).toBeTruthy();
    expect(await screen.findByTitle('Newer · rev 2: Plan v2')).toBeTruthy();
  });

  it('can change either revision independently without reversing their chronological order', async () => {
    const route = comparisonHistory('compare-any')('r1');
    const hash = artifactHash(route.sessionId, route.artifactId, route.revision);
    history.replaceState(null, '', hash);
    const { container, rerender } = render(<ArtifactPage route={route} />);
    fireEvent.click(await screen.findByRole('button', { name: 'Compare' }));
    const otherPicker = screen.getByRole('combobox', { name: 'Compare with revision' }) as HTMLSelectElement;
    expect(within(otherPicker).queryByRole('option', { name: /rev 1/ })).toBeNull();
    fireEvent.change(otherPicker, { target: { value: 'r3' } });
    expect(window.location.hash).toBe(hash);
    const newest = await screen.findByTitle('Newer · rev 3: Plan v3');
    const oldest = await screen.findByTitle('Older · rev 1: Plan v1');
    expect([...container.querySelectorAll('iframe')]).toEqual([oldest, newest]);

    const primaryPicker = screen.getByRole('combobox', { name: 'Revision' });
    fireEvent.change(primaryPicker, { target: { value: 'r2' } });
    rerender(<ArtifactPage route={parseArtifactRoute(window.location.hash)!} />);
    const older = await screen.findByTitle('Older · rev 2: Plan v2');
    expect([...container.querySelectorAll('iframe')]).toEqual([older, newest]);

    // The other picker follows the old primary when the primary changes to
    // the other revision, so the two pickers still name different documents.
    fireEvent.change(primaryPicker, { target: { value: 'r3' } });
    rerender(<ArtifactPage route={parseArtifactRoute(window.location.hash)!} />);
    expect(otherPicker.value).toBe('r2');
    const newer = await screen.findByTitle('Newer · rev 3: Plan v3');
    const swappedOlder = await screen.findByTitle('Older · rev 2: Plan v2');
    expect([...container.querySelectorAll('iframe')]).toEqual([swappedOlder, newer]);
  });

  it('keeps the available revision visible while the other loads or fails', async () => {
    const route = comparisonHistory('compare-missing')('r2');
    let fail!: (response: Response) => void;
    const pending = new Promise<Response>((resolve) => { fail = resolve; });
    vi.mocked(fetch).mockImplementation(async (url) => String(url).endsWith('/r1') ? pending : new Response('<h1>Still available</h1>'));
    render(<ArtifactPage route={route} />);
    fireEvent.click(await screen.findByRole('button', { name: 'Compare' }));
    const older = within(screen.getByRole('region', { name: 'Older · rev 1' }));
    expect(older.getByRole('status').textContent).toBe('Loading…');
    const newer = await screen.findByTitle('Newer · rev 2: Plan v2');
    await act(async () => { fail(new Response(null, { status: 404 })); });
    expect((await older.findByRole('alert')).textContent).toBe('Artifact not found');
    expect(newer.getAttribute('srcdoc')).toBe(artifactDocument('<h1>Still available</h1>'));

    fireEvent.click(screen.getByRole('button', { name: 'Inline' }));
    expect(screen.queryByTitle('Newer · rev 2: Plan v2')).toBeNull();
    expect(screen.getByRole('alert').textContent).toBe('Older · rev 1: Artifact not found');
    fireEvent.click(screen.getByRole('button', { name: 'Side by side' }));
    expect(screen.getByTitle('Newer · rev 2: Plan v2')).toBeTruthy();
  });

  it('does not offer Compare for a single revision', async () => {
    render(<ArtifactPage route={comparisonHistory('compare-single', 1)('r1')} />);
    await screen.findByRole('combobox', { name: 'Revision' });
    expect(screen.queryByRole('button', { name: 'Compare' })).toBeNull();
  });

  it('suspends review in Compare and restores the draft for the primary revision', async () => {
    const route = comparisonHistory('compare-review')('r2');
    const prompt = vi.fn().mockResolvedValue({ disposition: 'queued' });
    useStore.setState({
      conn: 'connected', prompt,
      sessions: { author2: { id: 'author2', name: 'Primary author' } as SessionView },
    });
    render(<ArtifactPage route={route} />);
    await screen.findByTitle('Plan v2');
    fireEvent.click(screen.getByRole('button', { name: 'Review' }));
    fireEvent.change(screen.getByLabelText('Comment 1'), { target: { value: 'Unsent comment' } });

    const compare = screen.getByRole('button', { name: 'Compare' });
    fireEvent.click(compare);
    await screen.findByTitle('Older · rev 1: Plan v1');
    expect(screen.queryByRole('button', { name: 'Review' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Send feedback' })).toBeNull();
    expect(screen.queryByTitle('Plan v2')).toBeNull();
    expect(screen.getByRole('button', { name: 'Download' }).getAttribute('title')).toBe('Download plan-v2.html');
    expect(prompt).not.toHaveBeenCalled();

    fireEvent.click(compare);
    expect((screen.getByLabelText('Comment 1') as HTMLTextAreaElement).value).toBe('Unsent comment');
    fireEvent.click(screen.getByRole('button', { name: 'Send feedback' }));
    await screen.findByText('Feedback queued.');
    expect(prompt).toHaveBeenCalledWith('author2', [
      { type: 'text', text: 'Review feedback for artifact compare-review, revision r2 (rev 2).' },
      { type: 'text', text: 'Unsent comment' },
    ], { keepDraft: true });
  });

  it('sends a quoted review to the displayed revision’s publisher, not the route session', async () => {
    const prompt = vi.fn().mockResolvedValueOnce({ error: 'Temporarily unavailable' }).mockResolvedValueOnce({ disposition: 'queued' });
    const revision = { artifactId: 'art-review', revision: 'review-r2', revisionNumber: 2, title: 'Proposal', filename: 'proposal.html', type: 'html' as const, mimeType: 'text/html', size: 10, contentSha256: 'sha', sessionId: 'new-author', createdAt: 1 };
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
    const revision = { artifactId: 'art-selection', revision: 's1', revisionNumber: 1, title: 'Selectable plan', filename: 'plan.html', type: 'html' as const, mimeType: 'text/html', size: 10, contentSha256: 'sha', sessionId: 'author', createdAt: 1 };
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
      { artifactId: sha, revision: 'r2', revisionNumber: 2, title: 'New', filename: 'a.html', type: 'html' as const, mimeType: 'text/html', size: 1, contentSha256: 'x', sessionId: 's', createdAt: 2 },
      { artifactId: sha, revision: 'r1', revisionNumber: 1, title: 'Old', filename: 'a.html', type: 'html' as const, mimeType: 'text/html', size: 1, contentSha256: sha, sessionId: 's', createdAt: 1 },
    ]) });
    render(<ArtifactPage route={{ sessionId: 'sess-4', artifactId: sha }} />);
    const picker = await screen.findByRole('combobox', { name: 'Revision' }) as HTMLSelectElement;
    expect(picker.value).toBe('r1');
    expect(vi.mocked(fetch).mock.calls[0][0]).toBe(`/api/agents/sess-4/assets/${sha}`);
  });
});
