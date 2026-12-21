# Shared inference

Tandem hosts can share model endpoints over federation. A host that has an
embedding model (a GPU behind an OpenAI-compatible proxy, an NPU server on a
laptop) declares it once in its own `config.yml`; any other host in the fleet
that is allowed to use it can ask for embeddings without holding the endpoint's
URL or credentials.

The first consumer is semantic session search (embedding history entries).
Chat completion models are routed the same way. Later phases: an
OpenAI-compatible `/v1` HTTP surface on the daemon for agents and scripts,
streaming chat replies across hosts, and moving the `languageModel`,
auto-title and voice clients onto the same router.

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
```

- `model` is the identity every host uses to ask for the model. Vectors from
  different models (or different builds of one model) are not comparable, so
  the router never substitutes one model for another.
- `endpoint` is the full URL of an OpenAI-compatible `/v1/embeddings` route
  (`embeddings`) or `/v1/chat/completions` route (`chat`). An embedding model
  and a chat model with the same ID are different models.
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

Remote requests travel as ordinary federation commands, so they reuse the
tunnel's routing through intermediate hosts, origin attribution, and
per-command timeouts. A host serves `inference_embed` only from its own
providers; it never relays an inference request onward on its own.

The federation access policy requires no level for the inference commands:
whether a host may use a model is the model's `shareWith`, not the host-wide
policy, so sharing a GPU does not also grant viewing transcripts.

A host can only route to hosts in its fleet view. A parent always sees its
descendants, but a child sees its parent and the parent's other branches only
when their access policy grants it `view` (`settings.federation.access`). Until
inference sharing is carried in the fleet view itself, a child using its
parent's model needs that grant.

## Limits and wire format

- At most 256 texts and 4 MiB of input text per request.
- Vectors cross the tunnel as base64 little-endian float32, one string per
  input, in input order.
- Remote embedding calls time out after 2 minutes; remote chat calls after
  10 minutes.
- A chat request body is at most 16 MiB.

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
transcript reuses existing vectors. `search_sessions` then fuses full-text and
semantic hits with reciprocal-rank fusion; the Resume palette marks hits found
only by meaning with "similar meaning". If the query cannot be embedded within
3 seconds, search returns full-text results alone.

The first backfill on a CPU-only host can take a while. Its progress (entries
embedded out of total, rate, ETA, provider, and the last error) is shown in
the host's utilization modal, polled with `embedding_status`.

`settings.inference.semanticSearch: false` or `TANDEM_SEMANTIC_SEARCH=off`
turns the indexer and the builtin embedder off. It is on by default.

## Privacy

Embedding input is transcript text. It leaves the host only for a host that
has explicitly shared the model, over the authenticated federation tunnel; use
TLS or a private network such as Tailscale between hosts. The endpoint itself
may log requests (turnstile's console keeps prompt history), so check the
endpoint's logging before pointing transcript embeddings at it.
