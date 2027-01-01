# Shared inference

Tandem hosts can share model endpoints over federation. A host that has an
embedding model (a GPU behind an OpenAI-compatible proxy, an NPU server on a
laptop) declares it once in its own `config.yml`; any other host in the fleet
that is allowed to use it can ask for embeddings without holding the endpoint's
URL or credentials.

The first consumer is semantic session search (embedding history entries).
Chat completion models are routed the same way, and the daemon serves both on
an OpenAI-compatible `/v1` HTTP surface for agents, scripts and outside tools.
Decision models are shared too, for [turn triage](turn-triage.md) and for scripts,
which reach them at `/v1/systemone`.
The [Inference page](#inference-page) shows which model each feature uses on a host,
and [Usage](#inference-usage) shows what Tandem and its agents used over time.
Later phases: streaming chat replies across hosts, and moving the
`languageModel`, auto-title and voice clients onto the same router.

## Configuration

```yaml
settings:
  inference:
    embeddings:
      - model: embeddinggemma-300m          # fleet-wide model ID; exact match only
        endpoint: http://gpu-box:8080/v1/embeddings
        apiKey: ""                          # stays on this host; never crosses the tunnel
        endpointModel: embeddinggemma       # optional: the name the endpoint expects
        shareWith: [ancestors, "laptop-*"]  # hosts that may use it; empty = this host only
    chat:
      - model: qwen3-30b                    # same fields; endpoint is a /v1/chat/completions URL
        endpoint: http://gpu-box:8080/v1/chat/completions
        shareWith: ["*"]
    decisions:
      - model: elephant-1                   # same fields; endpoint is a /v1/systemone URL
        endpoint: http://gpu-box:8080/v1/systemone
        shareWith: ["laptop-*"]
```

- `model` is the identity every host uses to ask for the model. Vectors from
  different models (or different builds of one model) are not comparable, so
  the router never substitutes one model for another.
  Some IDs have a use of their own: the
  [default notification policy](notification-policy.md#the-default-policy) writes its
  summaries with the chat model `turn-summary`.
- `endpoint` is the full URL of an OpenAI-compatible `/v1/embeddings` route
  (`embeddings`) or `/v1/chat/completions` route (`chat`), or of a
  `/v1/systemone` route (`decisions`). Models of different kinds with the same
  ID are different models.
- `headers` (optional) is a map of extra headers sent with every request to the
  endpoint. `Content-Type` and, when `apiKey` is set, `Authorization` can't be
  overridden. A proxy such as turnstile takes its options this way; see
  [turn triage](turn-triage.md#letting-turnstile-pick-a-local-or-hosted-model).
  If the reply has turnstile's `X-Turnstile-Served-By` header, its value is
  added to the provider name in logs and results.
- `billing` (optional) says how the endpoint charges, for [call records](#billing).
- `price` (optional) supplies [rates for usage estimates](#prices).
- `shareWith` entries are host-ID globs (`path.Match` syntax), `*`, or
  `ancestors`, matched against the requesting host's stable ID. Sharing is
  opt-in per model.

## Routing

Each daemon has one `inference.Router`:

1. `Embed(ctx, model, texts)` uses a local provider for `model` when this
   host has one.
2. Otherwise it asks connected hosts which models they share with it
   (`list_inference_models`, cached for a minute) and sends the batch to the
   nearest host (fewest hops) offering exactly `model` (`inference_embed`).
3. Otherwise it uses this host's builtin CPU provider for `model`, if any.
4. With no provider anywhere, it fails with `ErrModelUnavailable`.

A provider that fails is skipped for 30 seconds, so a GPU box going offline
falls through to the next choice instead of stalling every batch.

`Chat(ctx, request)` takes an OpenAI Chat Completions request body and
forwards it unchanged except for `model` (rewritten to `endpointModel`) and
the streaming switches, so tools, response formats and sampling options reach
the endpoint as sent. It tries this host's chat endpoints, then the nearest
host sharing the model (`inference_chat`); there is no builtin chat model.
A 4xx answer other than 408/429 is the request's fault: it is returned with
the endpoint's status and body and never fails over or marks the provider
down. A local endpoint streams when the request asks to; a reply from another
host is generated completely, then crosses the tunnel in one piece, within 10
minutes.

`Decide(ctx, request)` does the same for a `/v1/systemone` request body
(`inference_decide`), which always gets a complete reply. OpenAI-style
`/v1/decisions` endpoints use a different format and don't work here.

`inference_chat` and `inference_decide` carry the requester's remaining time as
`timeoutMs`. The serving host stops waiting for its endpoint then, so an
abandoned request does not stay in a GPU queue.

Remote requests travel as ordinary federation commands, so they reuse the
tunnel's routing through intermediate hosts, origin attribution, and
per-command timeouts. A host serves `inference_embed` only from its own
providers; it never relays an inference request onward on its own.

The federation access policy requires no level for the inference commands:
whether a host may use a model is the model's `shareWith`, not the host-wide
policy, so sharing a GPU does not also grant viewing transcripts.

A host can only route to hosts in its fleet view. A parent always sees its
descendants, and a direct child always sees its parent unless the parent's
access policy says `none`. So one host can hold an endpoint for itself and its
children. A child sees its parent's other branches, and hosts above its parent,
only when their access policy grants it `view` (`settings.federation.access`).

`shareWith` limits who may use a model, not where a host sends its requests: a
request goes to any visible host sharing a model with that ID. Give a model its
own ID to keep requests away from another host's model.

## Limits and wire format

- At most 256 texts and 4 MiB of input text per request.
- Vectors cross the tunnel as base64 little-endian float32, one string per
  input, in input order.
- Remote embedding calls time out after 2 minutes; remote chat and decision
  calls after 10 minutes at most.
- A chat or decision request body is at most 16 MiB.

## HTTP API

The daemon's own listener (`http://<host>:7717/v1`) serves:

- `GET /v1/models`: every model this host can route to, local or shared by
  another host. Entries carry two nonstandard fields: `kind` (`embedding`,
  `chat` or `decision`) and `hosts` (`local` and/or the sharing hosts' names).
- `POST /v1/embeddings`: `input` is a string or an array of strings;
  `encoding_format` is `float` (default) or `base64`.
- `POST /v1/chat/completions`: the request body is passed to the routed
  endpoint unchanged apart from `model`. A local endpoint's streamed reply is
  relayed as it arrives. A remote reply is buffered on the serving host; when
  the request asked for `stream: true`, the daemon replays it as
  `chat.completion.chunk` events (content and tool calls in one delta, then
  the finish reason, then usage when `stream_options.include_usage` is set),
  each one JSON line, so model text can never end the stream early.
- `POST /v1/systemone`: asks a decision model questions about some text. This is
  the format of llama.cpp and turnstile, not OpenAI's; the body is passed on
  unchanged apart from `model`:

  ```json
  {"model": "elephant-1",
   "state": {"reply": "The build is green. Shall I deploy?"},
   "questions": {
     "needs_user": {"type": "noul", "instructions": "Does reply ask the user something?"},
     "topic": {"type": "choice", "instructions": "What is reply about?",
               "criteria": {"build": "Building or testing.", "other": "Anything else."}}}}
  ```

  The answer has the probability of yes for a `noul` question
  (`answers.needs_user.noul`), and the pick plus every option's probability for a
  `choice` (`answers.topic.choice`, `.probabilities`). `model` names the model that
  answered.

Errors use the OpenAI shape. An endpoint's own error status and body are
relayed; an unknown model is `404 model_not_found`; a malformed request is
`400`; a failure to reach any provider is `502`. Each request is logged with
the caller, model, provider, status and duration, never the prompt.

### Keys

Requests need `Authorization: Bearer <key>`. Accepted keys:

- **The daemon token** (`$TANDEM_HOME/token`).
- **Session keys.** Every agent session gets `TANDEM_INFERENCE_URL` (this
  daemon's `/v1`) and `TANDEM_INFERENCE_KEY` in its environment, as do its
  pty shells, agent terminals and automation script runs. A session key works
  only while its session is open; a run key only while its run is active.
  Both are derived from the daemon token, so rotating the token revokes them.
  Agent env configured in `config.yml` wins over these variables.
- **Named keys** for outside tools, which only reach `/v1`:

  ```sh
  tandem inference key create laptop-notebook   # prints the key once
  tandem inference key list                     # names, created, last used
  tandem inference key revoke laptop-notebook
  ```

  Only a hash of each named key is stored.

### omp

The shipped `omp` agent entry loads `runtime/omp/tandem-inference.ts` with
`-e`. In a session that has `TANDEM_INFERENCE_URL` and `TANDEM_INFERENCE_KEY`,
it registers a `tandem` provider whose models are the chat models from
`/v1/models`, so omp's model picker lists the fleet's chat models with no
`models.yml` changes. omp caches the list for two hours (`omp models refresh
tandem` refetches it). Context windows default to 128K tokens and output to
16K, because `/v1/models` does not report limits. A `config.yml` that
overrides `agents.omp.acp.args` must add the two arguments itself.

## Iroh peer inference

This is separate from the fleet inference router above. On the home host, grant an
active [Iroh host link](federation.md#host-links) the exact omp chat models it can use:

```yaml
settings:
  inference:
    peerModels:
      "<host-link-id>": [anthropic/claude-sonnet-4-6]
    ompCommand: omp
```

Use the pair's link ID, not the host name. The `host_links` browser command reports it
(as `links[].id`), or read it from the home database:

```sh
sqlite3 -readonly "${TANDEM_HOME:-$HOME/.tandem}/tandem.db" 'SELECT id, peerHost, state FROM host_links;'
```

With no `peerModels` entry the link has no inference access, regardless of its
federation permission level. `ompCommand` defaults to `omp` on the daemon's PATH;
it must support `auth-gateway serve --clients` and `auth-broker`. Restart the home
daemon after changing the grant. Unpairing shuts down the link's in-flight streams
and tunnels without a daemon restart.

On the linked host, an omp provider can point at that host's **own** daemon. For example,
add this to a private omp `models.yml`, and set `TANDEM_INFERENCE_KEY` in the client
environment to a local session key or named inference key:

```yaml
providers:
  home:
    transport: pi-native
    baseUrl: http://127.0.0.1:7717/peer-inference/<host-link-id>
    apiKey: TANDEM_INFERENCE_KEY
```

The link uses the same ID at both ends. Only the home's daemon holds the scoped gateway
token and provider credentials. The home gateway lists only granted models it can serve
with credentials in its broker; an unavailable model is not replaced by another model.
The connection streams replies and supports omp's delta tunnel for repeated turns.

The home records accepted omp broker usage reports in hourly Usage totals as
`peer-inference`, grouped by peer and model. The reports are already aggregated, so they
do not create individual rows in **Call records**. Use a private `OMP_CODING_AGENT_DIR`
on the linked host for these sessions; importing that transcript as an ordinary local omp
session would count its usage again.

## Builtin CPU embedder

When semantic search is on, each daemon registers a builtin provider for
`embeddinggemma-300m`: EmbeddingGemma 300M in fp32, run by a Bun sidecar
(`runtime/embedder`) that starts on first use. The model is downloaded once
under `$TANDEM_HOME`. It is the last resort: a configured endpoint or a shared
host is always tried first. The builtin provider is never shared with other
hosts.

## Semantic session search

Each host embeds its own history index; vectors never move between hosts.
A background indexer splits each history entry's prose into chunks (at most
8 per entry), embeds them in batches through the router, and stores the
vectors content-addressed by model and chunk text, so re-importing a
transcript reuses existing vectors. `search_sessions` lists semantic hits after
full-text ones, using reciprocal-rank fusion to favor entries found both ways;
the Resume palette marks hits found only by meaning with "similar meaning". If
the query cannot be embedded within 3 seconds, search returns full-text results
alone. Opening the palette readies the embedder ahead of the first search.

The query is compared with every vector in memory, which takes about 20 ms for
30,000 chunks. That is why there is no vector database.

The first backfill on a CPU-only host can take a while. Its progress (entries
embedded out of total, rate, ETA, provider, and the last error) is shown in
the host's utilization modal, polled with `embedding_status`.

`settings.inference.semanticSearch: false` or `TANDEM_SEMANTIC_SEARCH=off`
turns the indexer and the builtin embedder off. It is on by default.

## Privacy

Chat requests through `/v1` carry whatever the caller sends; like embeddings,
they leave the host only for a host that shares the routed model.

Embedding input is transcript text. It leaves the host only for a host that
has explicitly shared the model, over the authenticated federation tunnel; use
TLS or a private network such as Tailscale between hosts. The endpoint itself
may log requests (turnstile's console keeps prompt history), so check the
endpoint's logging before pointing transcript embeddings at it.

## Inference page

**Inference…** in the command palette shows, for one host, which model each feature uses: search
embeddings, session titles, voice preparation, speech, turn triage and the `/v1` API. Each
feature has its state (on, off, not configured, or an error), its settings, the providers it
tries in order, and the provider and model that last answered since the daemon started. The
last two can differ from the configured choice. Models under `settings.inference` are listed
with the hosts they are shared with.

Each value shows its setting's name and its source: an environment variable, `config.yml`,
another setting it is inherited from (triage can reuse the language model's key), or the
built-in default.

The daemon builds the page from a list of allowed fields. API keys show only as set or not set,
header names without values, and endpoint URLs without user info, path or query. Seeing another
host's page needs `view` access there, and a Tandem version that has the page.

The page is read-only. `config.yml` and the environment stay the only places these settings are
changed, so a value stored in the database never overrides the file silently. Editing would need
its own design.

## Call records

Every model call Tandem makes is recorded on the host that calls the endpoint, by
`internal/modelcall`: search embeddings, session titles, voice preparation, speech, turn triage,
and `/v1` requests from sessions, scripts, named keys and other hosts. The calls agent sessions
make themselves are [read from their transcripts](#agent-sessions).

Each call is a row in the `inference_calls` table: time, feature, caller (session, script run,
named key or other host), requested and served model, provider, billing, duration, outcome, HTTP
status, provider response ID, tokens by type, characters (speech only), and cost. It never has
request or response content or an error's text. Calls are kept for 30 days, and hourly totals
(`inference_hours`) for a year.

- **Tokens** come from the reply's `usage`. `inputTokens` leaves out cached tokens, which have
  their own columns, and `outputTokens` includes reasoning. What a reply doesn't report stays
  unknown (`NULL`), not zero. Tandem doesn't change a request to ask for usage, so a streamed
  reply has it only if the caller asked (`stream_options.include_usage`) or the endpoint always
  sends it.
- **Cost** comes from the provider's `usage.cost` (as OpenRouter reports it), or is estimated
  from known usage and list prices. `costSource` says which. Subscription usage displays
  only a list-price equivalent, never a provider-reported charge as subscription spend.
- **Retries and fallbacks** are separate calls with the same `requestId` and a rising `attempt`.
- **Requests served by another host** are counted there, under the feature name sent with the
  request. The requesting host keeps a link: a row with that host in `servedOn` and the same
  `requestId`, no tokens or cost, and no part in its totals.
- **A canceled stream** is recorded with whatever it had reported by then.

Recording happens in the background. If it can't keep up it drops calls and logs how many,
rather than delay one.

### Billing

`billing` is `local`, `subscription`, `extraUsage` (use past a plan's allowance, charged by the
token), `payPerUse`, or empty for unclassified. For Tandem's own calls, in order:

1. turnstile's `X-Turnstile-Served-By` on the reply: `cluster` is `local`, any other provider is
   `payPerUse`.
2. The endpoint's `billing` setting: `languageModel.billing`, `voice.ttsBilling`,
   `turnTriage.billing`, or `billing` on an entry under `settings.inference`.
3. `payPerUse` for `api.openai.com` and `openrouter.ai`, and for a reply that reports a cost.

Tandem's built-in models are always `local`. Any other endpoint is unclassified, so mark your own
model servers `billing: local`.

### Agent sessions

Harnesses call their providers directly, so the [history importers](history-importers.md) read the
calls from each harness's transcripts, and the host that has the transcripts records them.
Subagents, compaction and oh-my-pi's advisors are included. The feature is `agent`, the caller
kind is the agent's ID in the catalog, and the caller is the session's external ID, for a
subagent `<root session>/<agent>`. Other harnesses are recorded if their importer emits calls;
OpenCode's doesn't yet.

- **A call counts once.** Resumed, forked and re-imported transcripts repeat earlier calls, so
  each call has a key that is the same in every copy. `inference_agent_calls` keeps the keys as
  long as the hourly totals.
- **Past calls** are imported with the first scan. Calls older than 30 days go only into the
  hourly totals, and calls older than a year are left out.
- **The first recorded billing stays**, so a later login or plan change doesn't rewrite history.
- **Calls through this host's `/v1`** are recorded there. When the transcript has the same
  response ID, the `/v1` record is credited to the session instead of being stored twice.
- **Durations** are known only for oh-my-pi. For Claude Code and Codex they are 0.
- **Times** are when a reply was logged, for Claude Code and Codex.

| Harness | Cost | Billing |
|---|---|---|
| oh-my-pi | its own figure, at list price | what the call's record says (Tandem's fork writes it, including Anthropic's extra usage). Without that: `subscription` if the session pinned an account for the provider, since only OAuth accounts are pinned. |
| Claude Code | list price | `subscription` for calls before a usage-limit error that says extra usage wasn't in use, and for calls less than a day old when today's login is a Pro, Max or Team plan with extra usage off and no API key or other endpoint is configured. |
| Codex | OpenAI's list price | `subscription` when the rate limits logged with the call name a plan, unless a limit was used up and the account has credits, which may then have paid. |

A call the evidence doesn't settle is unclassified, never guessed. If you know how a provider
bills you, say so in the agent's `history.args`; it applies where the transcript has no answer:

```yaml
agents:
  omp:
    history:
      args: [--billing, "llama.cpp=local,openrouter=payPerUse"]
```

It affects only calls recorded after the change.

List prices are in `runtime/history/prices.json`, exported with their date from oh-my-pi's catalog
by `scripts/export-model-prices.ts <omp checkout>`. The cost is stored with the call, so a new list
doesn't change past costs. A model that isn't listed has no cost.

## Inference usage

Open **Inference… → Usage** for daily totals and a breakdown by feature or agent session,
model and provider. Choose a host or **All visible hosts**, and a window of 7, 30, 90 or 365
calendar days (UTC, including today). Calls are counted only on the serving host. Fleet totals
include only hosts that answer; the page lists unavailable hosts rather than counting them
as zero. A long breakdown shows the most active rows; the trend and section totals still
include every recorded call in the window.

The page includes [Tandem's calls](#call-records) and [imported agent calls](#agent-sessions),
including subagents and compaction where the harness records them. It does not read prompts
or responses.

### Three sections

Every call belongs to one section, by how it was billed, not by which harness or feature made it:

| Section | Holds | Money shown |
|---|---|---|
| **Local** | Tandem's built-in models, turnstile answers with `X-Turnstile-Served-By: cluster`, and endpoints marked `billing: local` in config | None. Calls, tokens and time only. |
| **Subscription** | Calls covered by a plan's included allowance | **Would have cost**: tokens at the provider's pay-per-use list price |
| **Pay-per-use** | API keys charged by the token, and extra usage or credits past a plan's allowance | **Cost**: reported or estimated |

Each section has its own total, and no figure adds hypothetical money to real money. Extra usage
is its own line under Pay-per-use, so the cost of running past a plan is visible. Subscription
fees are not shown, since Tandem doesn't know them. One session can appear in several
sections, for example when it passes its limit partway through.

Calls whose billing is unknown go in an **Unclassified** row, shown only when there are any, and
in no section's total. An unrecognized endpoint or a turnstile reply without a route
is unclassified, never assumed local.

### Prices

A cost is one of these, and the page says which:

- **Reported**: the provider returned the charge, as OpenRouter does.
- **Estimated**: tokens times a list price, with cache reads and writes priced separately. All
  subscription figures are estimates.
- **Unknown**: neither. The section shows how many of its calls have no known cost.

For Tandem's own calls, set `price` on a model under `settings.inference`, on
`settings.languageModel`, or on `settings.turnTriage`; speech uses `settings.voice.ttsPrice`.
Rates are USD per million units: `input`, `output`, `cacheRead`, `cacheWrite`, and
`characters` (speech). For example, `price: {input: 1, output: 5, cacheRead: 0.1}`.
Omitted rates are unknown; set a rate to `0` only when those units are free. Without an
override, Tandem looks up the provider and model in the exported list.

The cost is stored with each call, so price changes do not alter past totals. Older calls
without a recorded cost remain unknown. Missing usage is not zero.
