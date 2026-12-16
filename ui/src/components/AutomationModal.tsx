import { useMemo, useState } from 'react';
import { useStore } from '../store';
import type { AutomationJob, AutomationRun } from '../wire';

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

// The local paddler a job's wake target names, or ''.
export const jobWakePaddler = (job: AutomationJob): string => {
  const target = wakePaddlerTarget(job);
  return target && !target.host ? target.slug : '';
};

// What a report requesting a wake (or a failed run) does for this job.
function wakeSummary(job: AutomationJob): { text: string; title: string } {
  const target = wakePaddlerTarget(job);
  if (target?.host) return { text: `wakes paddler ${target.slug} on ${target.host}`, title: `Failed runs and wake reports go to ${target.slug}'s inbox on host ${target.host}` };
  if (target) return { text: `wakes paddler ${target.slug}`, title: `Failed runs and wake reports go to ${target.slug}'s inbox` };
  if (!job.defaultAgentProfile) return { text: 'no default wake', title: 'Only a report naming an agent profile wakes anyone' };
  const held = job.wakeSuppression === 'while_active' ? 'while its last wake session is working' : 'while its last wake session is open';
  return { text: `wakes ${job.defaultAgentProfile}`, title: `Spawns a ${job.defaultAgentProfile} session; scheduled runs are skipped ${held}` };
}

