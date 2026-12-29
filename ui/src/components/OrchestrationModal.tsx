import { useState } from 'react';
import { LOCAL_HOST_ID, useStore } from '../store';
import type { AckResult, OrchestrationTab, OrchestrationView } from '../store';
import type { IntentView, ScheduleView, TimerView, TriggerView } from '../wire';
import { absoluteTime, matchSummary, relativeFromNow, triggerSummary } from '../orchestration';
import { jobWakesPaddler, paddlerRefNode, ScriptJobRows, scriptsByHost } from './ScriptJobs';
import { readableHosts } from '../messaging';
import { hostLabel } from '../paddlers';

const TABS: { id: OrchestrationTab; label: string }[] = [
  { id: 'triggers', label: 'Triggers' },
  { id: 'schedules', label: 'Schedules' },
  { id: 'timers', label: 'Timers' },
  { id: 'intents', label: 'Intents' },
];

// How daemons up to v0.88.3 refuse to list for another host.
const PRE_FEDERATION_ERROR = 'only available on its own host';

// Live states sort first; finished ones stay listed for a week.
const TIMER_ORDER: Record<TimerView['status'], number> = { armed: 0, fired: 1, cancelled: 2 };
const INTENT_ORDER: Record<IntentView['status'], number> = { armed: 0, fired: 0, done: 1, expired: 1, cancelled: 1 };
const TRIGGER_ORDER: Record<TriggerView['status'], number> = { escalated: 0, proposed: 1, active: 2, paused: 3 };

// One host's triggers, schedules, timers, and standing intents (docs/orchestration.md,
// "Step 3 design"), optionally filtered to one of its paddlers.
export function OrchestrationModal() {
  const view = useStore((s) => s.orchestrationView);
  // A notification button may retarget the already-open modal.
  return <OrchestrationLists key={`${view?.tab ?? ''}/${view?.hostId ?? ''}/${view?.paddler ?? ''}`} view={view} />;
}

