import { useId, useState, type FormEvent, type ReactNode } from 'react';
import { relativeTime } from '../paddlers';
import { useStore, type AckResult } from '../store';
import type { Elicitation, ElicitationAction, ElicitationContent, ElicitationField, ElicitationResolution } from '../wire';

// A form an MCP server or the agent put to the user (docs/ws-protocol.md,
// elicitation_request). Everything but the asker comes from that party, so it
// is shown as plain text and marked as theirs. The daemon checks answers;
// here only what would stop an answer from being built is checked.


export function elicitationAsker(request: Elicitation): string {
  return request.server || (request.agent ? 'The agent' : 'An MCP server or the agent');
}

// Mirrors Request.ButtonField in internal/elicitation.
function buttonField(request: Elicitation): ElicitationField | undefined {
  const [field, ...rest] = request.fields;
  return !rest.length && field?.required && (field.type === 'choice' || field.type === 'boolean') ? field : undefined;
}

const label = (field: ElicitationField) => field.title || field.name;

const choicesOf = (field: ElicitationField): { value: string | boolean; label: string; description?: string }[] =>
  field.type === 'boolean' ? [{ value: true, label: 'Yes' }, { value: false, label: 'No' }] : field.choices ?? [];

function choiceLabel(field: ElicitationField, value: unknown): string {
  return choicesOf(field).find((choice) => choice.value === value)?.label ?? String(value);
}

// What the asker proposes for a choice. Never preselected: answering by
// habit must not pick something the user did not read.
function suggestion(field: ElicitationField): string {
  if (field.default === undefined || field.default === null || !choicesOf(field).length) return '';
  const values = Array.isArray(field.default) ? field.default : [field.default];
  return values.map((value) => choiceLabel(field, value)).join(', ');
}

function localDateTime(value: string): string {
  const at = new Date(value);
  if (Number.isNaN(at.getTime())) return '';
  return new Date(at.getTime() - at.getTimezoneOffset() * 60_000).toISOString().slice(0, 16);
}

const INPUT_TYPE: Record<string, string | undefined> = { date: 'date', 'date-time': 'datetime-local', email: 'email', uri: 'url' };

type Values = Record<string, unknown>;

function initialValues(request: Elicitation): Values {
  const values: Values = {};
  for (const field of request.fields) {
    if (field.default === undefined || field.default === null) continue;
    if (field.type === 'string') values[field.name] = field.format === 'date-time' ? localDateTime(String(field.default)) : String(field.default);
    if (field.type === 'number' || field.type === 'integer') values[field.name] = String(field.default);
  }
  return values;
}

// Builds the answer, or names what is missing.
function collect(request: Elicitation, values: Values): { content: ElicitationContent } | { error: string } {
  const content: ElicitationContent = {};
  for (const field of request.fields) {
    const value = values[field.name];
    const empty = value === undefined || value === '' || (Array.isArray(value) && !value.length);
    if (empty) {
      const other = field.other ? values[field.other] : undefined;
      if (field.required && field.type !== 'choices' && !(typeof other === 'string' && other.trim())) return { error: `${label(field)} is required` };
      continue;
    }
    if (field.type === 'number' || field.type === 'integer') {
      const number = Number(value);
      if (!Number.isFinite(number)) return { error: `${label(field)} must be a number` };
      content[field.name] = number;
    } else if (field.format === 'date-time') {
      content[field.name] = new Date(value as string).toISOString();
    } else {
      content[field.name] = value as ElicitationContent[string];
    }
  }
  return { content };
}

function Field({ field, value, onChange }: { field: ElicitationField; value: unknown; onChange: (value: unknown) => void }) {
  const id = useId();
  const proposed = suggestion(field);
  const hints = [field.description, proposed && `Suggested: ${proposed}`].filter(Boolean);
  const heading = <>{label(field)}{field.required ? <span className="elicitation-required" title="Required"> *</span> : <span className="elicitation-optional"> optional</span>}</>;
  const hint = hints.map((text) => <div key={text} className="elicitation-hint">{text}</div>);
  const text = typeof value === 'string' ? value : '';

  if (field.type === 'choice' || field.type === 'choices' || field.type === 'boolean') {
    const many = field.type === 'choices';
    const picked = many ? (value as string[] | undefined) ?? [] : [];
    return (
      <fieldset className="elicitation-field">
        <legend>{heading}</legend>
        {hint}
        <div className="elicitation-choices">
          {choicesOf(field).map((choice) => {
            const checked = many ? picked.includes(choice.value as string) : value === choice.value;
            return (
              <label key={String(choice.value)} className="elicitation-choice">
                <input type={many ? 'checkbox' : 'radio'} name={id} checked={checked}
                  onChange={() => onChange(!many ? choice.value : checked ? picked.filter((v) => v !== choice.value) : [...picked, choice.value])}
                  // A radio that is already set raises no change event.
                  onClick={() => { if (!many && checked && !field.required) onChange(undefined); }} />
                <span>{choice.label}{choice.description && <span className="elicitation-hint">{choice.description}</span>}</span>
              </label>
            );
          })}
        </div>
      </fieldset>
    );
  }
  const type = (field.format && INPUT_TYPE[field.format]) || 'text';
  const plain = field.type === 'string' && type === 'text';
  return (
    <div className="elicitation-field">
      <label htmlFor={id}>{heading}</label>
      {hint}
      {plain
        ? <textarea id={id} rows={2} value={text} onChange={(event) => onChange(event.target.value)} />
        : <input id={id} type={type} inputMode={field.type === 'integer' ? 'numeric' : field.type === 'number' ? 'decimal' : undefined}
            value={text} onChange={(event) => onChange(event.target.value)} />}
    </div>
  );
}

