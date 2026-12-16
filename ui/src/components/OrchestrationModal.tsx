import { useState } from 'react';
import { LOCAL_HOST_ID, useStore } from '../store';
import type { AckResult, OrchestrationTab, OrchestrationView } from '../store';
import type { IntentView, ScheduleView, TimerView, TriggerView } from '../wire';
import { absoluteTime, matchSummary, relativeFromNow, triggerSummary } from '../orchestration';
import { jobWakesPaddler, paddlerRefNode, ScriptJobRows, scriptsByHost } from './ScriptJobs';
import { hostLabel } from '../paddlers';

const TABS: { id: OrchestrationTab; label: string }[] = [
  { id: 'triggers', label: 'Triggers' },
  { id: 'schedules', label: 'Schedules' },
  { id: 'timers', label: 'Timers' },
  { id: 'intents', label: 'Intents' },
];

// Live states sort first; finished ones stay listed for a week.
const TIMER_ORDER: Record<TimerView['status'], number> = { armed: 0, fired: 1, cancelled: 2 };
const INTENT_ORDER: Record<IntentView['status'], number> = { armed: 0, fired: 0, done: 1, expired: 1, cancelled: 1 };
const TRIGGER_ORDER: Record<TriggerView['status'], number> = { escalated: 0, proposed: 1, active: 2, paused: 3 };

// Triggers, schedules, timers, and standing intents on this daemon (docs/orchestration.md,
// "Step 3 design"), optionally filtered to one paddler.
export function OrchestrationModal() {
  const view = useStore((s) => s.orchestrationView);
  // A notification button may retarget the already-open modal.
  return <OrchestrationLists key={`${view?.tab ?? ''}/${view?.paddler ?? ''}`} view={view} />;
}

