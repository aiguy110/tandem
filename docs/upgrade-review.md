# Release notes and upgrade review

**Status: built.** Order and progress:
[`roadmap.md` § 9](roadmap.md#9-release-notes-and-upgrade-review).

After an upgrade, something of the user's may need a look: their configuration, a shipped
script they customized, or a feature that now works differently. One card then offers an
agent for all of it.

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
| Diverged script | a new version of a shipped script conflicts with the user's changes, and the script is on | No |
| Release notes | notes suggest a review, and the host uses what they affect | No |

- **It comes up at one of two times.** If the restart is held, the card appears before it and
  lists every reason. Otherwise it appears once the new version runs.
- **It covers every version since the one the host had,** because users skip releases.
- **It never starts an agent by itself.** The user starts it from the card, and one session
  handles all the reasons.
- **The agent proposes and the user approves** any change to configuration, scripts or paddlers.
- A review that holds the restart is over when the agent records the configuration version.
  Any other is over when the agent has given its first answer, in its session.
- Dismissing the card settles its release-notes and script reasons for that upgrade. A
  configuration change still holds the restart until its review is complete.

What a host uses:

| Notes affect | The host uses it if |
|---|---|
| configuration | it has a `config.yml` |
| scripts | a script of the user's, or a shipped one they customized, is on or ran lately |
| paddlers | it has a paddler that is not archived |

`$TANDEM_HOME/upgrade-review.json` records what is settled: the newest release whose notes
were covered, the configuration version, and the shipped version of each conflicting script.
So a conflict that the user leaves alone comes up again only when Tandem changes that script
again. Only the new binary has the new notes and scripts, so before a restart the running
daemon asks it with `tandem setup --upgrade-review`. The code is in
[`internal/updater/review.go`](../internal/updater/review.go).

A script update that merges without conflicts needs no agent: the user accepts the diff
([`notification-policy.md`](notification-policy.md#keeping-a-customized-copy-up-to-date)).

Rebasing ACP forks stays separate, because it follows other projects' releases, not Tandem's.
The two may share code for starting an agent from a card.
