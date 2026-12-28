import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { SecretInput } from './SecretInput';

afterEach(cleanup);

it('reveals and hides the value without submitting its form or losing what was typed', () => {
  const submit = vi.fn((event: React.FormEvent) => event.preventDefault());
  render(<form onSubmit={submit}><label>Key<SecretInput aria-label="Key" name="key" autoComplete="new-password" /></label></form>);
  const field = screen.getByLabelText('Key') as HTMLInputElement;
  fireEvent.change(field, { target: { value: 's3cret' } });
  expect(field.type).toBe('password');

  fireEvent.click(screen.getByRole('button', { name: 'Show value' }));
  expect([field.type, field.value, field.autocomplete]).toEqual(['text', 's3cret', 'off']);

  fireEvent.click(screen.getByRole('button', { name: 'Hide value' }));
  expect([field.type, field.value, field.autocomplete]).toEqual(['password', 's3cret', 'new-password']);
  expect(submit).not.toHaveBeenCalled();
});
