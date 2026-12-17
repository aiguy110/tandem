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