// The open form. `who` heads it; clicks inside never reach a surrounding card.
// onAnswer replaces sending the answer, for a caller that follows it.
export function ElicitationCard({ sessionId, reqId, request, who, onAnswer }: { sessionId: string; reqId: string; request: Elicitation; who?: ReactNode; onAnswer?: (action: ElicitationAction, content?: ElicitationContent) => Promise<AckResult> }) {
  const [values, setValues] = useState(() => initialValues(request));
  const [sending, setSending] = useState(false);
  const [error, setError] = useState('');
  const answer = async (action: ElicitationAction, content?: ElicitationContent) => {
    setSending(true);
    setError('');
    const result = await (onAnswer ? onAnswer(action, content) : useStore.getState().respondElicitation(sessionId, reqId, action, content));
    // On success the request resolves and this card unmounts.
    if (result.error) setError(result.error);
    setSending(false);
  };
  const submit = (event: FormEvent) => {
    event.preventDefault();
    const built = collect(request, values);
    if ('error' in built) setError(built.error);
    else void answer('accept', built.content);
  };
  const buttons = buttonField(request);
  const proposed = buttons && suggestion(buttons);
  const refuse = (
    <>
      <button type="button" className="btn-deny" disabled={sending} title="Say no to this request" onClick={() => void answer('decline')}>Decline</button>
      <button type="button" className="btn-focus" disabled={sending} title="Close it without answering" onClick={() => void answer('cancel')}>Dismiss</button>
    </>
  );
  return (
    <div className="elicitation" onClick={(event) => event.stopPropagation()}>
      {who}
      <ElicitationHead request={request} />
      {buttons ? (
        <>
          {buttons.description && <div className="elicitation-hint">{buttons.description}</div>}
          {proposed && <div className="elicitation-hint">Suggested: {proposed}</div>}
          <div className="elicitation-buttons">
            {choicesOf(buttons).map((choice) => (
              <button key={String(choice.value)} type="button" className="btn-approve" disabled={sending}
                onClick={() => void answer('accept', { [buttons.name]: choice.value })}>
                {choice.label}
                {choice.description && <span className="elicitation-hint">{choice.description}</span>}
              </button>
            ))}
          </div>
          <div className="acts">{refuse}</div>
        </>
      ) : (
        <form noValidate onSubmit={submit}>
          {request.fields.map((field) => (
            <Field key={field.name} field={field} value={values[field.name]}
              onChange={(value) => setValues((current) => ({ ...current, [field.name]: value }))} />
          ))}
          <div className="acts">
            <button type="submit" className="btn-approve" disabled={sending}>{sending ? 'Sending…' : request.fields.length ? 'Submit' : 'Accept'}</button>
            {refuse}
          </div>
        </form>
      )}
      {error && <div className="elicitation-error" role="alert">{error}</div>}
    </div>
  );
}

function ElicitationHead({ request }: { request: Elicitation }) {
  const raised = request.raisedAt ? new Date(request.raisedAt) : undefined;
  return (
    <>
      <div className="elicitation-asker">
        <b>{elicitationAsker(request)}</b> asks for your input
        {request.server && <span className="elicitation-tag" title={request.inferred ? 'Guessed from the tool call that was running; the agent did not say which server asks' : undefined}>
          {request.inferred ? 'MCP server, probably' : 'MCP server'}
        </span>}
        {raised && <span className="elicitation-age" title={raised.toLocaleString()}>{relativeTime(raised.toISOString())}</span>}
      </div>
      {request.message && <div className="elicitation-message" tabIndex={0}>{request.message}</div>}
    </>
  );
}

const OUTCOME: Record<ElicitationResolution, string> = {
  answered: 'Answered',
  declined: 'Declined',
  dismissed: 'Dismissed without an answer',
  expired: 'Closed before it was answered',
};

// What stays in the transcript once a form is closed.
export function ElicitationRecord({ request, resolution = 'expired', content, via }: {
  request: Elicitation; resolution?: ElicitationResolution; content?: ElicitationContent; via?: string;
}) {
  const show = (field: ElicitationField, value: unknown) =>
    Array.isArray(value) ? value.map((v) => choiceLabel(field, v)).join(', ') || 'none' : choiceLabel(field, value);
  const answers = request.fields.filter((field) => content?.[field.name] !== undefined);
  return (
    <div className="elicitation elicitation-record">
      <ElicitationHead request={request} />
      <div className="elicitation-outcome">
        {OUTCOME[resolution]}{via && (via === 'telegram' ? ' in Telegram' : ' from another host')}
      </div>
      {answers.length > 0 && (
        <dl>
          {answers.map((field) => (
            <div key={field.name}><dt>{label(field)}</dt><dd>{show(field, content![field.name])}</dd></div>
          ))}
        </dl>
      )}
    </div>
  );
}
