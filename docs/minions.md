# Minions

**Status: Iroh inference implemented; minion install and lifecycle still planned.** Order and progress:
[`roadmap.md` § 11](roadmap.md#11-minions).

A minion is a temporary agent on a machine that has no Tandem. One command and four words
start it. It uses the inference of the Tandem host that invited it (its *home*), works for the
session that asked for it, and removes itself when it is done.

## Using it

1. In a session, the user types `@minion find out why this box drops off the network`. A
   dialog asks for the [options](#options) and shows a [phrase](federation.md#invite-phrases)
   of four words. The message waits, like one to an `@ad-hoc-peer`.
2. On the other machine, someone runs the script and types the words when asked:

   ```sh
   curl -fsSL https://raw.githubusercontent.com/aiguy110/tandem/master/scripts/minion.sh | sh
   ```

   A shorter address can come later; nothing else depends on it.
3. The home host shows who wants to join, and the user confirms. The waiting message goes to
   the session, whose agent now has a link to the minion and gives it the task.

The script reads the words from `/dev/tty`, because its stdin is the pipe. Without a terminal
it takes them from `TANDEM_MINION_PHRASE`. They are never a command argument, which other users
of the machine could see.

## Options

Chosen on the home host for each minion. The minion sees them but cannot change them.

| Option | Default | Meaning |
|---|---|---|
| Confirm before it joins | on | Off lets the first machine that uses the phrase join at once, for when the user is about to walk over to it. |
| Accept prompts on the minion | off | On lets whoever is at the minion's terminal prompt and interrupt it, not only watch. |
| Lifetime | 1 day | As for an [invite](federation.md#agent-invites), up to 30 days. |
| Models | the session's model, if offered by the home gateway | The models the minion may use. If the session's model is unavailable, choose from the home gateway's catalog. |

**Without confirmation** the phrase alone gives access to inference, so the dialog says so. The
phrase still works once and for at most an hour, and the home host shows a notification with
the machine's name, user and key, and **Dismiss minion**, as soon as one joins.

**Keys.** The script shows the start of the home's key before it joins and of its own after,
as for [host pairing](federation.md#host-links). Someone who overheard the phrase could pose as
the home, and a false home could run commands on the machine, so comparing keys protects the
machine as well. With confirmation off, the dialog shows the home's key next to the phrase, for
the user to take along.

## On the machine

- **Install.** The script downloads the Tandem binary and a prebuilt omp for the machine's
  architecture and libc, checks their checksums, and puts them in one private directory. It
  changes no shell profile, service or existing omp or Tandem configuration. An existing
  Tandem on the machine is left alone. Linux only, like Tandem.
  Starting with the first release that includes prebuilt omp, the matching Tandem tag has
  `omp_linux_<amd64|arm64>_<glibc|musl>.gz` and a sibling `.gz.sha256` for each variant.
  The checksum is for the gzip file, which decompresses to the executable. The musl build
  needs the system `libstdc++` and `libgcc` packages; neither build needs Bun installed.
- **Run.** `tandem minion` starts a daemon with its own `TANDEM_HOME` in that directory, on a
  free loopback port, and one omp session in the directory where the script was started. It
  connects outward only, over Iroh.
- **Commands run without asking**, with the permissions of whoever ran the script. The script
  says so before asking for the phrase, and adds a warning when that is root.
- **End.** The minion ends when it is dismissed from home, stopped on the machine, or past its
  deadline. It then stops its processes and deletes its directory, its transcript included; what
  the agent found out is in its messages to the session. Files it changed elsewhere stay.
- **Lost connections** don't end it. It keeps running and reconnects until the deadline, also
  when the terminal closes. After a reboot it does not come back, and what is left is the
  directory; `--stay` installs a user service that restarts it until the deadline.

## Watching on the machine

In a terminal, the script opens omp's own interface on the minion's session, so that whoever is
there sees its replies, tool calls and subagents live. omp can already share an ACP session as
a view-only [collab](https://github.com/can1357/oh-my-pi/blob/main/docs/collab.md) room
(`collab.autoStart: view`), and the script joins that room with `omp join`.

- **Relay.** Collab uses `my.omp.sh` by default. Both ends are on this machine, so the minion's
  daemon serves a small relay on loopback instead (`/r/<roomId>`, which passes opaque frames
  between host and guests), and sets `collab.relayUrl` to it.
- **Leaving** the viewer asks whether to stop the minion or leave it running.
- **Prompts on the minion.** omp gives an ACP client sole control of the session, and Tandem
  must stay the one place that queues turns and records them. So when the option is on, our omp
  fork shares a room with control, but hands a guest's prompt or interrupt to Tandem instead of
  running it. Tandem submits it as an ordinary prompt, marked as typed on the minion, and both
  sides see it. The daemon enforces the option, so a changed viewer gains nothing. These prompts
  do not act for the home's owner.
- Without a terminal there is no viewer.

## Access

| Direction | Gets |
|---|---|
| Home to minion | `operate`, as on a [paired host](federation.md#host-links): the session appears in the rail, where the user can watch, prompt and interrupt it. **Dismiss minion** ends it. |
| The session to the minion | An [invite link](agent-messaging.md#invite-links) in both directions. |
| Minion to home | Messages to that one session, and inference. No host list, sessions, files or other commands. |

All of it ends together, at the deadline or when either side ends the minion. The home enforces
that even if the minion is offline or no longer behaves.

## Inference

Provider credentials never leave the home. The minion's omp sends its model calls to its own
daemon, which passes them over the Iroh connection to the home.

- **Transport.** A separate Iroh protocol carries ordinary streamed HTTP. Federation commands
  can't be used: they have one reply each, so [nothing would stream](backlog.md). A call that is
  canceled on the minion is canceled at the provider.
- **Providers.** The home runs omp's `auth-gateway` on loopback. It offers the gateway catalog
  for providers with credentials in the home broker. Session-local model overrides, custom
  `models.yml` entries, and Tandem's `tandem` provider are not offered. Tandem runs a loopback
  broker against the home's omp credential store unless omp already has a broker configured.
- **Limits.** Each minion has a client token for the gateway that covers only its models. The
  home's daemon holds the token and adds it to requests that arrive on that minion's grant, so
  the minion never has one.
- **Upload size.** A model call repeats the whole conversation. The gateway's delta tunnel sends
  only what changed since the previous call, which matters on a relayed connection: a public
  relay carried about 0.4 Mbit/s in our tests.
- **Usage** is recorded at home in [hourly totals](inference.md#iroh-peer-inference), attributed
  to the linked host. Minion omp must use its private agent directory, outside Tandem's regular
  omp history import, so the same usage is not counted from its transcript.

The inference path can already be used with an ordinary
[paired Iroh host](inference.md#iroh-peer-inference). Minion invites will set the model grant
automatically; they are not available yet.

### First-token latency

Measured on 2027-01-01 with two Iroh endpoints on one workstation, omp 19.9.1's gateway,
and a local Anthropic-compatible fixture with a fixed 15 ms delay before emitting text.
The first request carried a 64-turn, 320 KB conversation. Three subsequent turns each
added about 2 KB of text. Times run from request submission to the first text token,
with the Iroh connection already established. The relayed run disabled direct IP
transports and verified that traffic crossed the public US-East Iroh relay.

| Request | Direct | Public relay | Request payload |
|---|---:|---:|---:|
| Full HTTP body | 26 ms | 6.88 s | 320 KB |
| Delta tunnel, first upload | 40 ms | 5.17 s | 241 KB |
| Delta tunnel, next three turns | 21–23 ms | 91–98 ms | 1.8 KB each |

A relay is usable for ongoing turns; the initial upload of a long conversation and
reconnects that discard the delta state still cost seconds. These are fixture times,
not a prediction of provider generation latency or other relays.
