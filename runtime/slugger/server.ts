// Tandem session-title sidecar. Serves a fine-tuned slug model over a Unix
// socket with an OpenAI-shaped chat completions endpoint. Tandem starts it on
// demand and closes its stdin to stop it.
//
// Env: TANDEM_SLUGGER_SOCKET (socket path), TANDEM_SLUGGER_MODEL_DIR (model
// directory in transformers.js layout), TANDEM_SLUGGER_THREADS (CPU threads).
import { AutoModelForCausalLM, AutoTokenizer, env, type Tensor } from "@huggingface/transformers";
import { basename, dirname } from "node:path";
import { unlinkSync } from "node:fs";

const socket = process.env.TANDEM_SLUGGER_SOCKET;
const modelDir = process.env.TANDEM_SLUGGER_MODEL_DIR;
if (!socket || !modelDir) {
  console.error("slugger: TANDEM_SLUGGER_SOCKET and TANDEM_SLUGGER_MODEL_DIR are required");
  process.exit(2);
}
const threads = Number(process.env.TANDEM_SLUGGER_THREADS) || 4;

env.allowRemoteModels = false;
env.localModelPath = dirname(modelDir) + "/";
const modelId = basename(modelDir);

const started = performance.now();
const tokenizer = await AutoTokenizer.from_pretrained(modelId);
const model = await AutoModelForCausalLM.from_pretrained(modelId, {
  dtype: "q4",
  session_options: { intraOpNumThreads: threads },
});
console.error(`slugger: model loaded in ${Math.round(performance.now() - started)}ms`);

type Message = { role: string; content: string };
// apply_chat_template(return_dict) and generate() are declared with loose
// union types; these are the shapes they return for this call pattern.
type ChatInputs = { input_ids: Tensor; attention_mask: Tensor };

async function complete(messages: Message[], maxTokens: number) {
  const inputs = tokenizer.apply_chat_template(messages, { add_generation_prompt: true, return_dict: true }) as unknown as ChatInputs;
  const out = (await model.generate({ ...inputs, max_new_tokens: maxTokens, do_sample: false })) as Tensor;
  const promptLength = inputs.input_ids.dims[1];
  const content = tokenizer.decode(out.slice(null, [promptLength, null]), { skip_special_tokens: true }).trim();
  return { content, usage: { prompt_tokens: promptLength, completion_tokens: out.dims[1] - promptLength } };
}

// Generation is not reentrant; run requests one at a time.
let queue: Promise<unknown> = Promise.resolve();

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
    if (req.method === "POST" && url.pathname === "/v1/chat/completions") {
      let body: { messages?: Message[]; max_tokens?: number };
      try {
        body = await req.json();
      } catch {
        return Response.json({ error: { message: "invalid JSON" } }, { status: 400 });
      }
      if (!Array.isArray(body.messages) || body.messages.length === 0) {
        return Response.json({ error: { message: "messages is required" } }, { status: 400 });
      }
      const maxTokens = Math.min(Math.max(Number(body.max_tokens) || 16, 1), 64);
      const run = queue.then(() => complete(body.messages!, maxTokens));
      queue = run.catch(() => {});
      try {
        const { content, usage } = await run;
        return Response.json({ choices: [{ message: { role: "assistant", content } }], usage });
      } catch (err) {
        console.error("slugger: generation failed:", err);
        return Response.json({ error: { message: String(err) } }, { status: 500 });
      }
    }
    return new Response("not found", { status: 404 });
  },
});
console.error(`slugger: listening on ${socket}`);

// Tandem holds our stdin open; EOF means the daemon stopped or released us.
for await (const _ of Bun.stdin.stream()) {
}
try {
  unlinkSync(socket);
} catch {}
process.exit(0);
