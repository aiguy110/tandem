import { describe, expect, it } from 'vitest';
import { parsePermissionRequest } from './PermissionRequest';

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
