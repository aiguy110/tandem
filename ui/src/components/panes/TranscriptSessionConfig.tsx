import { useEffect, useLayoutEffect, useRef, useState } from 'react';
import { useStore } from '../../store';
import type { SessionView } from '../../store';
import type { ContextMarker } from '../../wire';
import { ModelPicker, cycleSelectOnArrow } from '../ModelPicker';

// Model + Permission Mode pickers (ACP session-modes / session-config-options,
// docs/acp-notes.md). `sessionConfig` is null until the agent reports it (or
// always, for pty agents) — the bar renders nothing in that case rather than an
// empty shell.
export function compactTokens(value: number): string {
  const units = [
    { value: 1_000_000_000, suffix: 'B' },
    { value: 1_000_000, suffix: 'M' },
    { value: 1_000, suffix: 'k' },
  ];
  const unit = units.find((candidate) => value >= candidate.value);
  if (!unit) return Math.round(value).toString();
  const scaled = value / unit.value;
  return `${scaled >= 100 || Number.isInteger(scaled) ? scaled.toFixed(0) : scaled.toFixed(1)}${unit.suffix}`;
}

// Marker kinds with their own tick style and tooltip wording; other kinds get
// the default tick and their reported label (or kind).
const MARKER_KINDS: Record<string, string> = {
  auto_compact: 'Auto-compact',
  compaction_speculation: 'Compaction summary starts',
  soft_breakpoint: 'Soft breakpoint',
  self_compact_min: 'self_compact allowed',
};
// Crossing any of these means the context is due for compaction soon; the
// fill turns amber.
const WARN_MARKER_KINDS: Record<string, true> = { soft_breakpoint: true, compaction_speculation: true, auto_compact: true };

// Marks the fill has passed are drawn in the track colour so they stay visible
// against a fill of their own colour.
function markerClass(marker: ContextMarker, used: number): string {
  const kind = Object.hasOwn(MARKER_KINDS, marker.kind) ? `usage-meter-mark usage-meter-mark-${marker.kind}` : 'usage-meter-mark';
  return marker.tokens <= used ? `${kind} usage-meter-mark-covered` : kind;
}

function markerLabel(marker: ContextMarker): string {
  return marker.label || (Object.hasOwn(MARKER_KINDS, marker.kind) ? MARKER_KINDS[marker.kind] : marker.kind);
}

function UsageMeter({ usage }: { usage: NonNullable<SessionView['usage']> }) {
  const [now, setNow] = useState(Date.now());
  useEffect(() => {
    const timer = window.setInterval(() => setNow(Date.now()), 1_000);
    return () => window.clearInterval(timer);
  }, []);
  const percentage = Math.round((usage.used / usage.size) * 100);
  const fill = Math.max(0, Math.min(100, (usage.used / usage.size) * 100));
  const ageSeconds = Math.max(0, Math.floor((now - usage.updatedAt) / 1_000));
  const relativeTime = ageSeconds < 60
    ? `${ageSeconds}s ago`
    : ageSeconds < 3_600
      ? `${Math.floor(ageSeconds / 60)}m ago`
      : ageSeconds < 86_400
        ? `${Math.floor(ageSeconds / 3_600)}h ago`
        : `${Math.floor(ageSeconds / 86_400)}d ago`;
  const cost = usage.cost ? formatCost(usage.cost) : null;
  const costNote = cost
    ? usage.subscription
      ? ` · ${cost} at API prices, not billed (subscription)`
      : ` · ${cost} spent`
    : usage.subscription
      ? ' · billed by subscription'
      : '';
  const markers = [...usage.markers].sort((a, b) => a.tokens - b.tokens);
  const warn = markers.some((marker) => Object.hasOwn(WARN_MARKER_KINDS, marker.kind) && usage.used >= marker.tokens);
  const title = `${usage.used.toLocaleString()} of ${usage.size.toLocaleString()} tokens · updated ${relativeTime}${costNote}`
    + markers.map((marker) => `\n${compactTokens(marker.tokens)} · ${markerLabel(marker)}`).join('');
  // The label is drawn twice (over the empty and the filled track), so it is
  // built once as nodes. A subscription strikes the amount through: the agent
  // priced the tokens, but nothing is billed per token. One
  // wrapping span keeps the flex label from trimming the separators' spaces.
  const label = (
    <span>
      {compactTokens(usage.used)}/{compactTokens(usage.size)} ({percentage}%)
      {cost && (
        <>
          {' · '}
          <span className={usage.subscription ? 'usage-meter-cost usage-meter-cost-notional' : 'usage-meter-cost'}>{cost}</span>
        </>
      )}
      {' · '}{relativeTime}
    </span>
  );

  // The meter shares the config bar's row at a fixed width; when it would not
  // fit after the last control it wraps and spans its own row. Measured from
  // the preceding control (not the meter's own position) so the full-row width
  // cannot keep it wrapped once space frees up.
  const meterRef = useRef<HTMLDivElement>(null);
  const [ownRow, setOwnRow] = useState(false);
  useLayoutEffect(() => {
    const meter = meterRef.current;
    const bar = meter?.parentElement;
    if (!meter || !bar || typeof ResizeObserver === 'undefined') return;
    const measure = () => {
      const previous = meter.previousElementSibling;
      if (!previous) {
        setOwnRow(true);
        return;
      }
      const style = getComputedStyle(bar);
      const contentRight = bar.getBoundingClientRect().right - parseFloat(style.paddingRight) - parseFloat(style.borderRightWidth);
      const gap = parseFloat(style.columnGap) || 0;
      setOwnRow(previous.getBoundingClientRect().right + gap + USAGE_METER_WIDTH > contentRight);
    };
    const resize = new ResizeObserver(measure);
    const observeBar = () => {
      resize.disconnect();
      resize.observe(bar);
      for (const child of bar.children) if (child !== meter) resize.observe(child);
    };
    const mutation = new MutationObserver(observeBar);
    mutation.observe(bar, { childList: true });
    observeBar();
    return () => {
      mutation.disconnect();
      resize.disconnect();
    };
  }, []);

  return (
    <div
      ref={meterRef}
      className={ownRow ? 'usage-meter usage-meter-own-row' : 'usage-meter'}
      role="meter"
      aria-label="Context window usage"
      aria-valuemin={0}
      aria-valuemax={usage.size}
      aria-valuenow={usage.used}
      title={title}
    >
      <div className={warn ? 'usage-meter-fill usage-meter-fill-warn' : 'usage-meter-fill'} style={{ width: `${fill}%` }} />
      {markers.map((marker, index) => (
        <span
          key={`${marker.kind}-${marker.tokens}-${index}`}
          className={markerClass(marker, usage.used)}
          data-kind={marker.kind}
          style={{ left: `${(marker.tokens / usage.size) * 100}%` }}
        />
      ))}
      <span className="usage-meter-label usage-meter-label-empty">{label}</span>
      <span className="usage-meter-label usage-meter-label-filled" style={{ clipPath: `inset(0 ${100 - fill}% 0 0)` }}>{label}</span>
    </div>
  );
}

