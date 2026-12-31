import { useMemo, useState } from 'react';
import { hostSession, LOCAL_HOST_ID, useStore } from '../store';
import type { HostAutomation } from '../store';
import type { AutomationJob, AutomationRun } from '../wire';
import { matchSummary } from '../orchestration';
import { SourceChangeDiff } from './PermissionRequest';

const RECENT_RUNS = 5;

const formatTime = (timestamp?: number): string => {
  if (!timestamp) return '';
  return new Intl.DateTimeFormat(undefined, {
    dateStyle: 'medium',
    timeStyle: 'short',
  }).format(new Date(timestamp));
};

const relativeMs = (timestamp: number, now = Date.now()): string => {
  const delta = Math.round((timestamp - now) / 1000);
  const seconds = Math.abs(delta);
  if (seconds < 60) return delta > 0 ? 'in <1m' : 'just now';
  const span = seconds < 3_600 ? `${Math.floor(seconds / 60)}m`
    : seconds < 86_400 ? `${Math.floor(seconds / 3_600)}h`
      : `${Math.floor(seconds / 86_400)}d`;
  return delta > 0 ? `in ${span}` : `${span} ago`;
};

const lastTimestamp = (run: AutomationRun): number => run.completedAt ?? run.startedAt;

// The repository a job belongs to, from its git-dir identity (`/x/repo/.git`).
const repositoryName = (repositoryId: string): string => {
  const parts = repositoryId.replace(/\/+$/, '').split('/');
  if (parts.at(-1) === '.git') parts.pop();
  return parts.at(-1) || repositoryId;
};

const PADDLER_WAKE = 'paddler:';

// The paddler a job's wake target names (paddler:<slug> on this host, or
// paddler:<host>/<slug> on another), or null for a profile session/none.
const wakePaddlerTarget = (job: AutomationJob): { host: string; slug: string } | null => {
  if (!job.defaultAgentProfile.startsWith(PADDLER_WAKE)) return null;
  const rest = job.defaultAgentProfile.slice(PADDLER_WAKE.length);
  const slash = rest.indexOf('/');
  return slash < 0 ? { host: '', slug: rest } : { host: rest.slice(0, slash), slug: rest.slice(slash + 1) };
};

// Whether a job on host jobHost wakes paddler slug living on paddlerHost,
// whose federation node ID is paddlerNode (the host part of its @paddler ref).
export const jobWakesPaddler = (job: AutomationJob, jobHost: string, slug: string, paddlerHost: string, paddlerNode: string): boolean => {
  const target = wakePaddlerTarget(job);
  if (!target || target.slug !== slug) return false;
  return target.host ? target.host === paddlerNode : jobHost === paddlerHost;
};

// The federation node in a paddler ref (`@paddler:<node>/<slug>`), or ''.
export const paddlerRefNode = (ref: string): string => {
  const rest = ref.replace(/^@paddler:/, '');
  const slash = rest.indexOf('/');
  return slash < 0 ? '' : rest.slice(0, slash);
};

// Scheduled scripts on every listed host, local host first, each sorted with
// enabled jobs first and then by next run.
export function scriptsByHost(byHost: Record<string, HostAutomation>, keep: (job: AutomationJob, hostId: string) => boolean = () => true): { hostId: string; jobs: AutomationJob[] }[] {
  return Object.entries(byHost)
    .sort(([a], [b]) => Number(b === LOCAL_HOST_ID) - Number(a === LOCAL_HOST_ID) || a.localeCompare(b))
    .map(([hostId, entry]) => ({
      hostId,
      jobs: entry.jobs.filter((job) => keep(job, hostId))
        .sort((a, b) => Number(b.enabled) - Number(a.enabled) || (a.nextAt ?? 0) - (b.nextAt ?? 0)),
    }));
}