function OrchestrationLists({ view }: { view: OrchestrationView | null }) {
  const [hostId, setHostId] = useState(view?.hostId ?? LOCAL_HOST_ID);
  const entry = useStore((s) => s.orchestrationByHost[hostId]);
  const orchestration = entry?.lists;
  const loadError = entry?.error;
  const setModal = useStore((s) => s.setModal);
  const openOrchestration = useStore((s) => s.openOrchestration);
  const refreshOrchestration = useStore((s) => s.refreshOrchestration);
  const refreshAutomation = useStore((s) => s.refreshAutomation);
  const automationByHost = useStore((s) => s.automationByHost);
  const hosts = useStore((s) => s.hosts);
  const [tab, setTab] = useState<OrchestrationTab>(view?.tab ?? 'triggers');
  const paddler = view?.paddler;
  // Scripts on hosts other than the paddler's own reach it by node ID.
  const paddlerRef = useStore((s) => (paddler ? s.paddlersByHost[hostId]?.paddlers.find((candidate) => candidate.slug === paddler)?.ref : undefined));
  // The local host is always "local" here, whatever ID its entry carries.
  const hostChoices = readableHosts(hosts).map((host) => ({ id: host.local ? LOCAL_HOST_ID : host.id, label: hostLabel(hosts, host.id) }));
  // A host that went offline stays selected, so its error is not another host's lists.
  if (!hostChoices.some((choice) => choice.id === hostId)) hostChoices.push({ id: hostId, label: hostLabel(hosts, hostId) });
  const refresh = (host: string) => {
    refreshOrchestration(host);
    void refreshAutomation(paddler ? undefined : host).catch(() => undefined);
  };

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
  // One paddler's view lists scripts on any host that wake it; the full view
  // lists the chosen host's, kept when empty so a failed listing shows its error.
  const scriptGroups = scriptsByHost(automationByHost, (job, jobHost) => !paddler || jobWakesPaddler(job, jobHost, paddler, hostId, paddlerNode))
    .filter((group) => (paddler ? group.jobs.length > 0 : group.hostId === hostId));
  const scriptCount = scriptGroups.reduce((sum, group) => sum + group.jobs.length, 0);
  const scriptErrors = scriptGroups.some((group) => automationByHost[group.hostId]?.error);
  const counts: Record<OrchestrationTab, number> = { triggers: triggers.length, schedules: schedules.length + scriptCount, timers: timers.length, intents: intents.length };
  // Scripts are listed separately, so they show even where the rest cannot.
  const loaded = !!orchestration || (tab === 'schedules' && scriptGroups.some((group) => !automationByHost[group.hostId]?.loading));

  return <div className="modal-scrim" onMouseDown={(e) => e.target === e.currentTarget && setModal('none')}>
    <div className="modal adapter-modal paddler-modal orchestration-modal" role="dialog" aria-modal="true" aria-labelledby="orchestration-title" onKeyDown={(e) => { if (e.key === 'Escape') setModal('none'); }}>
      <div className="automation-header">
        <div>
          <div className="primary" id="orchestration-title">Triggers, schedules, timers & intents</div>
          <div className="sub">
            {paddler
              ? <>Filtered to <code>{paddler}</code> on {hostLabel(hosts, hostId)} · <button type="button" className="orch-link" onClick={() => openOrchestration({ tab, hostId })}>Show all</button></>
              : 'What wakes your agents, one host at a time'}
          </div>
        </div>
        <button type="button" className="automation-close" onClick={() => setModal('none')} aria-label="Close triggers, schedules, timers & intents" autoFocus>×</button>
      </div>
      {!paddler && hostChoices.length > 1 && <label className="orch-host">
        Host
        <select value={hostId} onChange={(e) => { setHostId(e.target.value); refresh(e.target.value); }}>
          {hostChoices.map((choice) => <option key={choice.id} value={choice.id}>{choice.label}{choice.id === LOCAL_HOST_ID ? ' (local)' : ''}</option>)}
        </select>
      </label>}
      <div className="paddler-tabs" role="tablist" aria-label="Orchestration">
        {TABS.map((item) => <button key={item.id} type="button" role="tab" aria-selected={tab === item.id} className={tab === item.id ? 'sel' : undefined} onClick={() => setTab(item.id)}>
          {item.label} {orchestration && <span className="orch-count">{counts[item.id]}</span>}
        </button>)}
      </div>
      <div className="rows automation-rows orch-rows">
        {!loaded && !loadError && <div className="empty">Loading…</div>}
        {orchestration && tab === 'triggers' && (triggers.length ? triggers.map((trigger) => <TriggerRow key={trigger.id} trigger={trigger} hostId={hostId} />) : <div className="empty">No triggers. Agents propose them; you approve them.</div>)}
        {loaded && tab === 'schedules' && (schedules.length || scriptCount || scriptErrors
          ? <>
            {schedules.length > 0 && <div className="orch-group">Paddler schedules · paddler.md</div>}
            {schedules.map((schedule) => <ScheduleRow key={`${schedule.paddler}/${schedule.name}`} schedule={schedule} />)}
            {scriptGroups.map((group) => {
              const error = automationByHost[group.hostId]?.error;
              if (group.jobs.length === 0 && !error) return null;
              return <section key={group.hostId} aria-label={`Scheduled scripts on ${hostLabel(hosts, group.hostId)}`}>
                <div className="orch-group">{paddler ? `Scripts that wake ${paddler} · ${hostLabel(hosts, group.hostId)}` : 'Scheduled scripts'}</div>
                {error && <div className="paddlers-error">{error}</div>}
                <ScriptJobRows hostId={group.hostId} jobs={group.jobs} />
              </section>;
            })}
          </>
          : <div className="empty">No schedules. Paddlers declare them under <code>wake.schedules</code> in paddler.md; scripts with an <code>@tandem</code> schedule appear once registered.</div>)}
        {orchestration && tab === 'timers' && (timers.length ? timers.map((timer) => <TimerRow key={timer.id} timer={timer} hostId={hostId} />) : <div className="empty">No timers. Paddlers set them on themselves.</div>)}
        {orchestration && tab === 'intents' && (intents.length ? intents.map((intent) => <IntentRow key={intent.id} intent={intent} hostId={hostId} />) : <div className="empty">No standing intents.</div>)}
      </div>
      {loadError && <div className="modal-err">{loadError.includes(PRE_FEDERATION_ERROR)
        ? `${hostLabel(hosts, hostId)} runs an older Tandem that shows only its scheduled scripts here. Update it to see its triggers, paddler schedules, timers and intents.`
        : loadError}</div>}
      <div className="foot automation-foot">
        <span>{loaded && `${counts[tab]} ${tab}`}</span>
        <button type="button" onClick={() => refresh(hostId)}>Refresh</button>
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

function TriggerRow({ trigger, hostId }: { trigger: TriggerView; hostId: string }) {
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
      {trigger.status === 'proposed' && <button type="button" className="automation-toggle" onClick={() => openTriggerProposal(trigger.id, hostId)}>Review</button>}
      {trigger.status === 'active' && <button type="button" className="automation-toggle" disabled={busy !== null} onClick={() => run('pause', () => act(trigger.id, 'pause', hostId))}>{busy === 'pause' ? '…' : 'Pause'}</button>}
      {(trigger.status === 'paused' || trigger.status === 'escalated') && <button type="button" className="automation-toggle" disabled={busy !== null} onClick={() => run('resume', () => act(trigger.id, 'resume', hostId))}>{busy === 'resume' ? '…' : 'Resume'}</button>}
      {trigger.status !== 'proposed' && !trigger.declared && (confirmDelete
        ? <button type="button" className="automation-toggle danger" disabled={busy !== null} onClick={() => run('delete', () => act(trigger.id, 'delete', hostId))}>{busy === 'delete' ? '…' : 'Confirm delete'}</button>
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

function TimerRow({ timer, hostId }: { timer: TimerView; hostId: string }) {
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
      <button type="button" className="automation-toggle" disabled={busy !== null} onClick={() => run('cancel', () => cancel(timer.id, hostId))}>{busy ? '…' : 'Cancel'}</button>
    </div>}
  </div>;
}

function IntentRow({ intent, hostId }: { intent: IntentView; hostId: string }) {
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
      <button type="button" className="automation-toggle" disabled={busy !== null} onClick={() => run('cancel', () => cancel(intent.id, hostId))}>{busy ? '…' : 'Cancel'}</button>
    </div>}
  </div>;
}
