import { useEffect, useLayoutEffect, useRef, useState, type ReactNode } from 'react';
import { createPortal } from 'react-dom';
import { TURN_BINS, turnPlacement, turnTriage } from '../attentionLayout';
import { useStore } from '../store';
import type { AttentionItem, AttentionUpdate } from '../wire';

export interface MenuTarget {
  item: AttentionItem;
  x: number;
  y: number;
}

const MINUTE = 60_000;
const LONG_PRESS_MS = 550;

function tomorrowMorning(): number {
  const at = new Date();
  at.setDate(at.getDate() + 1);
  at.setHours(9, 0, 0, 0);
  return at.getTime();
}

const REMINDERS: { label: string; until: () => number }[] = [
  { label: '15 min', until: () => Date.now() + 15 * MINUTE },
  { label: '1 hour', until: () => Date.now() + 60 * MINUTE },
  { label: '3 hours', until: () => Date.now() + 180 * MINUTE },
  { label: 'Tomorrow 9:00', until: tomorrowMorning },
];

// Opens the card menu on right-click or a touch long-press. Browsers deliver
// `contextmenu` unreliably for touch, so the long press is recognized here.
export function AttentionMenuTrigger({ item, open, children }: { item: AttentionItem; open: (target: MenuTarget) => void; children: ReactNode }) {
  const press = useRef<{ x: number; y: number; timer: number } | null>(null);
  const opened = useRef(false);
  const cancel = () => {
    if (press.current) window.clearTimeout(press.current.timer);
    press.current = null;
  };
  useEffect(() => cancel, []);
  return (
    <div
      onContextMenu={(event) => {
        event.preventDefault();
        cancel();
        // Some browsers also send this for the long press handled below.
        if (!opened.current) open({ item, x: event.clientX, y: event.clientY });
      }}
      onPointerDown={(event) => {
        cancel();
        opened.current = false;
        if (event.pointerType !== 'touch') return;
        const { clientX: x, clientY: y } = event;
        press.current = { x, y, timer: window.setTimeout(() => {
          press.current = null;
          opened.current = true;
          open({ item, x, y });
        }, LONG_PRESS_MS) };
      }}
      onPointerMove={(event) => {
        if (press.current && Math.hypot(event.clientX - press.current.x, event.clientY - press.current.y) > 12) cancel();
      }}
      onPointerUp={cancel}
      onPointerCancel={cancel}
      onClickCapture={(event) => {
        // The tap that ends a long press must not also open the session.
        if (!opened.current) return;
        opened.current = false;
        event.stopPropagation();
        event.preventDefault();
      }}
    >
      {children}
    </div>
  );
}

export function AttentionMenu({ target, onClose, onMoved }: { target: MenuTarget; onClose: () => void; onMoved: () => void }) {
  const update = useStore((s) => s.updateAttention);
  const [view, setView] = useState<'main' | 'wrong'>('main');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [position, setPosition] = useState({ left: target.x, top: target.y });
  const menu = useRef<HTMLDivElement>(null);
  const { item } = target;

  // Stay at the pointer, moved only as far as the window's edge requires.
  useLayoutEffect(() => {
    // offsetWidth/Height ignore the opening animation's scale.
    const box = menu.current;
    if (!box) return;
    setPosition({
      left: Math.max(8, Math.min(target.x, window.innerWidth - box.offsetWidth - 8)),
      top: Math.max(8, Math.min(target.y, window.innerHeight - box.offsetHeight - 8)),
    });
  }, [target, view, error]);
  useEffect(() => {
    const onPointerDown = (event: PointerEvent) => {
      if (!menu.current?.contains(event.target as Node)) onClose();
    };
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key !== 'Escape') return;
      event.stopPropagation();
      onClose();
    };
    window.addEventListener('pointerdown', onPointerDown);
    window.addEventListener('keydown', onKeyDown, true);
    return () => {
      window.removeEventListener('pointerdown', onPointerDown);
      window.removeEventListener('keydown', onKeyDown, true);
    };
  }, [onClose]);

  const send = async (change: AttentionUpdate) => {
    setBusy(true);
    setError('');
    const result = await update(item.id, change);
    if (result.error) {
      setError(result.error);
      setBusy(false);
      return;
    }
    if (change.action === 'correct') onMoved();
    onClose();
  };

  return createPortal(
    <div ref={menu} className="session-context-menu attention-menu" style={position} role="menu" aria-label={`Actions for ${item.title}`}
      onContextMenu={(event) => event.preventDefault()}>
      <fieldset disabled={busy}>
        {view === 'main' ? (
          <>
            <button type="button" role="menuitem" title={item.blocking ? 'Hide this card. The request itself keeps waiting for your answer.' : undefined}
              onClick={() => void send({ action: 'dismiss' })}>Dismiss</button>
            <div className="attention-menu-label">Remind again</div>
            <div className="attention-menu-row">
              {REMINDERS.map(({ label, until }) => (
                <button key={label} type="button" role="menuitem" aria-label={`Remind again: ${label}`}
                  onClick={() => void send({ action: 'remind', until: until() })}>{label}</button>
              ))}
            </div>
            {turnTriage(item) && <button type="button" role="menuitem" onClick={() => setView('wrong')}>Wrong call…</button>}
          </>
        ) : (
          <>
            <div className="attention-menu-label">Move to</div>
            {TURN_BINS.filter((bin) => bin.id !== turnPlacement(item).bin).map((bin) => (
              <button key={bin.id} type="button" role="menuitem" onClick={() => void send({ action: 'correct', bin: bin.id })}>{bin.label}</button>
            ))}
            <div className="attention-menu-label">Rank</div>
            <button type="button" role="menuitem" onClick={() => void send({ action: 'correct', rank: 'higher' })}>Should be higher</button>
            <button type="button" role="menuitem" onClick={() => void send({ action: 'correct', rank: 'lower' })}>Should be lower</button>
          </>
        )}
      </fieldset>
      {error && <div className="attention-menu-error" role="alert">{error}</div>}
    </div>,
    document.body,
  );
}