// What a report requesting a wake (or a failed run) does for this job.
function wakeSummary(job: AutomationJob): { text: string; title: string } {
  const target = wakePaddlerTarget(job);
  if (target?.host) return { text: `wakes paddler ${target.slug} on ${target.host}`, title: `Failed runs and wake reports go to ${target.slug}'s inbox on host ${target.host}` };
  if (target) return { text: `wakes paddler ${target.slug}`, title: `Failed runs and wake reports go to ${target.slug}'s inbox` };
  if (!job.defaultAgentProfile) return { text: 'no default wake', title: 'Only a report naming an agent profile wakes anyone' };
  const held = job.wakeSuppression === 'while_active' ? 'while its last wake session is working' : 'while its last wake session is open';
  return { text: `wakes ${job.defaultAgentProfile}`, title: `Spawns a ${job.defaultAgentProfile} session; scheduled runs are skipped ${held}` };
}

// The events that run a job, one summary each. "Own" events are those of the
// paddler it wakes on this host.
function subscriptionSummaries(job: AutomationJob): string[] {
  const target = wakePaddlerTarget(job);
  const owner = target && !target.host ? target.slug : 'user';
  return (job.events ?? []).map((match) => matchSummary(match, owner));
}

const eventCount = (n: number): string => `${n} event${n === 1 ? '' : 's'}`;

const NO_RUNS: AutomationRun[] = [];

// The most recent runs of each of a host's jobs, newest first.
function useRunsByJob(hostId: string): Map<string, AutomationRun[]> {
  const runs = useStore((s) => s.automationByHost[hostId]?.runs ?? NO_RUNS);
  return useMemo(() => {
    const byJob = new Map<string, AutomationRun[]>();
    for (const run of runs) {
      if (!run.jobId) continue;
      const list = byJob.get(run.jobId) ?? [];
      list.push(run);
      byJob.set(run.jobId, list);
    }
    for (const list of byJob.values()) list.sort((a, b) => lastTimestamp(b) - lastTimestamp(a));
    return byJob;
  }, [runs]);
}

// One host's scheduled scripts as rows; commands go to that host.
export function ScriptJobRows({ hostId, jobs }: { hostId: string; jobs: AutomationJob[] }) {
  const runsByJob = useRunsByJob(hostId);
  return <>{jobs.map((job) => <ScriptJobRow key={job.id} hostId={hostId} job={job} runs={runsByJob.get(job.id) ?? NO_RUNS} />)}</>;
}

const HEALTH_LABEL: Record<NonNullable<AutomationJob['health']>['state'], string> = {
  ok: 'enabled',
  paused: 'paused',
  off: 'off',
  broken: 'paused: script failing',
  missing: 'script missing',
  invalid: 'script invalid',
  awaiting_approval: 'awaiting approval',
  drifted: 'out of date',
  source_changed: 'change to review',
};

function healthLabel(job: AutomationJob): string {
  if (!job.health) return job.enabled ? 'enabled' : 'paused';
  return HEALTH_LABEL[job.health.state] ?? job.health.state;
}

function healthClass(job: AutomationJob): string {
  const state = job.health?.state ?? (job.enabled ? 'ok' : 'paused');
  if (state === 'ok') return 'enabled';
  if (state === 'paused' || state === 'off') return 'paused';
  return 'unhealthy';
}

const OUTCOME_LABEL: Record<string, string> = {
  running: 'running',
  succeeded_quiet: 'quiet',
  succeeded_wake_requested: 'woke agent',
  failed: 'failed',
  runner_failed: 'runner failed',
  skipped_concurrency: 'skipped: still running',
  skipped_agent_active: 'skipped: wake session open',
  awaiting_approval: 'awaiting approval',
};

const outcomeLabel = (outcome: string): string => OUTCOME_LABEL[outcome] ?? outcome.replaceAll('_', ' ');

const TRIGGER_LABEL: Record<string, string> = { scheduled: 'scheduled', manual: 'run now', event: 'events' };

