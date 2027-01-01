import { useMemo, useState } from 'react';
import type { PlanEvent, TranscriptItem } from './transcriptProjection';

// Task list expansion per session, kept across focus switches (the pane
// remounts the card for each session) for the lifetime of the page.
const taskListExpanded = new Map<string, boolean>();
// A finished task list the user dismissed, per session, keyed by the plan's
// contents so a new or changed plan shows again.
const taskListDismissed = new Map<string, string>();

export function TaskList({ item, sessionId }: { item: Extract<TranscriptItem, { kind: 'plan' }>; sessionId: string }) {
  const [expanded, setExpanded] = useState(() => taskListExpanded.get(sessionId) ?? true);
  const planKey = useMemo(() => JSON.stringify([item.entries, item.phases]), [item.entries, item.phases]);
  const [dismissed, setDismissed] = useState(() => taskListDismissed.get(sessionId));
  const done = item.phases
    ? item.phases.reduce((count, phase) => count + closedTasks(phase), 0)
    : item.entries.filter((entry) => entry.status === 'done').length;
  const total = item.phases
    ? item.phases.reduce((count, phase) => count + phase.tasks.length, 0)
    : item.entries.length;
  if (dismissed === planKey) return null;
  const finished = total > 0 && done === total;
  return (
    <details
      className="task-list card"
      open={expanded}
      onToggle={(event) => {
        const open = event.currentTarget.open;
        taskListExpanded.set(sessionId, open);
        setExpanded(open);
      }}
    >
      <summary className="card-head">
        <span className="task-list-chevron" aria-hidden="true">›</span>
        <span className="title">Task list</span>
        <span className="task-list-progress">{done}/{item.entries.length}</span>
        {finished && (
          <button
            type="button"
            className="task-list-dismiss"
            title="Hide the finished task list"
            aria-label="Hide task list"
            onClick={(event) => {
              event.preventDefault();
              event.stopPropagation();
              taskListDismissed.set(sessionId, planKey);
              setDismissed(planKey);
            }}
          >
            ×
          </button>
        )}
      </summary>
      {item.phases ? (
        <div className="plan plan-phases">
          {item.phases.map((phase) => (
            <section key={phase.name} aria-label={phase.name}>
              <h3 className="plan-phase-heading">
                {phase.name} <span className="task-list-progress">{closedTasks(phase)}/{phase.tasks.length}</span>
              </h3>
              <ul className="plan-tasks">
                {phase.tasks.map((task) => (
                  <PlanTask key={task.content} label={task.content} status={task.status === 'completed' ? 'done' : task.status} />
                ))}
              </ul>
            </section>
          ))}
        </div>
      ) : (
        <ul className="plan">
          {item.entries.map((entry, index) => <PlanTask key={index} {...entry} />)}
        </ul>
      )}
    </details>
  );
}

function closedTasks(phase: NonNullable<PlanEvent['phases']>[number]) {
  let closed = 0;
  for (const task of phase.tasks) if (task.status === 'completed' || task.status === 'abandoned') closed++;
  return closed;
}

function PlanTask({ label, status }: PlanEvent['entries'][number] | { label: string; status: 'abandoned' }) {
  const [mark, description] = planStatusDisplay[status];
  return (
    <li className={status}>
      <span className="mark" role="img" aria-label={description} title={description}>{mark}</span>
      <span>{label}</span>
    </li>
  );
}

const planStatusDisplay = {
  done: ['✓', 'Completed'],
  in_progress: ['▸', 'In progress'],
  abandoned: ['–', 'Abandoned'],
  pending: ['○', 'Pending'],
};