function OrchestrationLists({ view }: { view: OrchestrationView | null }) {
  const orchestration = useStore((s) => s.orchestration);
  const loadError = useStore((s) => s.orchestrationError);
  const setModal = useStore((s) => s.setModal);
  const openOrchestration = useStore((s) => s.openOrchestration);
  const refreshOrchestration = useStore((s) => s.refreshOrchestration);
  const refreshAutomation = useStore((s) => s.refreshAutomation);
  const automationByHost = useStore((s) => s.automationByHost);
  const hosts = useStore((s) => s.hosts);
  const [tab, setTab] = useState<OrchestrationTab>(view?.tab ?? 'triggers');
  const paddler = view?.paddler;
  // The filter names a local paddler; scripts on other hosts reach it by node ID.
  const paddlerRef = useStore((s) => (paddler ? s.paddlersByHost[LOCAL_HOST_ID]?.paddlers.find((entry) => entry.slug === paddler)?.ref : undefined));

  const triggers = (orchestration?.triggers ?? [])
    .filter((trigger) => !paddler || trigger.owner === paddler || (trigger.action.type === 'wake_paddler' && trigger.action.slug === paddler))
    .sort((a, b) => TRIGGER_ORDER[a.status] - TRIGGER_ORDER[b.status] || a.name.localeCompare(b.name));
  const timers = (orchestration?.timers ?? [])
    .filter((timer) => !paddler || timer.paddler === paddler)
    .sort((a, b) => TIMER_ORDER[a.status] - TIMER_ORDER[b.status] || a.fireAt.localeCompare(b.fireAt));
  const intents = (orchestration?.intents ?? [])
    .filter((intent) => !paddler || intent.paddler === paddler)
    .sort((a, b) => INTENT_ORDER[a.status] - INTENT_ORDER[b.status] || b.createdAt.localeCompare(a.createdAt));
  const schedules = (orchestration?.schedules ?? [])
    .filter((schedule) => !paddler || schedule.paddler === paddler)
    .sort((a, b) => a.nextAt.localeCompare(b.nextAt));
  const paddlerNode = paddlerRef ? paddlerRefNode(paddlerRef) : '';
  const scriptGroups = scriptsByHost(automationByHost, (job, hostId) => !paddler || jobWakesPaddler(job, hostId, paddler, LOCAL_HOST_ID, paddlerNode))
    // A filtered view hides hosts with nothing for the paddler; the full view
    // keeps every host so a failed listing still shows its error.
    .filter((group) => !paddler || group.jobs.length > 0);
  const scriptCount = scriptGroups.reduce((sum, group) => sum + group.jobs.length, 0);
  const scriptErrors = scriptGroups.some((group) => automationByHost[group.hostId]?.error);
  const counts: Record<OrchestrationTab, number> = { triggers: triggers.length, schedules: schedules.length + scriptCount, timers: timers.length, intents: intents.length };

  return <div className="modal-scrim" onMouseDown={(e) => e.target === e.currentTarget && setModal('none')}>
    <div className="modal adapter-modal paddler-modal orchestration-modal" role="dialog" aria-modal="true" aria-labelledby="orchestration-title" onKeyDown={(e) => { if (e.key === 'Escape') setModal('none'); }}>
      <div className="automation-header">
        <div>
          <div className="primary" id="orchestration-title">Triggers, schedules, timers & intents</div>
          <div className="sub">
            {paddler
              ? <>Filtered to <code>{paddler}</code> · <button type="button" className="orch-link" onClick={() => openOrchestration({ tab })}>Show all</button></>
              : 'What wakes your agents on this host, plus scheduled scripts on every connected host'}
          </div>
        </div>
        <button type="button" className="automation-close" onClick={() => setModal('none')} aria-label="Close triggers, schedules, timers & intents" autoFocus>×</button>
      </div>
      <div className="paddler-tabs" role="tablist" aria-label="Orchestration">
        {TABS.map((entry) => <button key={entry.id} type="button" role="tab" aria-selected={tab === entry.id} className={tab === entry.id ? 'sel' : undefined} onClick={() => setTab(entry.id)}>
          {entry.label} {orchestration && <span className="orch-count">{counts[entry.id]}</span>}
        </button>)}
      </div>
      <div className="rows automation-rows orch-rows">
        {!orchestration && !loadError && <div className="empty">Loading…</div>}
        {orchestration && tab === 'triggers' && (triggers.length ? triggers.map((trigger) => <TriggerRow key={trigger.id} trigger={trigger} />) : <div className="empty">No triggers. Agents propose them; you approve them.</div>)}
        {orchestration && tab === 'schedules' && (schedules.length || scriptCount || scriptErrors
          ? <>
            {schedules.length > 0 && <div className="orch-group">Paddler schedules · paddler.md</div>}
            {schedules.map((schedule) => <ScheduleRow key={`${schedule.paddler}/${schedule.name}`} schedule={schedule} />)}
            {scriptGroups.map((group) => {
              const entry = automationByHost[group.hostId];
              if (group.jobs.length === 0 && !entry?.error) return null;
              return <section key={group.hostId} aria-label={`Scheduled scripts on ${hostLabel(hosts, group.hostId)}`}>
                <div className="orch-group">{paddler ? `Scripts that wake ${paddler}` : 'Scheduled scripts'} · {hostLabel(hosts, group.hostId)}</div>
                {entry?.error && <div className="paddlers-error">{entry.error}</div>}
                <ScriptJobRows hostId={group.hostId} jobs={group.jobs} />
              </section>;
            })}
          </>
          : <div className="empty">No schedules. Paddlers declare them under <code>wake.schedules</code> in paddler.md; scripts with an <code>@tandem</code> schedule appear once registered.</div>)}
        {orchestration && tab === 'timers' && (timers.length ? timers.map((timer) => <TimerRow key={timer.id} timer={timer} />) : <div className="empty">No timers. Paddlers set them on themselves.</div>)}
        {orchestration && tab === 'intents' && (intents.length ? intents.map((intent) => <IntentRow key={intent.id} intent={intent} />) : <div className="empty">No standing intents.</div>)}
      </div>
      {loadError && <div className="modal-err">{loadError}</div>}
      <div className="foot automation-foot">
        <span>{counts[tab]} {tab}</span>
        <button type="button" onClick={() => { refreshOrchestration(); void refreshAutomation().catch(() => undefined); }}>Refresh</button>
      </div>
    </div>
  </div>;
}

// Runs one row command at a time and keeps its error on the row.
function useRowCommand() {
  const [busy, setBusy] = useState<string | null>(null);
  const [error, setError] = useState('');
  const run = (key: string, work: () => Promise<AckResult>) => {
    setBusy(key);
    setError('');
    void work()
      .then((result) => { if (result.error) setError(result.error); })
      .finally(() => setBusy(null));
  };
  return { busy, error, run };
}

