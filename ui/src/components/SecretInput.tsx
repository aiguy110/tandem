import { useState, type InputHTMLAttributes } from 'react';

// A masked field with an eye button that reveals what was typed. Use it for
// every secret the user enters. Pass aria-label when a <label> wraps it, so the
// button's name does not become part of the field's.
export function SecretInput({ autoComplete = 'off', disabled, ...input }: Omit<InputHTMLAttributes<HTMLInputElement>, 'type' | 'className'>) {
  const [shown, setShown] = useState(false);
  const action = shown ? 'Hide value' : 'Show value';
  return (
    <span className="secret-input">
      <input
        {...input}
        className="secret-input-field"
        type={shown ? 'text' : 'password'}
        // Browsers may remember what a text field held, unlike a password field.
        autoComplete={shown ? 'off' : autoComplete}
        autoCapitalize="none"
        autoCorrect="off"
        spellCheck={false}
        disabled={disabled}
      />
      <button
        type="button"
        className="secret-input-toggle"
        disabled={disabled}
        title={action}
        aria-label={action}
        // Keep focus, and a phone's keyboard, on the field.
        onMouseDown={(e) => e.preventDefault()}
        onClick={() => setShown((was) => !was)}
      >
        <svg viewBox="0 0 24 24" aria-hidden="true">
          <path d="M2 12s3.6-7 10-7 10 7 10 7-3.6 7-10 7S2 12 2 12Z" />
          <circle cx="12" cy="12" r="3" />
          {shown && <path d="M4 20 20 4" />}
        </svg>
      </button>
    </span>
  );
}
