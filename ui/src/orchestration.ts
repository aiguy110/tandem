// Plain-language rendering of triggers, timers, and standing intents
// (docs/orchestration.md, "Step 3 design").

import type { OrchEventKind, OrchMatch, TriggerAction, TriggerSpec } from './wire';

const KIND_LABEL: Record<OrchEventKind, string> = {
  session_idle: 'a session goes idle',
  session_requires_action: 'a session needs input',
  turn_ended: 'a turn ends',
  message_received: 'a message arrives',
  script_reported: 'a script reports',
  timer_fired: 'a timer fires',
  collection_changed: 'a collection document changes',
  proposal_decided: 'a proposal is approved or denied',
  rate_limited: 'a session hits a rate limit',
  attention_raised: 'something needs the user\'s attention',
  attention_resolved: 'something that needed the user\'s attention is settled',
  turn_card_changed: 'a finished turn\'s card is read, replied to, dismissed or replaced',
  automation_job_broken: 'a scheduled script is paused because it keeps failing to load',
  automation_job_drifted: 'a scheduled script\'s frontmatter drifts from its registration',
  automation_job_suppressed: 'a wake session holds a scheduled script for hours',
  automation_job_wake_failed: 'a scheduled script cannot wake its agent',
  automation_job_events_failed: 'a script keeps failing on the events it subscribes to',
  automation_job_update: 'an update of a script that comes with Tandem waits for you',
  source_update_diverged: 'a Tandem update needs its source checkout merged',
};

// The scope a match applies to; an omitted scope defaults to 'own' for an
// paddler owner and 'any' for the user.
export function scopeLabel(scope: string | undefined, owner: string): string {
  const effective = scope || (owner === 'user' ? 'any' : 'own');
  if (effective === 'own') return owner === 'user' ? 'any' : `own: ${owner}`;
  if (effective === 'any') return 'any';
  const colon = effective.indexOf(':');
  if (colon < 0) return effective;
  return `${effective.slice(0, colon)} ${effective.slice(colon + 1)}`;
}

function keywordsLabel(keywords: string[][] | undefined): string {
  const groups = (keywords ?? []).filter((group) => group.length > 0);
  if (!groups.length) return '';
  return ` mentioning ${groups.map((group) => `"${group.join(' ')}"`).join(' or ')}`;
}

export function matchSummary(match: OrchMatch, owner: string): string {
  const kind = KIND_LABEL[match.kind] ?? match.kind;
  const host = match.host ? ` on ${match.host === 'any' ? 'any host' : match.host}` : '';
  return `${kind}${host} (${scopeLabel(match.scope, owner)})${keywordsLabel(match.keywords)}`;
}

export function actionSummary(action: TriggerAction): string {
  switch (action.type) {
    case 'wake_paddler': return `wake ${action.slug}`;
    case 'prompt_session': return `prompt session ${action.sessionId}`;
    case 'run_script': return `run ${action.script}${action.repo ? ` in ${action.repo.split('/').filter(Boolean).pop() ?? action.repo}` : ''}`;
    case 'notify': return `notify "${action.title}"`;
    default: {
      // A newer daemon's action type this UI does not know yet.
      const unknown: { type?: unknown } = action;
      return typeof unknown.type === 'string' ? unknown.type : 'unknown action';
    }
  }
}

// One line: "When <kind> (<scope>) → <action>".
export function triggerSummary(spec: Pick<TriggerSpec, 'match' | 'action'>, owner: string): string {
  return `When ${matchSummary(spec.match, owner)} → ${actionSummary(spec.action)}`;
}

// "in 5m" / "5m ago" / "just now"; '' for a missing or invalid time.
export function relativeFromNow(at: string | undefined, now = Date.now()): string {
  const ms = at ? Date.parse(at) : NaN;
  if (!Number.isFinite(ms)) return '';
  const delta = Math.round((ms - now) / 1000);
  const seconds = Math.abs(delta);
  if (seconds < 60) return 'just now';
  const span = seconds < 3_600 ? `${Math.floor(seconds / 60)}m`
    : seconds < 86_400 ? `${Math.floor(seconds / 3_600)}h`
      : `${Math.floor(seconds / 86_400)}d`;
  return delta > 0 ? `in ${span}` : `${span} ago`;
}

export function absoluteTime(at: string | undefined): string {
  const ms = at ? Date.parse(at) : NaN;
  if (!Number.isFinite(ms)) return '';
  return new Intl.DateTimeFormat(undefined, { dateStyle: 'medium', timeStyle: 'short' }).format(new Date(ms));
}

// The editable part of a trigger, in the order a reviewer reads it.
export function editableSpec(trigger: TriggerSpec): TriggerSpec {
  return {
    name: trigger.name,
    match: trigger.match,
    action: trigger.action,
    ...(trigger.debounceSec !== undefined ? { debounceSec: trigger.debounceSec } : {}),
    ...(trigger.maxPerHour !== undefined ? { maxPerHour: trigger.maxPerHour } : {}),
  };
}

// Parses a reviewer-edited spec, or explains why it is not a trigger spec.
export function parseTriggerSpec(text: string): { spec: TriggerSpec } | { error: string } {
  let value: unknown;
  try {
    value = JSON.parse(text);
  } catch (err) {
    return { error: `Invalid JSON: ${err instanceof Error ? err.message : String(err)}` };
  }
  if (!value || typeof value !== 'object' || Array.isArray(value)) return { error: 'The spec must be a JSON object.' };
  const spec = value as Partial<TriggerSpec>;
  if (typeof spec.name !== 'string' || !spec.name.trim()) return { error: 'The spec needs a name.' };
  if (!spec.match || typeof spec.match !== 'object' || typeof spec.match.kind !== 'string') return { error: 'The spec needs match.kind.' };
  if (!spec.action || typeof spec.action !== 'object' || typeof spec.action.type !== 'string') return { error: 'The spec needs action.type.' };
  return { spec: spec as TriggerSpec };
}
