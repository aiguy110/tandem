import { useState } from 'react';
import type { ApprovalOption } from '../wire';

interface PermissionTool {
  name: string;
  reason?: string;
}

interface PermissionRequest {
  actor?: string;
  capability?: string;
  repository?: string;
  tools: PermissionTool[];
  notes: string[];
  fallback: string;
}

// ACP permission titles are free-form strings, but Tandem's automation grant
// (internal/automation/service.go ensureGrants) emits this stable shape:
//
//   Allow <script> to use Tandem MCP tools for repository <name>?
//   • <tool> — <reason>        (one line per tool)
//   <note>                     (any other line)
//
// Keep a graceful fallback for every other agent/tool.
export function parsePermissionRequest(title: string): PermissionRequest {
  const [headline, ...lines] = title.split('\n');
  const parsed: PermissionRequest = { tools: [], notes: [], fallback: title };
  const match = headline.match(/^Allow (.+?) to use (.+?) for repository (.+?)\??$/);
  if (!match) return parsed;

  parsed.actor = match[1];
  parsed.capability = match[2];
  parsed.repository = match[3];
  for (const raw of lines) {
    const line = raw.trim();
    if (!line) continue;
    if (line.startsWith('• ')) {
      const [name, ...reason] = line.slice(2).split(' — ');
      parsed.tools.push({ name: name.trim(), reason: reason.join(' — ').trim() || undefined });
    } else {
      parsed.notes.push(line);
    }
  }
  return parsed;
}

// Buttons for an approval's options. Consecutive options sharing a `group`
// are alternatives of one choice (e.g. which directory a paddler-wide grant
// covers): they render as a picker plus one button, below the plain buttons.
export function PermissionActions({ options, onRespond }: { options: ApprovalOption[]; onRespond: (optionId: string) => void }) {
  const runs: ApprovalOption[][] = [];
  for (const option of options) {
    const last = runs[runs.length - 1];
    if (option.group && last?.[0].group === option.group) last.push(option);
    else runs.push([option]);
  }
  return (
    <>
      <div className="acts permission-request-actions">
        {runs.filter((run) => !run[0].group).map(([o]) => (
          <button key={o.optionId} className={/reject|deny|no/i.test(o.name) ? 'btn-deny' : 'btn-approve'} onClick={() => onRespond(o.optionId)}>
            {o.name}
          </button>
        ))}
      </div>
      {runs.filter((run) => run[0].group).map((run) => <GroupedPermissionOption key={run[0].optionId} options={run} onRespond={onRespond} />)}
    </>
  );
}

function GroupedPermissionOption({ options, onRespond }: { options: ApprovalOption[]; onRespond: (optionId: string) => void }) {
  const [choice, setChoice] = useState(options[0].optionId);
  const label = options[0].group;
  return (
    <div className="acts permission-request-group">
      <span>{label}</span>
      <select aria-label={label} value={choice} onChange={(e) => setChoice(e.target.value)}>
        {options.map((o) => <option key={o.optionId} value={o.optionId}>{o.name}</option>)}
      </select>
      <button className="btn-approve" onClick={() => onRespond(choice)}>Allow</button>
    </div>
  );
}

export function PermissionRequestDetails({ title }: { title: string }) {
  const request = parsePermissionRequest(title);

  if (!request.actor) return <div className="permission-request-fallback">{title}</div>;

  return (
    <div className="permission-request-details">
      <div className="permission-request-title">
        <span className="permission-request-icon" aria-hidden="true">⚠</span>
        <span>Allow <code>{request.actor}</code> to use {request.capability}</span>
      </div>
      <div className="permission-request-meta">
        <span><b>Repository</b> {request.repository}</span>
      </div>
      {request.tools.length > 0 && (
        <ul className="permission-request-tools">
          {request.tools.map((tool) => (
            <li key={tool.name} className="permission-request-tool">
              <code>{tool.name}</code>
              {tool.reason && <span>{tool.reason}</span>}
            </li>
          ))}
        </ul>
      )}
      {request.notes.map((note) => (
        <p key={note} className="permission-request-note"><span aria-hidden="true">ⓘ</span> {note}</p>
      ))}
    </div>
  );
}
