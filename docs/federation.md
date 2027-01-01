# Parent and child deployments

![Federation, agent messaging, and cross-host permissions](assets/federation-overview.svg)

One Tandem UI can control agents running on several hosts. Tandem instances ("hosts")
form a tree: each has at most one **parent** and any number of **children**. A parent
controls its children and everything below them; hosts above a given host are its
**ancestors**, and "upstream"/"downstream" mean toward or away from the root.

A **link** joins a child to its parent. Either end may open it:

- **The child dials its parent** -- the usual case. Start the UI-facing instance
  normally, then point each additional instance at it:

  ```sh
  tandem --parent https://tandem.example.net
  ```

  or, equivalently, in the child's `config.yml`:

  ```yaml
  settings:
    federation:
      parent:
        url: https://tandem.example.net
        proxy: socks5://127.0.0.1:1080   # optional; see below
  ```

  `--parent` wins over the setting. (`--master` and `TANDEM_MASTER_PROXY` are older
  spellings of `--parent` and `TANDEM_PARENT_PROXY` and still work.)

- **The parent dials the child** ("adoption") -- for a child the parent can reach but
  that cannot reach it, such as a Tandem inside a container. See
  [Adopting a child](#adopting-a-child).

Once a link is up it behaves the same whichever end dialed.

The URL is the parent's normal HTTP origin. `https://` uses an encrypted WebSocket;
`http://` is supported for trusted private networks, but registration credentials,
agent traffic, terminal contents, and browser frames are then unencrypted. Prefer TLS
or a private authenticated network such as Tailscale whenever traffic leaves one host.

## Reaching a parent through a proxy

When a child cannot dial its parent directly -- a NAT'd or firewalled network, or a
parent reachable only inside an SSH tunnel -- set `TANDEM_PARENT_PROXY` to a SOCKS5
URL on the child:

```sh
TANDEM_PARENT_PROXY=socks5://127.0.0.1:1080 tandem --parent https://tandem.example.net
```

Credentials are accepted as URL userinfo (`socks5://user:pass@host:1080`) and are
redacted by `tandem debug config`. Both halves of the transport honor the setting: the
registration/status calls and the durable WebSocket tunnel. Nothing else changes --
inbound serving, agent processes, and the browser subsystem dial as they always did.
Dials to adopted children use each child entry's own `proxy` instead.

Host names in the parent URL are resolved by the proxy rather than locally, so a name
that only resolves on the far side of the tunnel still works. SOCKS5 sits below TLS, so
an `https://` parent still terminates its own TLS end to end and the proxy sees only
ciphertext.

## Adopting a child

List the children a host should dial under `settings.federation.children` in its
`config.yml`:

```yaml
settings:
  federation:
    children:
      - url: http://127.0.0.1:17717    # the child's HTTP origin
        name: devbox                   # optional label; default is the child's hostname
        joinToken: 3f0c...             # optional; must match the child's join token
        proxy: socks5://127.0.0.1:1080 # optional
```

The child needs no configuration beyond being reachable. On the child, this daemon is
about to hand admin access to whoever dialed it, so the **child** decides whether to
accept:

- **Join token.** Start the child with `TANDEM_JOIN_TOKEN=<secret>` (or
  `settings.federation.joinToken`) and give the parent the same value. A parent that
  presents it is adopted straight away.
- **Approval.** Without a matching token, the child shows an **Adopt this host?**
  notification with Accept and Reject. The parent keeps retrying until someone answers.

Either way the parent generates a credential for that child URL, and once the child has
accepted it the credential alone is enough: the join token can then be dropped from the
parent's config. A child keeps the host ID it already had, so being adopted does not
rename it for its own children.

A host still has only one parent. A host started with `--parent` refuses adoption, and a
child already adopted by a connected parent refuses another parent's join token. (Its
operator can still accept another parent's request, which replaces the first one.)

The parent trusts the child because you configured that URL. When the link leaves the
machine, use `https://` or a private network, as for any link.

For a container, have the Tandem inside listen on all interfaces and publish its port
on the host's loopback only, so nothing else can reach its UI:

```sh
docker run -p 127.0.0.1:17717:7717 -e TANDEM_BIND=0.0.0.0 -e TANDEM_JOIN_TOKEN=3f0c... ...
```

Adoption needs Tandem v0.19 or later on the child; an older child answers the parent's
dial with 404 and the parent logs that.

## Registration and trust

A child that dials its parent makes an outbound connection, so the parent does not need to
reach an inbound port on the child. A first-time connection creates a notification in
the parent's UI with **Accept** and **Reject** actions. Acceptance establishes durable
trust: Tandem generates and stores a credential at both ends and uses it to reconnect
automatically after either daemon restarts. Rejection does not establish trust.

The child's hostname is its initial display name, and also seeds its host ID — a slug of
that name plus a short random suffix (`boremox-3f9a1c`), limited to letters, digits, `-`,
`_` and `.`. Host IDs are not secrets (the credential issued on acceptance is), so they
are kept short and readable: the parent namespaces a remote agent as
`fed~<hostId>~<agentId>`, and that string shows up in the UI.

Host identities, credentials, and approval state live under each daemon's `TANDEM_HOME`;
deleting or changing that home therefore creates a new identity that requires approval.

Federation forms a rooted tree. Every instance may have at most one upstream parent and
may accept many directly connected children, including when it is itself registered with
an upstream. A link the child dials needs no inbound reachability on the child, and an
adopted link needs none on the parent.

Trust is hop-by-hop: accepting a child delegates control of that child and the subtree it
advertises. An upstream parent can therefore discover and manage descendant hosts without
holding their link credentials. Descendant addresses carry an opaque route, while the host
catalog includes `parentId`, `route`, and `depth` metadata so clients can present the real
topology. Tandem rejects cyclic or excessively deep advertised routes; the supported
maximum depth is eight links.

## Changing a host's ID

A host that generates a new ID for itself — hosts registered before the short-ID format
do this once, on the first start after updating — replaces its old record rather than
adding a second one. Its registration names the ID it is replacing and presents that
record's credential as proof the two IDs are the same host. The parent then transfers
trust to the new ID and deletes the old row, so the change costs no approval and leaves
nothing behind. The proof is offered only to the parent that issued the credential, and
an unproven claim is ignored: the request falls back to ordinary approval.

A host that lost its stored identity altogether — a reinstall, a new `TANDEM_HOME` — has
no credential left to prove anything with, so it arrives as a first-time registration.
Because two machines may legitimately share a hostname, the parent will not guess: when
a pending registration's name matches an existing record that is not currently connected,
the approval notification names that record and offers **Accept and replace** alongside
**Accept**. Replacing deletes the superseded record; plain acceptance keeps both.

A host whose record was deleted or replaced finds its credential refused at the tunnel
and registers again under the same ID, so removing a record never strands the daemon
running on that machine — it re-appears as a pending registration.

## Removing a host

**Remove…** in Fleet View, on a direct child's row or on its node while it is offline,
deletes the child's record and credential, its name, the names it gave other hosts, and any
unfinished move to Iroh. It works whether the child is connected or not. The child and the
hosts behind it leave the session list, unless this host reaches them another way. Agents on
hosts that left can no longer message agents here; a message link that belongs to an
[agent invite](#agent-invites) stays until that link ends.

Sessions on the removed host keep running, and its own data is untouched. If its daemon still
has this host as its parent, it registers again and waits for approval. Reject that, or change
its `--parent`.

A child listed in `settings.federation.children` cannot be removed there, since this host would
adopt it again: delete the entry and restart first. Hosts behind a child are removed on that
child, and paired hosts with **Unpair**.

## Protocol versions and skew

Both peers report `protocolVersion` (the federation wire version, `federation.ProtocolVersion`)
and `buildVersion` (the release) on every connection: in the registration request and
response, in the tunnel `hello`/`welcome` messages, and in each heartbeat. The parent
stores the host's pair on its durable child record and exposes it to the UI on each host
entry; a host predating version reporting reports `0` and an empty build.

**Bumping the version.** The tunnel carries opaque browser-protocol envelopes, which is
why federation has survived many command additions without a protocol change. Preserve
that: *add only*. A new command type or a new field costs nothing across versions and
must not bump `ProtocolVersion`. Bump it only for a genuinely breaking change — new or
reinterpreted tunnel/register/heartbeat framing, changed credential handling, or an
existing field whose meaning changes.

**Skew is reported, not refused.** A peer one version off still connects, because most
commands stay mutually intelligible. Each side raises a notification naming the other's
version and which end to update, so the failure mode is a readable message rather than a
command that silently does nothing. The notice is dismissible, clears when a matching
version connects, and is re-raised on the next connection if the skew persists.

## Spawning and control

The spawn palette includes every reachable host, including descendants, in its host
selector. Repository discovery, configured agents, launch variants, workspace
provisioning, and the resulting process all belong to the selected host. Remote agents
appear in the normal agent rail with a host label. Agent IDs are namespaced at the
viewing parent so equal local names on two hosts cannot collide.

The command palette's **Fleet View** displays the complete hierarchy. Each node shows its
name, connection state, Tandem build, and federation protocol version; directed arrows
point from children to their parents.

A host known only through an [agent link](#agent-invites) has a node with a dotted line and no
access badge. Selecting it opens that host's agent links. It disappears when the last of them
ends.

The parent proxies the same live controls available for a local agent, subject to the
controlled host's access policy (see below), including:

- prompts, queued prompts, interrupts, permissions, modes, and configuration;
- transcript events, raw terminal and workspace-shell input/output;
- lifecycle, rename, close preview, diff, and close operations;
- browser screencast frames, input, takeover notifications, and control ownership;
- spoken transcript playback: the clip is rendered (and cached) by the host that owns
  the transcript, using that host's configured voice provider, and travels back over
  the tunnel so the parent can serve it from its ordinary audio route. A parent with no
  voice provider of its own can still play a remote agent's messages.

The child continues to serve its own local UI. Local users and the parent are peer
controllers of the child's daemon-owned state, so updates and control changes are
visible to both. Browser control remains serialized by the existing per-agent control
token.

The child reconnects automatically after a network interruption. Its active agents keep
running while disconnected and are presented to the parent again after the connection
and subscriptions recover.

## Controlling hosts above and beside you

Links are still opened by the child, but commands can travel both ways over them. A
child can see and drive its parent, the parent's other children, and anything above the
parent, when those hosts allow it. Nothing extra has to be reachable: a sibling is reached
through the parent both share.

Every host decides who may control it, in its own `config.yml`:

```yaml
settings:
  federation:
    access:
      - from: laptop-*      # host ID glob, "*", or "ancestors"
        level: operate
      - from: ancestors     # lower the default for this host's parents
        level: view
```

The first rule that matches wins. After the configured rules come the defaults:
`ancestors: admin`, `directory` for this host's direct children, and `*: none`. So parents
control their subtrees, a parent's children can find and ask to message its agents, and a
host is invisible to everything else. Except for `directory`, levels include everything
below them:

| Level | Allows |
|---|---|
| `none` | nothing; the host is left out of the requester's host list |
| `directory` | the agent-messaging commands only: agents on the child can list this host's agents (name, card, repository, working directory, status), request links, and message over links granted here. No sessions, transcripts or history, and the host does not appear in the child's UI |
| `view` | agent lists, transcript/terminal/screencast subscriptions, history search, diffs, listings; the other host's scripts can [follow this host's events](orchestration.md#subscribing-to-other-hosts) and read its turns and notification summaries |
| `message` | everything in `view`, plus agent messaging: `agent_directory`, `agent_message_deliver`, `agent_link_request` (see [agent-messaging.md](agent-messaging.md)) |
| `operate` | everything in `message`, plus prompts, interrupts, approvals, terminal, workspace-shell and browser input, renames, annotations, and marking turns handled |
| `admin` | spawn, resume, close, settings, installs, notification actions, and any command not classified above |

`directory` is built in and cannot be written in a rule. To turn it off for one child, add
a rule for its host ID with `level: none`; `from: "*"` with `level: none` turns it off for
all of them.

`message` lets agents on the requesting host discover this host's listed agents and send
them messages, but only over a link a human granted on this host; it grants no control
over agents. It is opt-in for siblings, e.g. `- from: "*"` / `level: message`. A relayed
envelope's `from.host` must equal the command's origin, so a host cannot send as another
host. A message acting for a person (one who wrote through a channel, see
[agent-messaging.md § People](agent-messaging.md#people)) is accepted only for this host's
own people, another host's `owner` when that host has `operate` or more here, and the
people listed in `settings.federation.acceptPeople`.

`from` matches the requesting host's ID as shown in Fleet View (`boremox-3f9a1c`). A
Tandem without a parent generates a durable ID of the same form for itself. `ancestors`
matches this host's parent, that parent's parent, and so on. Access rules are read at
startup, so restart the daemon after changing them.

The host that executes a command enforces its own policy. Each relay stamps who the
command came from, and a parent accepts a child's claim only for that child or a host in
the subtree the child advertises. A relay can still impersonate hosts it relays for, so a
rule can't safely give a host routed through some relay more than that relay itself would
get. When a parent sends a child its view of the fleet, it leaves out every other host
whose policy does not give that child at least `view`. Hosts reached through a parent are never
advertised further up, and they never forward their system notifications. Their
notifications, and the actions on them, stay with that host's own operators.

In the host list, the spawn palette, and Fleet View, a host shows the access you have to
it. Spawning is offered only on hosts where you have `admin`. A host's own policy can also
hide its agents from its parent: if its parent doesn't have `view`, the host sends an
empty agent list upstream.

Upstream control needs federation protocol 3 on both ends of each link. A host still on an
older version keeps working in the original, downward-only way.

## Session history

The parent's resume palette includes the local host and every connected child. Session
listing and search run against each selected host's own persisted/imported history index;
results carry a host identity so equal agent or session IDs cannot collide. Resuming a
remote result happens on the host that owns its history and returns a namespaced live
agent to the parent's ordinary agent rail. A disconnected host remains visible but cannot
be searched or resumed until it reconnects.

## Proposed Iroh federation

Agreed on 2026-12-30 and built: [agent invites](#agent-invites), [host links](#host-links),
introductions, and [moving existing links](#moving-a-link-to-iroh). The preceding sections
describe the parent/child links, which keep working. The work was
[roadmap §5](roadmap.md#5-iroh-federation).

**Separate transport from trust.** Each daemon has one durable [Iroh endpoint](https://docs.iroh.computer/connect-two-endpoints.md)
for new host-to-host connections: direct where possible, through a relay otherwise.
Keep Tandem host and session IDs for existing references; bind a peer's host ID to its
authenticated Iroh endpoint, not to a name or a claim in a message. Connecting over
Iroh grants no Tandem access by itself. Agent invites and host links use separate protocol
handlers (ALPNs), and each checks its own grant. The browser-to-daemon connection is unchanged.

**Transport helper.** A small Rust helper embedded in the Tandem binary, since releases
build with `CGO_ENABLED=0` and the updater installs one file. Authorization and durable
state stay in the Go daemon. The user approved this on 2026-12-30 after a spike (code and
NAT lab on branch `spike/iroh`):

- The helper is a static musl build of 6–8 MB per architecture. The daemon runs it from
  memory, configures it over stdin, and gets each Iroh stream as a Unix socket, so ordinary
  Go `net/http` runs over it. It exits when its stdin closes.
- Direct, forced-relay and blocked-UDP connections worked, as did strict NATs on both sides,
  a network change, a relay outage, and a restart with the same endpoint ID. GitHub's amd64
  and arm64 runners reached a host behind a home NAT directly in about 3 seconds.
- Use Iroh's `Minimal` preset, because `N0` publishes the endpoint's address to public DNS.
  Reset a stream on error, because dropping it looks like a normal end to the peer.
- An endpoint's direct addresses include its LAN, VPN and container addresses. A ticket
  carries the relays and public addresses only. Private addresses are included when no relay
  is configured, since the peer then has no other way to connect.

`scripts/stage-iroh-helper.sh` builds the helper from `iroh-helper/` and needs `cargo` and
`musl-gcc`. A source checkout without them still builds, but cannot use invites. Releases
always include it. It runs on Linux only.

The [community Go binding](https://docs.iroh.computer/languages/go.md) needs CGO, has no
tagged release and lags behind Iroh. [`tmc/go-iroh`](https://github.com/tmc/go-iroh), a pure
Go port that talks to Rust peers, needs no helper, but it is new and mostly one person's
work. In the spike it hung after a network change on the accepting side and did not connect
directly from GitHub's network. It could replace the helper later.

**Relays.** Use Iroh's public relays by default. The user can add their own, to use
alongside the public ones or instead of them. Public relays are rate-limited and have no
uptime guarantee, so the UI shows whether a link is direct, relayed or unreachable. Relays
see network metadata, not message text, and hold no offline messages. Creating or checking a
ticket is the opt-in, and the dialog says so; a host that has never used a ticket contacts
no relay. Do not publish endpoint addresses to public lookup. Peers exchange address and
relay changes while connected.

```yaml
settings:
  federation:
    relays:
      public: true                          # the default
      custom: [https://relay.example.net]   # yours, alongside or instead
```

**Agent invites…** in the command palette edits the same settings and shows which relay the
host is connected to. A change there applies at once and links keep working. Tickets already
issued still name the old relays.

The endpoint runs only while the host has a live invite or link, or while the user creates or
checks a ticket. The daemon log records each peer's path as `direct` or `relayed`.

In the spike a public relay carried about 0.4 Mbit/s: enough for messages, poor for a host
link with no direct path. Tokens for private relays wait until one is needed. The stock
relay checks either a fixed list of tokens or, through an HTTP hook, the endpoint ID alone.
Its library does pass the client's token to custom access checks, so a small relay build of
ours could accept signed tokens that expire with the Tandem link. It would also have to
disconnect clients at expiry, because access is checked only when they connect.

### Agent invites

In a session's Inspector or a paddler's **Access** tab, choose **Create invite**, set the
lifetime and scope, and copy the ticket. `@ad-hoc-peer` in the composer or quick send offers
the same for the agent the text is for. On another host, paste the ticket into a prompt to the
agent to link (or choose **Redeem invite**, there or at `@ad-hoc-peer`). The ticket goes to a
dialog, not into the text. The dialog checks it without consuming it, shows the peer, scope,
deadline and network use, and lets the user set a local alias. Confirming consumes the ticket
and replaces the placeholder with the named mention. Neither host joins the other's fleet or
exposes its directory.

If the ticket cannot be copied to the other host, choose a phrase of four words under **Hand it
over as**, and type it in **Redeem invite** there. It works for up to an hour
([details](#invite-phrases)).

**Messages that wait for a link.** A text can mention the other agent before anyone redeemed
the ticket. Creating an invite at `@ad-hoc-peer` leaves `@ad-hoc-peer:<start of the invite's
ID>` in the text. When the user sends that text, the agent's host keeps it, across restarts
too, and the agent sees nothing yet. Once every invite it mentions is redeemed, the mentions
become the peers' names and the message goes out once, as an ordinary prompt or quick send.
Later messages do not wait for it. Agents are not told that a link came up.

The composer and quick send list these messages with what each waits for. The user can edit
one that is only text, or discard it. When the invite expires or is revoked, or sending fails
(the session was closed, say), the message stays, and the user can make a new invite for it or
retry. It never goes out with the placeholder in it. Messages are dropped after 60 days.

Sending a text with a bare `@ad-hoc-peer` first asks for a ticket, or creates an invite
instead. The text is then sent, or kept as above.

The same places list the agent's invites and links, each with its deadline, its connection
(direct, relayed or unreachable) and **Revoke**. **Agent invites…** in the command palette
lists those of a whole host. All of this needs admin access to the host; the commands are in
the [browser protocol](ws-protocol.md#agent-invites).

- **Lifetime.** 1 hour, 1 day (default), 7 days, or a custom time up to 30 days. There is no
  unlimited option. **The ticket and the resulting link expire at the same time**; redeeming
  does not reset the clock. An unused phrase expires sooner. Allow for clock
  differences between the hosts.
- **Scope.** Two-way by default until the deadline, and closing an ask does not close the
  link. The issuer sets the maximum for each direction. The importer can narrow the scope or
  shorten the deadline, never extend them.
- **Who can use them.** Only people, in the UI. Agents cannot create or redeem invites.
- **Acting for the owner.** An invite accepts messages acting for the peer host's own
  `owner`, and the preview says so. Without this, a session its owner prompted through
  Telegram would be refused, because an unfederated host has no `operate` access. Everyone
  else stays refused unless `acceptPeople` lists them. This gives the owner no other access.
- **Ticket secret.** It works once. The issuer stores only a verifier, and the ticket stays
  out of logs, URLs, drafts and transcripts. Only the same daemon and endpoint can recover a
  lost confirmation.
- **Endpoint.** A session link follows the session on resume, not handoff. A paddler link
  follows primary rotation and renames, and must not revive after archive and recreation.
- **Enforcement.** Check expiry, revocation and scope at send, at receipt, and before queued
  work reaches an agent, including replies to open asks. Never move that traffic to another
  grant or a legacy link. Either host can revoke at once, even if the peer is offline.

An invite carries messages only, through the existing inbox, outbox, deduplication and rate
limits. It grants no transcript, terminal, prompt, event or other host access.

### Host links

Fleet View's **Add host** creates a one-time pairing ticket, valid for one hour, that asks for
access to another host. On that host, **Enter ticket or phrase** shows who asks and approves the
same or lower access, using the `view`, `message`, `operate` and `admin` levels
[above](#controlling-hosts-above-and-beside-you). One pairing can also grant the reverse
direction, as a separate option that is off by default. The link has no deadline.

From Tandem v0.130 on both hosts, **Add host** can show a [phrase](#invite-phrases) instead of a
ticket. Using it does not pair the hosts yet: the host that made it asks its user to confirm the
other one. Until then neither host gets any access or appears in the other's fleet. A claim that
is not confirmed within an hour lapses.

Before each step, the user compares the start of a key that both hosts show: first that of the
host that made the phrase, then that of the host that used it. Host names prove nothing, and
someone who overheard the phrase could claim it first, or publish a record of their own under it
and pose as the host that made it. The hosts show 16 characters (64 bits), too many to find
another key that starts the same.

**Paired hosts** in Fleet View lists each link with its path (`direct`, `relayed` or
`unreachable`) and the level in each direction. Each host sets only what the other may do on
it, at any time: a change applies at once, and a host that cannot be told now is told when it
answers. **Unpair** ends the link on both, as does taking away its last access. Lowering or
ending access also ends the live subscriptions it allowed, and survives reconnects and
restarts. Pairing the same two hosts again replaces their link.

A paired host appears beside the fleet with a dashed line, is neither parent nor child, and
shows its own sessions only. A host that gives this one no access is listed under **Paired
hosts** and nowhere else. A host already in the fleet cannot be paired; its link can be
[moved](#moving-a-link-to-iroh).

Host grants are direct and not transitive: if A can view B and B can operate C, A gets
nothing on C. A dashboard host pairs with each worker it shows. Existing HTTP/YAML trees keep
working until each link is explicitly moved to Iroh; a matching hostname is not proof, and a
denied Iroh grant never falls back to the old link.

#### Moving a link to Iroh

Fleet View lists this host's links with its parent and direct children under **Fleet links**.
**Move to Iroh…** replaces one of them by a host link, from either end:

1. The dialog starts with the access each host has today. A host link has no level for a host
   that can only message, so choose `message` to keep that. The dialog names what ends: a host
   link covers two hosts, so hosts behind the other one are out of reach.
2. The request travels over the old link, which proves who sent it. A notification on the
   other host asks to **Move** or **Decline**. It moves at once if the asking host already has
   `admin` access there, since that host could answer the question itself. A request expires
   after an hour.
3. The other host connects over Iroh. Until that works, both keep using the old link, and the
   host keeps trying. Then each host replaces the old link in one database transaction.

Both hosts must be connected and run a Tandem version with this feature. A parent that does not
take requests from the child can only start the move itself. Host and session IDs stay the same.

Neither host uses the old link again, whatever happens to the new one. The `parent` or
`children` setting is ignored for that URL, also after a restart, and can be removed; the log
says so at startup. Unpairing does not restore the old link. To go back, unpair, remove the
setting, restart, add it again and restart. The hosts then register like new ones, with
approval.

A parent or child cannot act for a host that has its own link with this one. Otherwise it could
use access that was given to that host alone.

**Introductions.** Without a tree, two workers that share only a dashboard host have no path
to each other. When the user mentions an agent on one worker in a prompt to an agent on
another, and the dashboard host has `operate` on both, it creates an invite on one and
redeems it on the other. The messages then travel directly between the workers. The link
lasts 30 days, a later mention renews it, and either host can revoke it. All three hosts need
a Tandem version with introductions.

- It is an [invite link](agent-messaging.md#invite-links) with the default budgets. Both
  workers list it with the invites, marked with the dashboard host's name.
- A session of a paddler is linked as its paddler, like with any invite.
- A link that people made with an invite is used as it is and never renewed. After a link
  ends, however it ended, the next mention makes a new one.
- If the two workers already share a fleet, the mention sets an ordinary link on both.
- The ticket passes through the dashboard host, works for ten minutes, and only for the two
  agents. The dashboard host is trusted with this much by its `operate` access.
- The prompt waits up to 8 seconds for the link. The user is told in the browser when a link
  fails or takes longer; a slow one is still made in the background.

### Invite phrases

For when the user cannot copy a ticket between the hosts, **Create invite** and **Add host** can
show a short phrase to read out or type instead. It is a choice for each invite; the ticket stays
the default. Both hosts need Tandem v0.129 or later, and v0.130 for **Add host**.

**Derivation.** The phrase is four random words from a list of 7,776 (about 52 bits).
Tandem always generates it. Everything else comes from it:

```
root = Argon2id(phrase, fixed Tandem salt)
HKDF(root, "locate")  -> Ed25519 keypair; its public key is the DHT address
HKDF(root, "encrypt") -> key that encrypts the record
HKDF(root, "redeem")  -> the ticket's one-time secret
```

- The published address must not help to compute the other two, so all three are derived
  separately from `root`. Hashing the address again would give the encryption key to everyone.
- The record is public, so phrases can be guessed offline. Argon2id with 256 MiB makes each guess
  slow. The salt has to be fixed, because the redeemer knows only the phrase, so the one-hour
  lifetime is not the only limit: someone could make a table of phrases in advance. By our
  estimate (a few hundred guesses a second on a fast GPU) that takes hundreds of thousands of
  GPU-years for four words, but only tens for three. Someone who did guess a phrase in time could
  use up that one invite; later they would only learn the host's address.
- A Magic Wormhole-style code could be shorter, but the part used for the lookup would be
  guessable. Strangers could then find the host's address or use up the invite.

**Record.** A [BEP 44](https://www.bittorrent.org/beps/bep_0044.html) mutable item on the
BitTorrent Mainline DHT, in the [pkarr](https://github.com/pubky/pkarr) format so that it can
also go through HTTPS relays where a network blocks the DHT. It holds, encrypted, whether it is
for an agent or a host, the ticket ID and the endpoint address, without the secret. The signed
value may be at most 996 bytes: DHT nodes count its length prefix towards BEP 44's 1,000. A
typical record takes 316, and one with 14 direct addresses 956, so the issuer leaves out direct
addresses beyond what fits. Nodes come and go, and drop the record after about two hours, so the
issuer republishes it every 20 minutes. For that it stores the signed record, never the phrase or
the keys. A record keeps the address it was made with: after a change of relays, create a new
phrase, as with a ticket.

**Publishing and lookup.** Both sides use the DHT and the relays `https://pkarr.pubky.org` and
`https://relay.pkarr.org` at the same time. These relays read from and write to the same DHT, so
a record published one way is found the other way.

- Publishing counts as done once at least ten DHT nodes have the record. With fewer, the phrase is
  shown and the record published again after two minutes. pkarr.pubky.org reports the number too;
  relay.pkarr.org does not. If nothing takes the record, no invite is created.
- The first valid answer to a lookup wins. "Not found" is only final after a few tries over about
  15 seconds. A `429` from a relay means try again later, not that the record is missing.
- Go builds, signs and encrypts the record and talks to the relays. Only the DHT part is in the
  Iroh helper. It starts a DHT node for each operation and stops it afterwards, because one that
  keeps running on a public address starts serving the DHT to others.

**Lifetime.** An unused phrase expires after an hour, or with the invite if that is sooner.
Publishing stops when it is redeemed, revoked or expired. The link keeps the lifetime chosen
for the invite.

**Redeeming.** The user types the phrase where a ticket is entered; capitals, commas and hyphens
between the words do not matter. After the lookup, the usual check, preview, confirmation and
single use apply. A phrase is easier to overhear than a ticket and the first to redeem it wins,
so for host pairing the issuer also [confirms the other host](#host-links) before it gets any
access. Redeeming a pairing phrase only claims it. The host that claimed it asks every five
seconds whether it was confirmed, and the link starts when it learns that it was, with the access
that the issuer's user confirmed.

**Privacy.** This is the one exception to not publishing endpoint addresses, and only the
encrypted form is published. DHT nodes and relays still see the IP address of the publisher
and of whoever looks the record up, and when. The dialog says so.

**Measured on 2026-12-31** ([roadmap 8.1](roadmap.md#8-invite-phrases); code on the branch
`spike/phrase-lookup`), between a home network behind NAT and an AWS host. Every DHT operation
started a new node, and lookups did not use the bootstrap node that pkarr.org runs.

| Operation | Worked | Median | 95th percentile |
|---|---|---|---|
| Publish to the DHT | 100 of 100, one on a single node | 3.4–4.4 s | 5.5 s |
| Look up on the DHT, home to AWS | 49 of 50 | 0.4 s | 0.5 s |
| Look up on the DHT, AWS to home | 50 of 50 | 0.5 s | 0.8 s |
| Publish through pkarr.pubky.org, find on the DHT | 20 of 20 | 3.3 s, 0.3 s | 5.5 s, 1.1 s |
| Publish through relay.pkarr.org, find on the DHT | 20 of 20 | 8.5 s, 0.4 s | 38 s, 0.7 s |
| Look up a DHT record through pkarr.pubky.org | 99 of 100 | 0.4–0.6 s | 0.4–1.6 s |
| Look up on the DHT 15, 30 and 60 minutes after the only publication | 30, 30 and 29 of 30 | 0.3 s | 0.6 s |

- **Misses:** the record that reached a single node was the one not found, by any route. Apart
  from it, 3 of about 300 single lookups missed a record that was there. Two of those were tried
  again, and every later try found them.
- **UDP blocked** (all but DNS): the DHT fails after 2.2 s. Publishing through pkarr.pubky.org
  worked 10 of 10 times, and both relays found the records published on the DHT (3 of 3 each, at
  most 1.1 s).
- **Relays:** relay.pkarr.org answers `429` after a few requests in a row, which one lookup does
  not reach. pkarr.pubky.app is the same server as pkarr.pubky.org. `https://dns.iroh.link/pkarr`
  accepts the records too, but keeps them to itself instead of using the DHT, so it is not used.
- **Helper size:** 7.81 MB to 8.23 MB (5% more) with the `mainline` crate, on amd64.
- **Key derivation:** Argon2id with 256 MiB and three passes takes 0.3 s on a desktop and 0.8 s on
  a small cloud host.
