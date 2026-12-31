// Tandem embeddings sidecar. Serves a sentence-embedding model on this host's
// CPU over a Unix socket with an OpenAI-shaped /v1/embeddings endpoint. Tandem
// starts it on demand and closes its stdin to stop it.
//
// Env: TANDEM_EMBEDDER_SOCKET (socket path), TANDEM_EMBEDDER_MODEL_DIR (model
// directory in transformers.js layout, an ONNX export whose forward pass
// returns a pooled `sentence_embedding`), TANDEM_EMBEDDER_THREADS (CPU
// threads).
import { AutoModel, AutoTokenizer, env, type Tensor } from "@huggingface/transformers";
import { basename, dirname } from "node:path";
import { unlinkSync } from "node:fs";

const socket = process.env.TANDEM_EMBEDDER_SOCKET;
const modelDir = process.env.TANDEM_EMBEDDER_MODEL_DIR;
if (!socket || !modelDir) {
  console.error("embedder: TANDEM_EMBEDDER_SOCKET and TANDEM_EMBEDDER_MODEL_DIR are required");
  process.exit(2);
}
const threads = Number(process.env.TANDEM_EMBEDDER_THREADS) || 4;

// Inputs longer than this many tokens are truncated; callers chunk text well
// below it.
const maxTokens = 2048;
// Texts run in small padded batches, shortest first, so one long text does
// not pad a whole request to its length.
const batchSize = 8;

env.allowRemoteModels = false;
env.localModelPath = dirname(modelDir) + "/";
const modelId = basename(modelDir);

const started = performance.now();
const tokenizer = await AutoTokenizer.from_pretrained(modelId);
// fp32: this model's activations overflow float16.
const model = await AutoModel.from_pretrained(modelId, {
  dtype: "fp32",
  session_options: { intraOpNumThreads: threads },
});
console.error(`embedder: model loaded in ${Math.round(performance.now() - started)}ms`);

// A request is split into micro-batches. Inference is not reentrant, so one
// micro-batch runs at a time, always from the request with the fewest texts
// left: a one-text search query runs next even while a large backfill request
// is in progress.
type Job = {
  texts: string[];
  order: number[]; // text indexes, shortest first
  next: number;
  out: number[][];
  tokens: number;
  resolve: (v: { vectors: number[][]; tokens: number }) => void;
  reject: (e: unknown) => void;
};
const jobs: Job[] = [];
let running = false;

function embed(texts: string[]) {
  const { promise, resolve, reject } = Promise.withResolvers<{ vectors: number[][]; tokens: number }>();
  const order = texts.map((_, i) => i).sort((a, b) => texts[a].length - texts[b].length);
  jobs.push({ texts, order, next: 0, out: new Array(texts.length), tokens: 0, resolve, reject });
  if (!running) void drain();
  return promise;
}

async function drain() {
  running = true;
  while (jobs.length > 0) {
    let pick = 0;
    for (let i = 1; i < jobs.length; i++) {
      if (jobs[i].order.length - jobs[i].next < jobs[pick].order.length - jobs[pick].next) pick = i;
    }
    const job = jobs[pick];
    const batch = job.order.slice(job.next, job.next + batchSize);
    try {
      const inputs = tokenizer(
        batch.map((i) => job.texts[i]),
        { padding: true, truncation: true, max_length: maxTokens },
      );
      const { sentence_embedding } = (await model(inputs)) as { sentence_embedding: Tensor };
      const rows = sentence_embedding.tolist() as number[][];
      batch.forEach((i, row) => {
        job.out[i] = rows[row];
      });
      for (const real of inputs.attention_mask.data) job.tokens += Number(real); // not padding
      job.next += batch.length;
      if (job.next >= job.order.length) {
        jobs.splice(jobs.indexOf(job), 1);
        job.resolve({ vectors: job.out, tokens: job.tokens });
      }
    } catch (err) {
      jobs.splice(jobs.indexOf(job), 1);
      job.reject(err);
    }
  }
  running = false;
}

try {
  unlinkSync(socket);
} catch {}

Bun.serve({
  unix: socket,
  async fetch(req) {
    const url = new URL(req.url);
    if (req.method === "GET" && url.pathname === "/health") {
      return new Response("ok");
    }
    if (req.method === "POST" && url.pathname === "/v1/embeddings") {
      let body: { input?: string | string[] };
      try {
        body = await req.json();
      } catch {
        return Response.json({ error: { message: "invalid JSON" } }, { status: 400 });
      }
      const input = typeof body.input === "string" ? [body.input] : body.input;
      if (!Array.isArray(input) || input.length === 0 || input.some((t) => typeof t !== "string")) {
        return Response.json({ error: { message: "input must be a string or a non-empty array of strings" } }, { status: 400 });
      }
      try {
        const { vectors, tokens } = await embed(input);
        return Response.json({
          object: "list",
          model: modelId,
          data: vectors.map((embedding, index) => ({ object: "embedding", index, embedding })),
          usage: { prompt_tokens: tokens, total_tokens: tokens },
        });
      } catch (err) {
        console.error("embedder: inference failed:", err);
        return Response.json({ error: { message: String(err) } }, { status: 500 });
      }
    }
    return new Response("not found", { status: 404 });
  },
});
console.error(`embedder: listening on ${socket}`);

// Tandem holds our stdin open; EOF means the daemon stopped or released us.
for await (const _ of Bun.stdin.stream()) {
}
try {
  unlinkSync(socket);
} catch {}
process.exit(0);