// Matches `.usage-meter { width }` in styles.css.
const USAGE_METER_WIDTH = 347;

// ACP names the currency as free text; Intl rejects anything but an ISO 4217 code.
function formatCost(cost: { amount: number; currency: string }): string {
  try {
    return new Intl.NumberFormat(undefined, { style: 'currency', currency: cost.currency, minimumFractionDigits: 2, maximumFractionDigits: 2 }).format(cost.amount);
  } catch {
    return `${cost.amount.toFixed(2)} ${cost.currency}`;
  }
}

export function SessionConfigBar({ sessionId, sessionConfig, usage }: { sessionId: string; sessionConfig: SessionView['sessionConfig']; usage: SessionView['usage'] }) {
  const setMode = useStore((s) => s.setMode);
  const setConfigOption = useStore((s) => s.setConfigOption);
  if (!sessionConfig && !usage) return null;

  const { modes, configOptions } = sessionConfig ?? { modes: null, configOptions: [] };
  // The model selector is a config option with category 'model' (pinned id
  // "model" on the real agent, but category is the spec-sanctioned way to find
  // it). 'thought_level' is the spec's thinking-effort selector. Newer ACP
  // agents expose permission mode as a config option too; prefer that because
  // it is authoritative when the legacy parallel `modes` state is stale.
  const modelOpt = configOptions.find((o) => o.category === 'model' && o.type === 'select');
  const thoughtLevelOpt = configOptions.find((o) => o.category === 'thought_level' && o.type === 'select');
  const permissionOpt = configOptions.find((o) => o.category === 'mode' && o.type === 'select');
  const hasModes = !!modes && modes.availableModes.length > 0;
  if (!permissionOpt && !hasModes && !modelOpt && !thoughtLevelOpt && !usage) return null;

  return (
    <div className="session-config-bar">
      {modelOpt && (
        <label>
          Model
          <ModelPicker value={String(modelOpt.currentValue)} options={modelOpt.options ?? []} onChange={(value) => setConfigOption(sessionId, modelOpt.id, value)} />
        </label>
      )}
      {thoughtLevelOpt && (
        <label>
          Thinking
          <select
            value={String(thoughtLevelOpt.currentValue)}
            onChange={(e) => setConfigOption(sessionId, thoughtLevelOpt.id, e.target.value)}
            onKeyDown={(e) => cycleSelectOnArrow(e, (value) => setConfigOption(sessionId, thoughtLevelOpt.id, value))}
          >
            {(thoughtLevelOpt.options ?? []).map((o) => (
              <option key={o.value} value={o.value}>
                {o.name}
              </option>
            ))}
          </select>
        </label>
      )}
      {permissionOpt ? (
        <label>
          Permission Mode
          <select value={String(permissionOpt.currentValue)} onChange={(e) => setConfigOption(sessionId, permissionOpt.id, e.target.value)}>
            {(permissionOpt.options ?? []).map((o) => (
              <option key={o.value} value={o.value} title={o.description}>
                {o.name}
              </option>
            ))}
          </select>
        </label>
      ) : hasModes && modes ? (
        <label>
          Permission Mode
          <select value={modes.currentModeId} onChange={(e) => setMode(sessionId, e.target.value)}>
            {modes.availableModes.map((m) => (
              <option key={m.id} value={m.id} title={m.description}>
                {m.name}
              </option>
            ))}
          </select>
        </label>
      ) : null}
      {usage && <UsageMeter usage={usage} />}
    </div>
  );
}
