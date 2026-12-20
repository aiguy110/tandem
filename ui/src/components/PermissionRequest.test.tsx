import { describe, expect, it, vi } from 'vitest';
import { fireEvent, render, screen } from '@testing-library/react';
import { PermissionActions, parsePermissionRequest } from './PermissionRequest';

describe('PermissionActions', () => {
  it('renders grouped options as one picker and sends the picked one', () => {
    const respond = vi.fn();
    const group = 'Always allow for paddler scribe under';
    render(<PermissionActions onRespond={respond} options={[
      { optionId: 'once', name: 'Allow once' },
      { optionId: 'deny', name: 'Deny' },
      { optionId: 'p0', name: '/data/notes/sub', group },
      { optionId: 'p1', name: '/data/notes', group },
      { optionId: 'p2', name: '/data', group },
    ]} />);
    expect(screen.queryByRole('button', { name: '/data/notes' })).toBeNull();
    const picker = screen.getByRole('combobox', { name: group }) as HTMLSelectElement;
    expect(picker.value).toBe('p0');
    fireEvent.change(picker, { target: { value: 'p1' } });
    fireEvent.click(screen.getByRole('button', { name: 'Allow' }));
    expect(respond).toHaveBeenCalledWith('p1');
    fireEvent.click(screen.getByRole('button', { name: 'Deny' }));
    expect(respond).toHaveBeenLastCalledWith('deny');
  });
});

describe('parsePermissionRequest', () => {
  it('splits an automation grant into tools and notes', () => {
    const request = parsePermissionRequest([
      'Allow .tandem/scripts/generalist-roster.ts to use Tandem MCP tools for repository home-base?',
      '• tandem-messages.messages_directory — List every paddler on this host — with its card.',
      '• tandem-paddlers.collection_query',
      'The grant covers every script in home-base, in all of its checkouts and worktrees, including scheduled runs.',
      "Scripts are trusted programs with the Tandem process's normal host access; this grant controls only brokered MCP calls.",
    ].join('\n'));

    expect(request).toMatchObject({
      actor: '.tandem/scripts/generalist-roster.ts',
      capability: 'Tandem MCP tools',
      repository: 'home-base',
      tools: [
        { name: 'tandem-messages.messages_directory', reason: 'List every paddler on this host — with its card.' },
        { name: 'tandem-paddlers.collection_query' },
      ],
    });
    expect(request.notes).toHaveLength(2);
    expect(request.notes[0]).toContain('all of its checkouts and worktrees');
  });

  it('keeps unfamiliar permission titles as a fallback', () => {
    expect(parsePermissionRequest('Run deploy command')).toEqual({ fallback: 'Run deploy command', tools: [], notes: [] });
  });
});