// The rail session for a session ID the job's host named, if it is on the rail.
function useHostSession(hostId: string, sessionId?: string) {
  return useStore((s) => (sessionId ? hostSession(s.sessions, hostId, sessionId) : undefined));
}

function openSession(id: string) {
  const store = useStore.getState();
  store.focus(id);
  store.setPane('chat');
  store.revealInRail(id);
}

// The open wake session holding back a job's scheduled runs.
function WakeHoldLine({ hostId, job, hold, act, changing }: {
  hostId: string;
  job: AutomationJob;
  hold: NonNullable<AutomationJob['wakeHold']>;
  act: (action: () => Promise<void>) => Promise<void>;
  changing: boolean;
}) {
  const session = useHostSession(hostId, hold.sessionId);
  const closeAgent = useStore((s) => s.closeAgent);
  const refresh = useStore((s) => s.refreshAutomation);
  const name = session?.name || hold.sessionId;
  const until = job.wakeSuppression === 'while_active' ? 'while it works' : 'until it closes';
  return (
    <div className="automation-hold" title={`Woken ${formatTime(hold.since)}; scheduled runs resume by ${formatTime(hold.until)} at the latest`}>
      <span>Scheduled runs held {until}: wake session <strong>{name}</strong> (at most until {formatTime(hold.until)})</span>
      {session && <button type="button" className="orch-link" onClick={() => openSession(session.id)}>Open</button>}
      {session && <button type="button" className="orch-link" disabled={changing}
        onClick={() => void act(async () => {
          const result = await closeAgent(session.id);
          if (result.error) throw new Error(result.error);
          await refresh(hostId);
        })}>Close wake session</button>}
    </div>
  );
}

function RunDetail({ hostId, run }: { hostId: string; run: AutomationRun }) {
  const session = useHostSession(hostId, run.wakeup?.sessionId);
  const report = run.report === undefined || run.report === null ? '' : JSON.stringify(run.report, null, 2);
  return (
    <div className="automation-run-detail">
      <div className="automation-run-facts">
        <span>started {formatTime(run.startedAt)}</span>
        {run.completedAt ? <span>finished {formatTime(run.completedAt)}</span> : null}
        {run.scheduledAt ? <span>scheduled for {formatTime(run.scheduledAt)}</span> : null}
        {run.sourceHash && <span title={run.sourceHash}>source {run.sourceHash.slice(0, 12)}</span>}
      </div>
      {run.wakeup && <div className="automation-run-facts">
        <span>{run.wakeup.status === 'failed' ? `could not wake ${run.wakeup.agentProfile}` : `woke ${run.wakeup.agentProfile} (${run.wakeup.status})`}</span>
        {session && <button type="button" className="orch-link" onClick={() => openSession(session.id)}>Open session</button>}
      </div>}
      {run.error && <div className="automation-run-section"><div className="automation-run-label">Error</div><pre>{run.error}</pre></div>}
      {report && <div className="automation-run-section"><div className="automation-run-label">Report</div><pre>{report}</pre></div>}
      {run.stdout && <div className="automation-run-section"><div className="automation-run-label">stdout</div><pre>{run.stdout}</pre></div>}
      {run.stderr && <div className="automation-run-section"><div className="automation-run-label">stderr</div><pre>{run.stderr}</pre></div>}
      {!run.error && !report && !run.stdout && !run.stderr && <div className="automation-run-facts">No output recorded.</div>}
    </div>
  );
}