function TriggerRow({ trigger }: { trigger: TriggerView }) {
  const act = useStore((s) => s.actOnTrigger);
  const openTriggerProposal = useStore((s) => s.openTriggerProposal);
  const { busy, error, run } = useRowCommand();
  const [confirmDelete, setConfirmDelete] = useState(false);
  const lastFired = relativeFromNow(trigger.lastFiredAt);
  return <div className={`automation-row orch-row${trigger.status === 'escalated' ? ' orch-escalated' : ''}`}>
    <div className="automation-main">
      <div className="automation-title-line">
        <span className="primary">{trigger.name}</span>
        <span className={`automation-state orch-state-${trigger.status}`}>{trigger.status}</span>
        <span className="orch-owner">{trigger.owner}</span>
        {trigger.declared && <span className="orch-owner" title="Declared in paddler.md; remove it there to delete it">paddler.md</span>}
      </div>
      <div className="orch-summary">{triggerSummary(trigger, trigger.owner)}</div>
      <div className="automation-details">
        <span title="Fires in the last hour / hourly budget">{trigger.firesLastHour}/{trigger.maxPerHour} last hour</span>
        <span title={absoluteTime(trigger.lastFiredAt)}>{lastFired ? `fired ${lastFired}` : 'never fired'}</span>
        {trigger.pendingCount > 0 && <span>{trigger.pendingCount} pending</span>}
      </div>
      {error && <div className="paddlers-error">{error}</div>}
    </div>
    <div className="orch-acts">
      {trigger.status === 'proposed' && <button type="button" className="automation-toggle" onClick={() => openTriggerProposal(trigger.id)}>Review</button>}
      {trigger.status === 'active' && <button type="button" className="automation-toggle" disabled={busy !== null} onClick={() => run('pause', () => act(trigger.id, 'pause'))}>{busy === 'pause' ? '…' : 'Pause'}</button>}
      {(trigger.status === 'paused' || trigger.status === 'escalated') && <button type="button" className="automation-toggle" disabled={busy !== null} onClick={() => run('resume', () => act(trigger.id, 'resume'))}>{busy === 'resume' ? '…' : 'Resume'}</button>}
      {trigger.status !== 'proposed' && !trigger.declared && (confirmDelete
        ? <button type="button" className="automation-toggle danger" disabled={busy !== null} onClick={() => run('delete', () => act(trigger.id, 'delete'))}>{busy === 'delete' ? '…' : 'Confirm delete'}</button>
        : <button type="button" className="automation-toggle" onClick={() => setConfirmDelete(true)}>Delete</button>)}
    </div>
  </div>;
}

// A recurring wake a paddler declares in paddler.md; edited there, not here.
function ScheduleRow({ schedule }: { schedule: ScheduleView }) {
  const lastFired = relativeFromNow(schedule.lastAt);
  return <div className="automation-row orch-row">
    <div className="automation-main">
      <div className="automation-title-line">
        <span className="primary">{schedule.name}</span>
        <span className="orch-owner">{schedule.paddler}</span>
      </div>
      {schedule.note && <div className="orch-summary">{schedule.note}</div>}
      <div className="automation-details">
        <span>{schedule.cron}{schedule.timezone ? ` (${schedule.timezone})` : ''}</span>
        <span title={absoluteTime(schedule.nextAt)}>next {relativeFromNow(schedule.nextAt)}</span>
        <span title={absoluteTime(schedule.lastAt)}>{lastFired ? `fired ${lastFired}` : 'never fired'}</span>
      </div>
    </div>
  </div>;
}

function TimerRow({ timer }: { timer: TimerView }) {
  const cancel = useStore((s) => s.cancelTimer);
  const { busy, error, run } = useRowCommand();
  return <div className="automation-row orch-row">
    <div className="automation-main">
      <div className="automation-title-line">
        <span className="primary">{timer.note || 'Timer'}</span>
        <span className={`automation-state orch-state-${timer.status}`}>{timer.status}</span>
        <span className="orch-owner">{timer.paddler}</span>
      </div>
      <div className="automation-details">
        <span>{timer.status === 'armed' ? 'fires' : 'due'} {relativeFromNow(timer.fireAt)}</span>
        <span>{absoluteTime(timer.fireAt)}</span>
      </div>
      {error && <div className="paddlers-error">{error}</div>}
    </div>
    {timer.status === 'armed' && <div className="orch-acts">
      <button type="button" className="automation-toggle" disabled={busy !== null} onClick={() => run('cancel', () => cancel(timer.id))}>{busy ? '…' : 'Cancel'}</button>
    </div>}
  </div>;
}

function IntentRow({ intent }: { intent: IntentView }) {
  const cancel = useStore((s) => s.cancelIntent);
  const { busy, error, run } = useRowCommand();
  const live = intent.status === 'armed' || intent.status === 'fired';
  return <div className="automation-row orch-row">
    <div className="automation-main">
      <div className="automation-title-line">
        <span className="primary">{intent.description}</span>
        <span className={`automation-state orch-state-${intent.status}`}>{intent.status}</span>
        <span className="orch-owner">{intent.paddler}</span>
      </div>
      <div className="orch-summary">When {matchSummary(intent.match, intent.paddler)} → {intent.action === 'inject' ? 'note for the next prompt' : 'wake'}</div>
      <div className="automation-details">
        <span>{intent.action}</span>
        <span>{intent.fires}/{intent.maxFires} fires</span>
        {intent.lastFiredAt && <span title={absoluteTime(intent.lastFiredAt)}>fired {relativeFromNow(intent.lastFiredAt)}</span>}
        <span title={absoluteTime(intent.expiresAt)}>{live ? 'expires' : 'expiry'} {relativeFromNow(intent.expiresAt)}</span>
      </div>
      {error && <div className="paddlers-error">{error}</div>}
    </div>
    {live && <div className="orch-acts">
      <button type="button" className="automation-toggle" disabled={busy !== null} onClick={() => run('cancel', () => cancel(intent.id))}>{busy ? '…' : 'Cancel'}</button>
    </div>}
  </div>;
}
