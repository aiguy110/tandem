# Shared inference

Tandem hosts can share model endpoints over federation. A host that has an
embedding model (a GPU behind an OpenAI-compatible proxy, an NPU server on a
laptop) declares it once in its own `config.yml`; any other host in the fleet
that is allowed to use it can ask for embeddings without holding the endpoint's
URL or credentials.

The first consumer is semantic session search (embedding history entries).
Chat completions, and moving the `languageModel`, auto-title and voice clients
onto the same router, are later phases.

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
```

- `model` is the identity every host uses to ask for the model. Vectors from
  different models (or different builds of one model) are not comparable, so
  the router never substitutes one model for another.
- `endpoint` is the full URL of an OpenAI-compatible `/v1/embeddings` route.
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
3. With no provider anywhere, it fails with `ErrModelUnavailable`.

Remote requests travel as ordinary federation commands, so they reuse the
tunnel's routing through intermediate hosts, origin attribution, and
per-command timeouts. A host serves `inference_embed` only from its own
providers; it never relays an inference request onward on its own.

The federation access policy requires no level for the two inference
commands: whether a host may use a model is the model's `shareWith`, not the
host-wide policy, so sharing a GPU does not also grant viewing transcripts.

A host can only route to hosts in its fleet view. A parent always sees its
descendants, but a child sees its parent and the parent's other branches only
when their access policy grants it `view` (`settings.federation.access`). Until
inference sharing is carried in the fleet view itself, a child using its
parent's model needs that grant.

## Limits and wire format

- At most 256 texts and 4 MiB of input text per request.
- Vectors cross the tunnel as base64 little-endian float32, one string per
  input, in input order.
- Remote calls time out after 2 minutes.

## Privacy

Embedding input is transcript text. It leaves the host only for a host that
has explicitly shared the model, over the authenticated federation tunnel; use
TLS or a private network such as Tailscale between hosts. The endpoint itself
may log requests (turnstile's console keeps prompt history), so check the
endpoint's logging before pointing transcript embeddings at it.
