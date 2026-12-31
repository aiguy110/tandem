# Channels: reaching Tandem from outside

**Status (2026-12-27):** the user endpoint, Telegram private chat, Telegram groups and
dashboards are built. This collects what is known about letting the user
talk to Tandem (in practice, to the broker paddler) from a phone, by voice or chat, and
what Tandem needs to support it. The design principles are in
[`orchestration.md`](orchestration.md#channels-and-voice-later).

## Order

1. The user as a message endpoint in the daemon. **Built**: see
   [The user as an endpoint](agent-messaging.md#the-user-as-an-endpoint). The web UI shows
   agents' messages to the user as notification cards; it has no conversation view yet.
2. A Gemini spike: a small server on outpost with single-user OAuth, a `send` tool, and a
   read-only `check_replies` tool, used to answer the open questions below.
3. Telegram: private and group chat, and dashboards in both, are built, and so are
   approvals.

The Tandem web UI already works on the user's phone, so a channel is not needed just to
reach Tandem from a phone. Channels add what the UI cannot: hands-free voice (Gemini),
push notifications, and other people.

## What every channel needs from Tandem

- **The user as an endpoint** (built). The user has the address `@user:<host>/owner`.
  Messages to and from them are stored, and each channel has its own read position, so
  "any updates?" is a cheap read.
- **Threads.** A channel conversation maps to one message thread with the broker. The
  envelope's `threadId` already carries this: the broker runs one session per thread
  (`session: per-thread`), and replies inherit the thread. The channel adapter stores
  its own conversation key next to the Tandem `threadId`.
- **Fixed reply routing** (built). A reply is shown only on the channel the user last wrote
  from on its thread. Tandem picks the channel; the agent never does.
  - An app channel such as Gemini cannot notify anyone, so it gets replies only within an
    hour of the user's last message on the thread. Later ones, such as a reminder set
    through Gemini, go to the push channel: the paddler's Telegram bot.
  - Messages the paddler starts itself, on a thread the user has not written in, go to
    Telegram.
  - Without a Telegram bot linked to the user, replies always wait in the app channel.
- **Naming the app.** The agent sees which channel a message came through. For an app channel
  it is told that the app may have written the message, perhaps from outside content such as
  an email.
- **Speakable replies.** Voice channels need a short spoken version of a reply. The
  speech-preparation step behind the **Listen** button ([`voice.md`](voice.md)) can produce it.
- **Narrow credentials** (built). A channel's credential may only send to the agents it
  was issued for (the broker by default) and read replies addressed to its user. It never
  grants general daemon access.
- **Pairing.** Unknown senders go through a pairing flow before their messages reach the
  broker.

## Gemini (Hey Google)

Gemini can call a remote MCP server as a **custom app**
([help](https://support.google.com/gemini/answer/17209137)):

- Added by URL on gemini.google.com (Settings → Connected Apps → Custom apps), then usable
  in the Gemini mobile app. Requires an adult, US, personal Google account with Gemini
  History on; English only. Available in chats and tasks.
- The user invokes it by naming the app ("ask Tandem …" or `@Tandem`). The server's
  instructions and tool descriptions steer when Gemini uses it
  ([developer guide](https://developers.google.com/connected-apps/mcp)).
- **Write actions need a tap.** Gemini asks for manual confirmation before any tool that
  writes. Sending to the broker is a write, so it cannot be fully hands-free. Read-only
  tools (`readOnlyHint`) run without confirmation.
- **Voice is unverified.** "Hey Google" opens Gemini, but custom apps are listed for chats
  and tasks, not Gemini Live, while built-in apps list Live explicitly when they support it.
  Live can create tasks, and tasks can use custom apps
  ([tasks](https://support.google.com/gemini/answer/17094507)). Test the spoken path first.

### Hosting and sign-in

The server runs on outpost (public HTTPS through Caddy) and reaches the daemon on bifrost
over Tailscale. Gemini requires OAuth 2.1 authorization code with PKCE
([OAuth guide](https://developers.google.com/connected-apps/mcp/oauth)):

- Metadata at `/.well-known/oauth-authorization-server` (or `openid-configuration`),
  answering 200, with `authorization_endpoint`, `token_endpoint`, and `code` in
  `response_types_supported`.
- Either a `registration_endpoint` (dynamic client registration) or a client ID and secret
  entered by hand.
- Google's redirect URLs (`https://oauth-redirect.googleusercontent.com/...`) allowed.
- Refresh tokens that do not rotate, so the link stays connected.

For one user this is a small authorization server whose only grant is the narrow channel
credential above.

### Getting replies back

Broker work takes minutes, and Gemini has no way for a server to push into a chat.

1. **Short wait.** The send tool waits a few seconds for quick answers (status questions).
   Gemini's tool-call timeout is not documented; measure it.
2. **Acknowledge, then check.** The send tool returns at once ("the broker has it"), and a
   read-only `check_replies` tool answers "any updates from Tandem?". This needs nothing
   from Google and is the default.
3. **Push elsewhere.** Tandem notifies the user on a push channel (ntfy or Telegram, below),
   and the user replies through Gemini with option 2. Alternatively, Tandem emails the
   result and a Gemini Gmail-monitor task reacts to it; that needs Google AI Pro or Ultra,
   and schedule timing is approximate
   ([schedules](https://support.google.com/gemini/answer/17094710)).

The MCP specification's experimental asynchronous tasks would fit, but Gemini does not
document support for them.

### Mapping a Gemini conversation to a thread

MCP has no conversation identifier. A Streamable HTTP connection has an `Mcp-Session-Id`,
but clients may open several per conversation
([ext-apps#458](https://github.com/modelcontextprotocol/ext-apps/issues/458)), and Google
does not document how Gemini scopes it. So do not key threads on it. Instead:

- The first send creates a thread and returns its `threadId` in the tool result.
- The server instructions tell Gemini to pass that `threadId` back on follow-ups in the
  same conversation. The ID stays in the conversation's context, so this survives as long
  as the conversation does.
- With no `threadId`, the send starts a new thread. `check_replies` can filter by thread
  or report on all of them.
- Whether Gemini reliably carries the ID forward, and what it sends as session or `_meta`
  context, gets checked in Gemini Apps Developer Mode
  ([dev mode](https://developers.google.com/connected-apps/mcp/dev-mode)), which shows live
  tool calls and can simulate user context.

### Open questions

- Does "Hey Google, ask Tandem …" reach a custom app outside Live, and from the lock screen?
- How long may a tool call block before Gemini gives up?
- Does Gemini keep a returned `threadId` across turns without being reminded?

## Telegram

A Telegram bot is a full two-way chat: text, inline buttons, topics, and push
notifications. What it adds, given that the web UI already runs on the user's phone:
push when a reply, attention request, or approval is waiting, and a way in for people who
do not use the Tandem UI (the owner's wife, Tien).

### Decisions (2026-12-18)

- **One bot per paddler.** The user creates each bot in BotFather. Tandem stores the
  token in its owner-readable local database, never in `paddler.md` or in status
  responses. Treat database backups as credentials. Each paddler then has its own chat,
  name, and avatar, and the bot a message arrives on fixes which paddler gets it: the
  model never picks the destination.
- **Runs inside the daemon.** One goroutine per bot long-polls `getUpdates`, so the host
  needs no public URL or webhook. The bot acts through the same narrow channel
  permissions as an outside bridge: it can message only its paddler, and read only
  messages addressed to people it serves.
- **Channels target paddlers only.** `tandem channel add` takes `--to PADDLER`; a session
  is not a channel target, because it can close.

### Set up private chat

1. Create a dedicated bot in BotFather. Enable private-chat topics there if you want
   separate conversations. If you change that setting later, reconnect so Tandem
   reads it again.
2. In **Paddler Details → Telegram**, connect the bot with the BotFather token.
   Or pass the token through stdin: `tandem telegram connect PADDLER < TOKEN_FILE`.
3. For someone other than yourself, add them or give them access in **Paddler Details →
   People** (or `tandem person add`).
4. Choose who the invite is for in **Telegram** and create it, or run
   `tandem telegram invite PADDLER [PERSON]`; omitting `PERSON` means yourself (`owner`).
   Open the invite with the intended Telegram account and tap **Start**. The link is
   usable once within 24 hours; keep it private. Whoever opens an owner invite first is
   treated as you. If the wrong account did, use **Unlink** next to `owner`.

`tandem telegram status` lists bots and linked people. Use `tandem telegram unlink
PADDLER PERSON` to remove a pairing or `tandem telegram disconnect PADDLER` to remove
the bot and its pairings. These actions do not delete messages from Telegram.

This supports private chats, private-chat topics, `request_attention` cards and approvals.
Without topics, chat messages continue the latest delivered thread, and only a Telegram
reply to a card answers it (see [Answering a card](#answering-a-card)).

### Set up a group

1. Link yourself, and everyone else who should be heard, to the bot in private chat first
   (above).
2. In Telegram, turn on **Topics** in the group's settings. Without topics the bot still
   works, with one conversation per bot in the main chat.
3. In **Paddler Details → Telegram**, choose **Create group invite**, or run
   `tandem telegram group-invite PADDLER`. Open the link with a linked account and pick
   the group. Telegram asks to make the bot an admin who can manage topics; accept.
   Each link authorizes one group, once, within 24 hours.
4. The bot confirms in the group, and says so if it lacks topics or admin rights. If it was
   already in the group, or does not confirm, send the `/start@BOT CODE` command shown with
   the link in the group yourself. In a group that is not authorized, the bot answers linked
   people who add or address it with these steps, and ignores everything else.
5. Mention the bot to start a conversation. It opens a topic, where nobody needs to
   mention it again.

Repeat step 3 for each paddler's bot that should share the group. **Default** in Paddler
Details (or `tandem telegram group-default PADDLER CHAT_ID on`) sends main-chat messages
that mention no bot to that paddler. **Unlink**, or `tandem telegram group-unlink PADDLER
CHAT_ID`, stops the bot serving the group; remove it from the group in Telegram as well.
Group admins who post anonymously can't be identified, so they are not heard.

### Set up dashboards

1. Set `dashboardPort` under `settings:` in `config.yml` (`TANDEM_DASHBOARD_PORT`).
2. Publish that port over HTTPS where the phones can reach it, for example
   `tailscale serve --bg --https=8455 http://127.0.0.1:7718`.
3. Set `dashboardUrl` (`TANDEM_DASHBOARD_URL`) to that address, for example
   `https://HOST.TAILNET.ts.net:8455`, and restart Tandem.
4. For someone other than yourself, set their level and the collections they may see in
   **Paddler Details → Dashboard access**.

Each linked person who may open the paddler's pinned dashboard then has a **Dashboard**
button beside the message field in their private chat with its bot. It comes and goes
with the pin, their access and their link.

To open it from groups too, set up the bot's Mini App once:

1. In BotFather, send `/mybots`, choose the bot, then **Bot Settings → Configure Mini App →
   Enable Mini App**, and send the dashboard's address: `dashboardUrl` followed by
   `/d/PADDLER`. **Paddler Details → Telegram** shows it for a bot that is in a group.
2. Choose **Refresh status** there to check that Telegram has it.
3. In the group, a linked person sends `/dashboard@BOT`; in the paddler's own topic
   `/dashboard` is enough. The bot answers with a **Dashboard** link, which you can pin.

Everyone in the group sees the link, but it opens only for people with dashboard access.
The bot's profile also gets a button that opens the dashboard, under the same check.

### Link messages to their sessions

Set `publicUrl` under `settings:` in `config.yml` (`TANDEM_PUBLIC_URL`) to the HTTPS address
at which your own devices reach Tandem, for example `https://HOST.TAILNET.ts.net`, and restart
Tandem. Messages, cards and finished turns in your private chat then have an **Open in
Tandem** button that opens the session that sent them
([session links](ui.md#session-links)). Other people and groups don't get it, because
opening Tandem takes its token. A message a script sent has no session to open.

### Files and formatting

- **Files you send.** Photos, documents, videos, audio and voice notes reach the paddler
  with their caption; an album arrives as one message. The session gets images as prompt
  images when it takes them (up to four per message) and everything else as saved files. A
  form's fields take only text, not files. Telegram lets a bot download files up to 20 MB; larger ones
  get a reply saying so. Voice notes are not transcribed, and stickers are not passed on.
- **Formatting.** Paddlers' messages and cards are Markdown, and are sent as
  Telegram [rich messages](https://core.telegram.org/bots/api#rich-messages): headings,
  lists, tables, code and links. HTML is shown as written, images become links, and links
  Telegram can't open (such as file paths) are shown as text. A message without Markdown is
  sent as plain text, and so is one Telegram refuses to format.
- **Files paddlers send.** `messages_send` with `file` sends one file of up to 20 MB from a
  paddler to a person linked to its bot. JPEG, PNG and WebP images up to 10 MB arrive as
  photos, anything else as a document. The message's text is the caption: plain text, at most
  1024 characters. The file goes to the thread's topic: in the group, if the thread started
  in one, where everyone can see it, else in that person's private chat. If the person can't
  be reached (not linked, access revoked, bot blocked) or Telegram refuses the file, the
  paddler gets an error; a file a group refuses is not sent privately instead. Paddlers need
  no approval for each file.

### Threads are topics

Telegram chats can be split into topics: in a private chat with a bot since Bot API 9.3
(December 2025; bots create them since 9.4), and in forum groups since 2022. Each Tandem
thread gets its own topic, named with the thread's title, and anything written in a topic
goes to that thread. The user never has to use reply-to to stay in a conversation. A
paddler starting a new conversation (an attention request, a finished task) opens a new
topic, so the chat list mirrors the paddler's threads, and a `per-thread` paddler runs one
session per topic.

Private-chat topics are new. They failed for about 20 hours on 2026-11-09/10
(`BOT_TOPIC_WRONG_HOME`, [tdlib/telegram-bot-api#944](https://github.com/tdlib/telegram-bot-api/issues/944)),
and topics created during the outage never recovered. So the bot reads
`has_topics_enabled` from `getMe`, takes `message_thread_id` only from messages with
`is_topic_message`, and falls back to the main chat when creating or sending to a topic
fails, logging the topic ID and Telegram's error. The Bot API has no call that lists a
chat's topics, so Tandem stores each topic ID next to its thread.

If topics prove insufficient in use, the alternatives, in order of preference:

1. **A decision model picks the thread.** Decision models (TypeSafe's
   [Jev](https://docs.typesafe.ai/introduction), September 2026, proprietary; Base Labs'
   open-weight [elephant-1](https://huggingface.co/baselabs/elephant-1) 9B and mammoth-1
   27B, October 2026, which score higher on the Jev Decision Index) answer typed
   questions about a state in one forward pass, with calibrated probabilities and a
   trained "I don't know" option. Routing is a `choice` question over the open threads
   plus "new thread", with the recent messages as state. Calibration is what makes it
   safe: route only when the top probability clears a threshold, and otherwise ask the
   user which thread they mean. elephant-1 in bf16 needs about 18 GB, more than bifrost's
   RTX 3080, so it would run hosted (Baseten, OpenRouter) or quantized (a 5.6 GB GGUF for
   llama.cpp). Neither is tested for routing.
2. **A conversation window in the main chat.** A message continues the current thread if
   the last exchange was within N minutes, `/new` starts a thread, and a reply-to pins a
   message to the replied message's thread. Messages from a thread other than the
   current one carry a label, and only the user's own writing moves the current thread.

### What the bot sends

- Messages from the paddler to the people the bot serves, in the thread's topic, except
  replies that belong to another channel (see "Fixed reply routing" above). Telegram
  doesn't tell bots what was read, so a message delivered to the owner counts as seen and
  its card leaves Tandem's notifications. The card stays if the message asks for a reply
  (until the owner writes to the paddler) or Telegram refused it.
- `request_attention` cards: title and body. If turn triage clears a request because the final
  reply repeats it, the card stays open for a reply.
- The final reply of a turn that [needs the user](turn-triage.md#turns-that-need-the-user), if
  turn triage is on and the agent didn't already message someone or raise a request. It goes
  to the owner's private chat, in the session's own topic, and closes without a note when it
  is read in Tandem or a newer turn replaces it. Without topics, reply to the message.
- Permission requests of the paddler's sessions on this host, and forms from MCP servers or the
  agent, in the session's topic with the text as it was asked. Only the owner can answer:
  - A permission, a choice and a yes/no take a button press. Nothing written in the chat
    counts as an approval; it goes to the agent as an ordinary message.
  - A form is asked one field at a time. Text, numbers and dates are written in the topic
    (without topics, as a reply to the question) and checked at once. Optional fields can be
    skipped, and a form can be declined at any step.
  - A button press reaches the bot with the presser's Telegram user ID, which Telegram
    sets and the sender cannot fake. Tandem checks that ID against the owner's linked
    account, not the chat the press came from. Anyone else gets a popup and nothing happens.
  - A button belongs to one raise of one request, so an old one cannot answer a new request.
  - The first answer counts, in Tandem or in Telegram. The message then says what was
    answered and loses its buttons.
  - A form with a choice of more than 90 options can only be answered in Tandem.
  - Turn it off per paddler with **Answer permission requests and forms in Telegram** in
    **Paddler Details → Telegram**, or `tandem telegram approvals PADDLER off`.

  The remaining risk is a compromised Telegram account, which could approve. Approving
  sessions on another host needs that host to accept the owner (see
  [Hosts and people](#hosts-and-people)).

### Answering a card

Each card has its own thread, held by the session that raised the request. What the owner
writes in the card's topic, or as a Telegram reply to the card, goes to that session:

- It is sent as a message that names the request it replies to, and resolves the card.
- On a form it answers the field being asked, if that one takes text.
- An idle session wakes. A closed session of a `per-thread` paddler is reloaded.
- If the session can't be reloaded, or the paddler uses another session policy and the
  session was closed, the paddler's next session gets the message with the raising
  session's ID and the request's title and text.
- Later messages on the same card still go there, marked as written after it was closed.

A message outside every card never answers one, even when only one is open. If it is in the
main chat or starts a conversation, the paddler also gets the list of open requests (in a
group, only their number) and is told to ask which is meant instead of acting on a bare
"go".

### People

A **person** is a human Tandem knows about, with the address `@user:<host>/<handle>`.
The owner is `owner`; the first other person is Tien (`tien`). Each person has a list of
paddlers they may reach, and at most one linked Telegram account per bot.

- **Pairing by invite link.** Tandem mints invite links from the CLI and the UI:
  - A person invite, `t.me/<bot>?start=<code>`, tapped once in a private chat, links that
    Telegram account (by its numeric user ID, which never changes) to the person. Codes
    work once and expire.
  - A group invite, `t.me/<bot>?startgroup=<code>`, opens Telegram's "add this bot to a
    group" screen and marks that group as authorized by the owner. Only someone linked to
    the bot can use it.
- **Strangers are ignored.** Messages from unlinked Telegram accounts go nowhere. The first
  private one per bot raises a card so the owner knows the bot was found. Dismissing the
  card clears it for good: the bot does not warn again. Unlinked group members raise none.
- **Framing.** A message from a person other than the owner reaches the paddler as coming
  from someone the owner granted access to it, whom it helps as it would the owner, within
  its normal permissions. People without a grant never get through, so they need no other
  framing. (Built: [agent-messaging.md § People](agent-messaging.md#people).)
- **Visibility.** The owner can read every person's conversations in Tandem.
- Which paddlers a person may reach is the owner's choice per paddler; nothing is shared
  or separated by default.

### Group chats

A bot can serve a group, for example the owner, Tien, and the bot. Every group message
carries its sender's Telegram user ID, so Tandem knows who said what.

- The group should be a forum (topics on), with the bot as an admin allowed to manage
  topics. Admin also lets the bot see ordinary messages; otherwise, with Telegram's
  [privacy mode](https://core.telegram.org/bots/features#privacy-mode) on, a bot in a group
  sees only commands and replies to itself. Mentions are not delivered.
- Only members linked to a person are heard. Adding someone to the group grants them
  nothing.
- Approve/Deny buttons (not built) appear in the thread's topic, under the owner-only check
  above.
- Several paddler bots can share a group. A topic belongs to the bot that opened it, so
  messages there go only to that paddler. In the main chat, a message goes to the bot it
  @mentions or replies to, otherwise to the group's default paddler if one is set, and is
  otherwise ignored. A topic a member opened works like the main chat until a bot is
  addressed in it; then it belongs to that bot.
- The paddler is told that a message was written in a group and that everyone there sees
  its replies. The same text sent to several people on one thread is shown once.
- If Telegram refuses a reply in the group (the bot was removed), it goes to the person's
  private chat instead.
- A thread's replies go to the chat and topic it started in. Messages for the owner alone
  (an attention card from a session outside any group) go to the owner's private chat with
  that paddler's bot.

### Dashboards

Built ([setup](#set-up-dashboards)). Decided 2026-12-25: a paddler's pinned
[dashboard](artifacts.md#dashboards) opens from its Telegram bot as a
[Mini App](https://core.telegram.org/bots/webapps), so people who don't use the Tandem UI
can use it. The dashboard's HTML and the `dashboard/v1` bridge stay the same; a small host
page replaces Tandem's UI around them.

- **Launch.** A **Dashboard** button in the private chat. (Built: it is the chat's
  [menu button](https://core.telegram.org/bots/api#setchatmenubutton), set per person by
  `internal/telegram/menu.go`. The bot's own menu button returns when it is removed.
  Deleting a paddler leaves its button behind, which then opens a refusal.) Telegram allows
  Mini App buttons only in private chats, so a group gets a link to the bot's
  [Main Mini App](https://core.telegram.org/bots/webapps#launching-the-main-mini-app),
  `t.me/<bot>?startapp`, which needs a one-time setup in BotFather for each bot. (Built:
  `internal/telegram/group_dashboard.go`. A named app, `t.me/<bot>/<app>`, would work too,
  but BotFather asks more for one, and a bot can't tell whether it exists; `getMe` reports
  the main one.)
- **Login.** Telegram signs the user's identity (`initData`). The daemon verifies it with the
  bot's token, finds the linked person, checks their access, and issues a short session.
  The Tandem token never reaches the page. In a group each person is identified
  individually; being in the group grants nothing. (Built: `internal/dashboardhost`. An
  identity can log in for an hour after Telegram signed it. A session lasts 12 hours at
  most, lives only in the daemon's and the page's memory, and ends as soon as the person is
  unlinked. The page is `ui/src/dashboardHost.ts`; it shares the bridge with the Tandem UI.)
- **Access.** Each person has a dashboard level per paddler: none (the default), view, or
  edit. It is separate from permission to message the paddler. Each dashboard also has a
  list of collections it may use for people other than the owner, empty by default,
  because the bridge can otherwise read every private collection of the paddler and the
  shared ones of others. Both are set in Paddler Details, and the daemon enforces them.
  (Built: **Paddler Details → Dashboard access**, shown when a dashboard is pinned and
  someone has been added under People. `ReadDashboardAs` and `WriteDashboardAs` in
  `internal/orchestration` apply them; the listener below uses those for everyone but the
  owner.) An allowed collection of another paddler is read only, and stops being
  readable if that paddler makes it private. Settings belong to the paddler, so they stay
  when it pins a different dashboard. Revoking someone's permission to message the paddler
  also unlinks their Telegram account, so they can't log in from Telegram either.
- **No session starts** from a dashboard opened in Telegram.
- **Network.** A separate listener on its own port serves only dashboards and their reads
  and writes, never the Tandem UI or API. (Built: set `TANDEM_DASHBOARD_PORT`, or
  `dashboardPort` under `settings:` in `config.yml`; off by default. It listens on loopback,
  and Telegram opens only HTTPS, so put a proxy such as `tailscale serve` in front. A
  paddler's dashboard is at `/d/<slug>`.) It is published on the tailnet, not the
  internet. Someone else's phone joins the tailnet, with a policy that limits it to that
  port, and must have Tailscale connected to open a dashboard. Chat doesn't need it. If
  that proves annoying, outpost can proxy the same listener publicly.

### Hosts and people

A person reaching a paddler on another host must be a deliberate grant by that host, not
an unbuilt feature. Two paths need closing.

**Direct sends.** A channel's paddlers must be on its own host. Reaching a paddler on
another host would need the other host to accept the person.

**Indirect sends through agents.** Tien asks broker something; broker has a link to a
paddler on the work laptop and passes the request on. To catch this, every thread records
the people it acts for:

- A thread acts for everyone who has written in it. A thread both the owner and Tien wrote
  in acts for both.
- Every message sent from a session working on a thread carries the thread's people, and
  a thread that message starts inherits them.
- The receiving host rejects a message carrying anyone it has not authorized, and the
  sending agent gets the reason. Being in a thread with an authorized person grants
  nothing: a thread Tien wrote in cannot reach the laptop even though the owner is in it.
- A host accepts another host's `owner` automatically when its federation policy gives
  that host `operate` or higher, since that owner could prompt the sessions directly
  anyway. Everyone else is listed explicitly in the receiving host's `config.yml`; the
  default is nobody. One host's owner is not assumed to be the same person as another
  host's owner.
- Messages started by agents alone (timers, triggers, schedules) carry no people unless
  the session they wake already acts for someone.
- Local paddlers further down a chain see whom the request came from.
- Only messages sent through a channel are tagged, the owner's included. The owner's
  prompts in the web UI are not, so sibling sessions keep messaging each other as before.

Built in step 1: [agent-messaging.md § People](agent-messaging.md#people). People are
recorded per session as well as per thread, which is stricter than per thread alone.

The tracking follows sessions and threads, not a model's memory: something Tien asks
today could resurface through a paddler's memory in an unrelated session later.
`per-thread` paddlers keep that boundary cleanest.

### Follow-ups

- **Voice notes.** Transcribe Telegram voice messages to text (a turnstile job on
  bifrost's GPU, or CPU) before they reach the paddler. They arrive as audio files now.
- **Thread routing without topics**, if topics prove insufficient (see
  [Threads are topics](#threads-are-topics)).

## ntfy

[ntfy](https://ntfy.sh) is an open-source publish/subscribe push service. A server
publishes with one HTTP request (`curl -d "message" https://ntfy.example/topic`), and the
ntfy phone app shows a notification for every topic it subscribes to. Messages can carry
a title, priority, tags, a click-through URL, and action buttons; an action button can
send an HTTP request back. It can be self-hosted (for example on outpost) with
access control. It is a push channel, not a conversation: good for "your answer is ready"
alongside Gemini or the web UI, not for talking to the broker.