function ScriptJobRow({ hostId, job, runs }: { hostId: string; job: AutomationJob; runs: AutomationRun[] }) {
  const setEnabled = useStore((s) => s.setAutomationEnabled);
  const jobCommand = useStore((s) => s.automationJobCommand);
  const [changing, setChanging] = useState(false);
  const [expanded, setExpanded] = useState(false);
  const [openRun, setOpenRun] = useState('');
  const [confirmUnregister, setConfirmUnregister] = useState(false);
  const [error, setError] = useState('');
  const last = runs[0];
  const wake = wakeSummary(job);
  const subscriptions = subscriptionSummaries(job);
  const state = job.health?.state;
  // Re-registering helps only when the script loads but its registration is stale.
  // A source change is applied by reviewing it instead.
  const review = job.health?.review;
  // A script that came with Tandem and was never turned on.
  const off = !job.enabled && job.pausedBy === 'setup';
  const canSync = !review && (state === 'drifted' || state === 'broken');
  // The change as it was when opened, so what is approved is what is shown.
  const [reviewing, setReviewing] = useState<typeof review>();

  const act = async (action: () => Promise<void>) => {
    setChanging(true);
    setError('');
    try {
      await action();
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setChanging(false);
      setConfirmUnregister(false);
    }
  };

  return (
    <div className="automation-row orch-row">
      <div className="automation-main">
        <div className="automation-title-line">
          <span className="primary">{job.name || job.scriptPath.split('/').pop()}</span>
          <span className={`automation-state ${healthClass(job)}`} title={job.health?.detail}>{healthLabel(job)}</span>
          <span className="orch-owner" title={job.repositoryId}>{repositoryName(job.repositoryId)}</span>
        </div>
        <div className="automation-path" title={job.scriptPath}>{job.scriptPath}</div>
        {job.health && job.health.state !== 'ok' && job.health.detail && (
          <div className="automation-health-detail" title={job.health.detail}>{job.health.detail}</div>
        )}
        {!job.enabled && job.pausedBy && job.pausedBy !== 'setup' && <div className="automation-paused-by" title={job.pausedReason}>
          Paused by {job.pausedBy === 'scheduler' ? 'the scheduler' : 'you'}
          {job.pausedAt ? <span title={formatTime(job.pausedAt)}> {relativeMs(job.pausedAt)}</span> : null}
          {job.pausedBy === 'scheduler' && job.pausedReason && !job.health?.detail ? `: ${job.pausedReason}` : null}
        </div>}
        {job.wakeHold && <WakeHoldLine hostId={hostId} job={job} hold={job.wakeHold} act={act} changing={changing} />}
        <div className="automation-details">
          {job.cron && <span title="@tandem schedule">{job.cron}{job.timezone ? ` (${job.timezone})` : ''}</span>}
          {subscriptions.length > 0 && <span title={`@tandem events: runs when\n${subscriptions.join('\n')}`}>
            {subscriptions.length === 1 ? `when ${subscriptions[0]}` : `on ${subscriptions.length} kinds of event`}
          </span>}
          {job.pendingEvents ? <span title="Waiting to be delivered to the script, or to be tried again">{eventCount(job.pendingEvents)} waiting</span> : null}
          {job.failedEvents ? <span className="automation-outcome outcome-failed" title="The script failed on these repeatedly. Fix it, then choose Run now to deliver them again.">{eventCount(job.failedEvents)} failed</span> : null}
          {job.nextAt ? <span title={formatTime(job.nextAt)}>next {relativeMs(job.nextAt)}</span> : null}
          <span title={wake.title}>{wake.text}</span>
          {last
            ? <span title={formatTime(lastTimestamp(last))}>last {relativeMs(lastTimestamp(last))}</span>
            : <span>never run</span>}
          {last && <span className={`automation-outcome outcome-${last.outcome}`}>{outcomeLabel(last.outcome)}</span>}
        </div>
        {reviewing && <div className="automation-review">
          <SourceChangeDiff change={reviewing} />
          {!!reviewing.events?.length && <div>It will run when:
            <ul>{reviewing.events.map((event) => <li key={event}>{event}</li>)}</ul>
          </div>}
          {!!reviewing.tools?.length && <div>It needs these Tandem tools, which every script in {repositoryName(job.repositoryId)} may then use:
            <ul>{reviewing.tools.map((tool) => <li key={tool.name}><code>{tool.name}</code>: {tool.reason}</li>)}</ul>
          </div>}
          <div className="orch-acts">
            <button type="button" className="automation-toggle" disabled={changing}
              title="Run this version from now on, with its schedule and events"
              onClick={() => void act(async () => {
                await jobCommand(hostId, 'sync_automation_job', job.id, reviewing.token);
                setReviewing(undefined);
              })}>{off ? 'Approve and turn on' : 'Approve this version'}</button>
            <button type="button" className="automation-toggle" disabled={changing} onClick={() => setReviewing(undefined)}>Close</button>
          </div>
        </div>}
        {expanded && <div className="automation-runs">
          {runs.length === 0 && <div className="automation-run-facts">No recorded runs.</div>}
          {runs.slice(0, RECENT_RUNS).map((run) => <div key={run.id}>
            <button type="button" className="automation-run" aria-expanded={openRun === run.id}
              onClick={() => setOpenRun(openRun === run.id ? '' : run.id)}>
              <span className={`automation-outcome outcome-${run.outcome}`}>{outcomeLabel(run.outcome)}</span>
              <span title={formatTime(lastTimestamp(run))}>{relativeMs(lastTimestamp(run))}</span>
              {(run.repeatCount ?? 1) > 1 && <span title={`first ${formatTime(run.startedAt)}`}>×{run.repeatCount} since {relativeMs(run.startedAt)}</span>}
              <span>{TRIGGER_LABEL[run.trigger] ?? run.trigger}</span>
              {run.exitCode !== undefined && run.exitCode !== null && <span>exit {run.exitCode}</span>}
              {(run.error || run.reason) && <span className="automation-run-reason" title={run.error || run.reason}>{run.error || run.reason}</span>}
            </button>
            {openRun === run.id && <RunDetail hostId={hostId} run={run} />}
          </div>)}
        </div>}
        {error && <div className="paddlers-error">{error}</div>}
      </div>
      <div className="orch-acts">
        <button type="button" className="automation-toggle" aria-expanded={expanded} onClick={() => setExpanded(!expanded)}>{expanded ? 'Hide runs' : 'Runs'}</button>
        <button type="button" className="automation-toggle" disabled={changing || (off && !!review)}
          title={job.failedEvents && job.enabled
            ? 'Deliver the events it failed on again'
            : 'Run the script once now, outside its schedule. Runs even while paused or held.'}
          onClick={() => void act(async () => {
            await jobCommand(hostId, 'run_automation_job', job.id);
            setExpanded(true);
          })}>Run now</button>
        {review && !reviewing && <button type="button" className="automation-toggle" title="Compare the script file with the version you approved"
          onClick={() => { setError(''); setReviewing(review); }}>{off ? 'Review and turn on' : 'Review change'}</button>}
        {canSync && <button type="button" className="automation-toggle" disabled={changing}
          title="Register again from the script's current frontmatter"
          onClick={() => void act(() => jobCommand(hostId, 'sync_automation_job', job.id))}>Sync from file</button>}
        {!(off && review) && <button type="button" className="automation-toggle" disabled={changing} onClick={() => void act(() => setEnabled(hostId, job.id, !job.enabled))}>
          {changing ? '…' : job.enabled ? 'Pause' : off ? 'Turn on' : 'Resume'}
        </button>}
        {confirmUnregister
          ? <>
            <button type="button" className="automation-toggle danger" disabled={changing}
              onClick={() => void act(() => jobCommand(hostId, 'delete_automation_job', job.id))}>Confirm unregister</button>
            <button type="button" className="automation-toggle" disabled={changing} onClick={() => setConfirmUnregister(false)}>Cancel</button>
          </>
          : <button type="button" className="automation-toggle" disabled={changing}
            title="Remove its schedule and event subscriptions. The script file is left alone; past runs stay in history."
            onClick={() => setConfirmUnregister(true)}>Unregister</button>}
      </div>
    </div>
  );
}
