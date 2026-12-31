---
name: tandem
description: How to work inside Tandem, the self-hosted daemon that runs this coding-agent session. Covers standing paddlers (paddlers_propose, paddler.md frontmatter, the wake block with schedules and triggers, revising a pending proposal, MEMORY.md and the memory tools), timers, standing intents and triggers, scheduled .tandem/scripts automations that poll Jira/GitHub/CI and wake a paddler, sandboxes that confine a paddler's sessions to containers (config.yml `sandboxes`, tandem sandbox shell), agent-to-agent messaging, and asking the user for attention (request_attention). Read it before proposing a paddler, a trigger or a scheduled script, or when a tandem-* MCP tool is involved.
---

# Tandem

Tandem runs this session. A daemon owns all state (transcripts, inboxes, timers,
approvals); the browser UI is a view. Each session works in its own git worktree.
This skill is installed and updated by the Tandem daemon. Do not edit it here:
local edits are overwritten on the next daemon start.

## Ground rules

- **Agents propose, humans approve.** Paddlers, triggers, script grants and
  schedules all go through an approval card. You never approve your own request.
- **Do not wait on approvals.** Proposal tools return at once with a pending id.
  Carry on, or end your turn.
- **Revise; don't ask the user to edit.** If the user wants changes to a pending
  paddler proposal, call `paddlers_propose` again with its `proposalId`.
- **Keep cards short.** Notification titles are at most 80 characters, messages
  at most two sentences. Put detail in your transcript, not in the card.

## MCP servers you may see

| Server | Tools | Use |
|---|---|---|
| `tandem-paddlers` | `paddlers_propose`, `memory_*`, `note_*`, `timer_*`, `intent_*`, `triggers_*` | Standing roles and what wakes them. See [paddlers](references/paddlers.md). |
| `tandem-scripts` | `scripts_run`, `scripts_evaluate`, `scripts_preapprove`, `scripts_unregister` | TypeScript automations under `.tandem/scripts/`. See [automation](references/automation.md). |
| `tandem-messages` | `messages_directory`, `messages_send` (asks are `expectsReply: true`; interim updates on an ask you owe are `progress: true`), `messages_request_link`, `messages_set_card` | Talk to other sessions and paddlers over human-granted links. A message from `@user:<host>/owner` is the user writing from a channel (phone, voice); answer it with `messages_send` to that ref. A paddler can add `file` (a path) to send a linked person a PDF or image on Telegram. |
| `tandem-control` | `request_attention`, `attention_list`, `quota_status`, `browser_request_takeover`, `secret_*` | Ask the human for something or read the host's attention feed. See [attention](references/attention.md). |
| `tandem-artifacts` | `artifact_*` | Publish rendered HTML or a PDF to the user. Call `artifact_docs` first. |
| `tandem-playwright` | `browser_*` | The browser shared with the user. |

Tools that are not offered in this session are not available to you; don't guess
at them.

## Which mechanism?

| You want | Use |
|---|---|
| A role that persists across sessions, with memory | `paddlers_propose` |
| Wake that role at fixed times | `wake.schedules` in its `paddler.md` |
| Wake it when something happens inside Tandem (a script reports, a session ends, a message arrives) | `wake.triggers` in `paddler.md`, or `triggers_propose` later |
| Wake it when something changes outside Tandem (Jira, GitHub, CI, mail) | A scheduled script that polls and reports; see [automation](references/automation.md) |
| Handle every event of a kind with code, no agent turn | A script that subscribes with `events`; see [automation](references/automation.md#running-on-events) |
| Change how notification cards are sorted, summarized or cleared | The policy script that comes with Tandem; see [automation](references/automation.md#changing-how-notifications-behave) |
| A one-off reminder for a paddler | `timer_set` |
| "If X happens, remind me" | `intent_create` |
| The user must come and do something now | `request_attention` |
| See what needs the user, or review recent resolutions on this host | `attention_list` |
| See how much of a subscription's 5-hour or weekly limit is used, before starting more work | `quota_status` |
| Confine a role that reads untrusted input, or whose access must not mix between tasks | `sandbox` in its `paddler.md`; see [sandboxes](references/sandboxes.md) |
| Work tracking, a delegation ledger, broker routing, briefings, working through a roadmap daily | A recipe from the [cookbook](references/cookbook.md) |
