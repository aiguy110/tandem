import { useEffect } from 'react';
import { useStore } from '../store';

const TOAST_MS = 3500;

// A transient confirmation at the bottom of the window.
export function Toast() {
  const toast = useStore((s) => s.toast);
  const dismissToast = useStore((s) => s.dismissToast);
  useEffect(() => {
    if (!toast) return;
    const timer = window.setTimeout(() => dismissToast(toast.id), TOAST_MS);
    return () => window.clearTimeout(timer);
  }, [toast, dismissToast]);
  if (!toast) return null;
  return (
    <div className="toast" role="status" onClick={() => dismissToast(toast.id)}>
      {toast.text}
    </div>
  );
}
