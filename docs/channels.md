# Channels: reaching Tandem from outside

**Status: planning (2026-12-13).** Nothing here is built. This collects what is known
about letting the user talk to Tandem (in practice, to the broker paddler) from a phone,
by voice or chat, and what Tandem needs to support it. The design principles are in
[`orchestration.md`](orchestration.md#channels-and-voice-later).

## Order

1. The user as a message endpoint in the daemon. **Built**: see
   [The user as an endpoint](agent-messaging.md#the-user-as-an-endpoint). The web UI shows
   agents' messages to the user as notification cards; it has no conversation view yet.
2. A Gemini spike: a small server on outpost with single-user OAuth, a `send` tool, and a
   read-only `check_replies` tool, used to answer the open questions below.
3. Telegram.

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
- **Fixed reply routing.** A reply goes back to the channel the thread came from, or to the
  user's chosen push channel. The model never picks the channel.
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

A Telegram bot is a full two-way chat: text, voice notes, inline buttons (for example,
approve or deny), and replies attached to a specific earlier message, which map naturally
onto threads. The bot can push replies as soon as they arrive. It runs as a small adapter
holding the bot token, polling or taking webhooks, and sending to the broker through the
same narrow credential. Pairing is by Telegram user ID.

What Telegram adds for this user, given that the web UI already runs on their phone:

- **Push notifications** when a reply or a decision is waiting.
- **Other people (aspiration).** Sharing a channel with someone who does not use the
  Tandem UI, for example the user's wife, so she can ask the broker or a paddler for
  something and get the answer back. This needs per-person pairing, an endpoint per
  person, and limits on which paddlers each person can reach; none of it is designed yet.

## ntfy

[ntfy](https://ntfy.sh) is an open-source publish/subscribe push service. A server
publishes with one HTTP request (`curl -d "message" https://ntfy.example/topic`), and the
ntfy phone app shows a notification for every topic it subscribes to. Messages can carry
a title, priority, tags, a click-through URL, and action buttons; an action button can
send an HTTP request back. It can be self-hosted (for example on outpost) with
access control. It is a push channel, not a conversation: good for "your answer is ready"
alongside Gemini or the web UI, not for talking to the broker.
