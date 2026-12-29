import { useEffect } from 'react';
import { clearRoute, useLocationHash } from './artifacts';
import { splitSessionId } from './messaging';
import { parseSessionRoute } from './sessionLinks';
import { useStore } from './store';

// How long an unlisted session may still turn up: the list can be stale after
// the page slept, and other hosts reconnect after this one starts.
export const SESSION_LINK_WAIT_MS = 4000;

/** Follows a `#/session/<id>` link, then drops it from the address bar, so a
 * reload stays on whatever the user has focused since. */
export function useSessionRoute(): void {
  const id = parseSessionRoute(useLocationHash());
  const listed = useStore((s) => !!id && !!s.sessions[id]);
  const ready = useStore((s) => s.conn === 'connected' && s.agentsListed);
  useEffect(() => {
    if (!id) return;
    const state = useStore.getState();
    if (listed) {
      clearRoute();
      if (state.modal !== 'none') state.setModal('none');
      state.focus(id);
      state.revealInRail(id);
      return;
    }
    if (!ready) return;
    state.showToast('Looking for that session…');
    state.refreshAgents();
    const timer = window.setTimeout(() => {
      clearRoute();
      state.showToast('That session isn’t open. If it was closed, you can resume it here.');
      state.openResume(splitSessionId(id).sessionId);
    }, SESSION_LINK_WAIT_MS);
    return () => window.clearTimeout(timer);
  }, [id, listed, ready]);
}
