// The page around a paddler's dashboard opened from Telegram as a Mini App
// (docs/channels.md, "Dashboards"). internal/dashboardhost serves it, with
// nothing else of Tandem. It signs in with Telegram's signed user identity,
// keeps the session in memory, and shows the pinned dashboard full-screen.

import { ARTIFACT_SANDBOX } from './artifactDocument';
import { attachDashboardBridge, dashboardDocument, type DashboardBridge } from './dashboardBridge';

// The parts of https://core.telegram.org/bots/webapps used here.
export interface TelegramWebApp {
  initData: string;
  ready(): void;
  expand(): void;
  disableVerticalSwipes?(): void;
}

const RETRY_MS = 3_000;

class Refused extends Error {
  constructor(readonly status: number, message: string) { super(message); }
}

export async function runDashboard(root: HTMLElement, slug: string, app: TelegramWebApp | undefined, stop?: AbortSignal): Promise<void> {
  const status = document.createElement('p');
  status.setAttribute('role', 'status');
  let mounted: { have: string; frame: HTMLIFrameElement; bridge: DashboardBridge } | undefined;
  const show = (message: string) => {
    mounted?.bridge.dispose();
    mounted?.frame.remove();
    mounted = undefined;
    status.textContent = message;
    root.append(status);
  };
  show('Loading…');
  if (!app?.initData) {
    show("Open this dashboard with the button in its paddler's Telegram chat.");
    return;
  }
  app.ready();
  app.expand();
  // Scrolling the dashboard up would otherwise close the Mini App.
  app.disableVerticalSwipes?.();

  let session = '';
  let version = 0;
  const call = async (path: string, body: object, signal = stop) => {
    const response = await fetch(`/api/${path}`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', ...(session ? { Authorization: `Bearer ${session}` } : {}) },
      body: JSON.stringify(body),
      signal,
    });
    const out = await response.json();
    if (!response.ok) throw new Refused(response.status, out.error);
    return out;
  };

  const refresh = async () => {
    let view: { artifactId: string; revision: string; title: string; html?: string };
    try {
      view = await call('view', { have: mounted?.have ?? '' });
    } catch (error) {
      if (!(error instanceof Refused) || error.status !== 400) throw error;
      // No pin or no access. Either may change, so keep watching.
      show(error.message);
      return;
    }
    const { artifactId, revision, title, html } = view;
    if (html === undefined) {
      mounted?.bridge.changed();
      return;
    }
    show('');
    status.remove();
    const token = crypto.randomUUID();
    const frame = document.createElement('iframe');
    frame.title = title;
    document.title = title;
    frame.setAttribute('sandbox', ARTIFACT_SANDBOX);
    frame.srcdoc = dashboardDocument(html, token);
    const bridge = attachDashboardBridge(frame, token, {
      current: () => true,
      version: () => version,
      read: async (request, signal) => (await call('read', { ...request, artifactId, revision }, signal)).result,
      write: async (request, signal) => (await call('write', { ...request, artifactId, revision }, signal)).result,
    });
    mounted = { have: `${artifactId}/${revision}`, frame, bridge };
    root.append(frame);
  };

  let stale = true;
  while (!stop?.aborted) {
    try {
      if (!session) {
        const login = await call('login', { slug, initData: app.initData });
        session = login.session;
        version = login.version;
        stale = true;
      }
      if (stale) await refresh();
      stale = false;
      const next = (await call('changes', { version })).version;
      if (next !== version) {
        version = next;
        stale = true;
      }
    } catch (error) {
      if (stop?.aborted) break;
      if (error instanceof Refused && error.status === 401) {
        if (session) {
          // Expired, or the daemon restarted.
          session = '';
          continue;
        }
        show(error.message);
        return;
      }
      if (!mounted) show("Can't reach Tandem. Check that Tailscale is connected. Retrying…");
      await new Promise((resolve) => setTimeout(resolve, RETRY_MS));
    }
  }
  mounted?.bridge.dispose();
}