// The most recent runs of each job, newest first.
function useRunsByJob(): Map<string, AutomationRun[]> {
  const runs = useStore((s) => s.automationRuns);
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

export function AutomationModal() {
  const setModal = useStore((s) => s.setModal);
  const jobs = useStore((s) => s.automationJobs);
  const loading = useStore((s) => s.automationLoading);
  const error = useStore((s) => s.automationError);
  const refresh = useStore((s) => s.refreshAutomation);
  const runsByJob = useRunsByJob();

  return (
    <div className="modal-scrim" onMouseDown={(event) => event.target === event.currentTarget && setModal('none')}>
      <div className="modal automation-modal" role="dialog" aria-modal="true" aria-labelledby="automation-title" onKeyDown={(event) => event.key === 'Escape' && setModal('none')}>
        <div className="automation-header">
          <div>
            <div className="primary" id="automation-title">Automation</div>
            <div className="sub">Scheduled scripts, what they wake, and their recent runs</div>
          </div>
          <button type="button" className="automation-close" onClick={() => setModal('none')} aria-label="Close automation">×</button>
        </div>
        <div className="rows automation-rows">
          {loading && jobs.length === 0 && <div className="empty">Loading automation…</div>}
          {!loading && !error && jobs.length === 0 && <div className="empty">No scheduled scripts are registered.</div>}
          {jobs.map((job) => <ScriptJobRow key={job.id} job={job} runs={runsByJob.get(job.id) ?? []} />)}
        </div>
        {error && <div className="modal-err">{error}</div>}
        <div className="foot automation-foot">
          <span>{jobs.length} {jobs.length === 1 ? 'job' : 'jobs'}</span>
          <button type="button" disabled={loading} onClick={() => void refresh().catch(() => undefined)}>Refresh</button>
        </div>
      </div>
    </div>
  );
}

// Scheduled scripts as rows, for the orchestration modal's schedules tab.
export function ScriptJobRows({ jobs }: { jobs: AutomationJob[] }) {
  const runsByJob = useRunsByJob();
  return <>{jobs.map((job) => <ScriptJobRow key={job.id} job={job} runs={runsByJob.get(job.id) ?? []} />)}</>;
}

const HEALTH_LABEL: Record<NonNullable<AutomationJob['health']>['state'], string> = {
  ok: 'enabled',
  paused: 'paused',
  broken: 'paused: script failing',
  missing: 'script missing',
  invalid: 'script invalid',
  awaiting_approval: 'awaiting approval',
  drifted: 'out of date',
};

function healthLabel(job: AutomationJob): string {
  if (!job.health) return job.enabled ? 'enabled' : 'paused';
  return HEALTH_LABEL[job.health.state] ?? job.health.state;
}

function healthClass(job: AutomationJob): string {
  const state = job.health?.state ?? (job.enabled ? 'ok' : 'paused');
  if (state === 'ok') return 'enabled';
  if (state === 'paused') return 'paused';
  return 'unhealthy';
}

function ScriptJobRow({ job, runs }: { job: AutomationJob; runs: AutomationRun[] }) {
  const setEnabled = useStore((s) => s.setAutomationEnabled);
  const jobCommand = useStore((s) => s.automationJobCommand);
  const [changing, setChanging] = useState(false);
  const [expanded, setExpanded] = useState(false);
  const [confirmUnregister, setConfirmUnregister] = useState(false);
  const last = runs[0];
  const wake = wakeSummary(job);
  const state = job.health?.state;
  // Re-registering helps only when the script loads but its registration is stale.
  const canSync = state === 'drifted' || state === 'broken';

  const act = async (action: () => Promise<void>) => {
    setChanging(true);
    try {
      await action();
    } catch {
      // The correlated response is rendered through automationError.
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
        <div className="automation-details">
          <span title="@tandem schedule">{job.cron}{job.timezone ? ` (${job.timezone})` : ''}</span>
          {job.nextAt ? <span title={formatTime(job.nextAt)}>next {relativeMs(job.nextAt)}</span> : null}
          <span title={wake.title}>{wake.text}</span>
          {last
            ? <span title={formatTime(lastTimestamp(last))}>last {relativeMs(lastTimestamp(last))}</span>
            : <span>never run</span>}
          {last && <span className={`automation-outcome outcome-${last.outcome}`}>{last.outcome.replaceAll('_', ' ')}</span>}
        </div>
        {expanded && <div className="automation-runs">
          {runs.length === 0 && <div className="automation-run">No recorded runs.</div>}
          {runs.slice(0, RECENT_RUNS).map((run) => <div className="automation-run" key={run.id}>
            <span className={`automation-outcome outcome-${run.outcome}`}>{run.outcome.replaceAll('_', ' ')}</span>
            <span title={formatTime(lastTimestamp(run))}>{relativeMs(lastTimestamp(run))}</span>
            {(run.repeatCount ?? 1) > 1 && <span title={`first ${formatTime(run.startedAt)}`}>×{run.repeatCount} since {relativeMs(run.startedAt)}</span>}
            <span>{run.trigger}</span>
            {run.exitCode !== undefined && run.exitCode !== null && <span>exit {run.exitCode}</span>}
            {(run.error || run.reason) && <span className="automation-run-reason" title={run.error || run.reason}>{run.error || run.reason}</span>}
          </div>)}
        </div>}
      </div>
      <div className="orch-acts">
        <button type="button" className="automation-toggle" aria-expanded={expanded} onClick={() => setExpanded(!expanded)}>{expanded ? 'Hide runs' : 'Runs'}</button>
        {canSync && <button type="button" className="automation-toggle" disabled={changing}
          title="Register again from the script's current frontmatter"
          onClick={() => void act(() => jobCommand('sync_automation_job', job.id))}>Sync from file</button>}
        <button type="button" className="automation-toggle" disabled={changing} onClick={() => void act(() => setEnabled(job.id, !job.enabled))}>
          {changing ? '…' : job.enabled ? 'Pause' : 'Resume'}
        </button>
        {confirmUnregister
          ? <>
            <button type="button" className="automation-toggle danger" disabled={changing}
              onClick={() => void act(() => jobCommand('delete_automation_job', job.id))}>Confirm unregister</button>
            <button type="button" className="automation-toggle" disabled={changing} onClick={() => setConfirmUnregister(false)}>Cancel</button>
          </>
          : <button type="button" className="automation-toggle" disabled={changing}
            title="Remove this schedule. The script file is left alone; past runs stay in history."
            onClick={() => setConfirmUnregister(true)}>Unregister</button>}
      </div>
    </div>
  );
}
