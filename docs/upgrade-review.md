# Release notes and upgrade review

**Status: agreed 2026-12-31. Release notes are built; the upgrade review is not.** Order and progress:
[`roadmap.md` § 9](roadmap.md#9-release-notes-and-upgrade-review).

After an upgrade, something of the user's may need a look: their configuration, a shipped
script they customized, or a feature that now works differently. Today only a configuration
change offers an agent ([`setup-agent.md`](setup-agent.md)).

## Release notes

Each release has written notes, kept in [`releases/`](releases) and shipped in the binary, so a
host can read them offline with `tandem release-notes`. The GitHub release shows the same text.
They start with v0.127.0, and `AGENTS.md` says how to write them. Beside the text, the notes carry:

- **Review:** `none` (the default) or `suggested`, when an agent should check whether the
  user's setup ought to change.
- **Affects:** what to check, from configuration, scripts and paddlers.

Releases can come several times a day, so `suggested` is for changes that really call for a
look. A card on every release would soon be ignored.

## One review per upgrade

One upgrade raises at most one review card, which lists its reasons:

| Reason | Raised when | Holds the restart |
|---|---|---|
| Configuration change | `settings.configVersion` needs review, as today | Yes |
| Diverged script | a new version of a shipped script conflicts with the user's changes | No |
| Release notes | notes suggest a review, and the host uses what they affect | No |

- **It covers every version since the one the host had,** because users skip releases.
- **It never starts an agent by itself.** The user starts it from the card, and one session
  handles all the reasons.
- **The agent proposes and the user approves** any change to configuration, scripts or paddlers.
- Dismissing the card settles its release-notes and script reasons for that upgrade. A
  configuration change still holds the restart until its review is complete.

A script update that merges without conflicts needs no agent: the user accepts the diff
([`notification-policy.md`](notification-policy.md#keeping-a-customized-copy-up-to-date)).

Rebasing ACP forks stays separate, because it follows other projects' releases, not Tandem's.
The two may share code for starting an agent from a card.
