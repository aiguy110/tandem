// Registers the "tandem" provider in omp sessions Tandem launches, so their
// model picker lists the chat models served anywhere in the Tandem fleet.
// Tandem passes this file to `omp acp` with -e and gives each session its own
// TANDEM_INFERENCE_URL and TANDEM_INFERENCE_KEY; outside Tandem it does nothing.
//
// The daemon's /v1/models lists embedding and chat models together and adds a
// nonstandard `kind`; only chat models become omp models.

interface TandemModel {
	id: string;
	kind?: string;
	hosts?: string[];
}

// /v1/models does not report limits; these are conservative defaults.
const CONTEXT_WINDOW = 128_000;
const MAX_TOKENS = 16_384;

export default function tandemInference(pi: {
	registerProvider(name: string, config: Record<string, unknown>): void;
}): void {
	const baseUrl = process.env.TANDEM_INFERENCE_URL;
	const key = process.env.TANDEM_INFERENCE_KEY;
	if (!baseUrl || !key) return;

	pi.registerProvider("tandem", {
		baseUrl,
		apiKey: key,
		api: "openai-completions",
		fetchDynamicModels: async (apiKey: string | undefined) => {
			const res = await fetch(`${baseUrl}/models`, {
				headers: { Authorization: `Bearer ${apiKey ?? key}` },
			});
			if (!res.ok) throw new Error(`Tandem /v1/models: HTTP ${res.status}`);
			const body = (await res.json()) as { data?: TandemModel[] };
			return (body.data ?? [])
				.filter(model => model.kind === "chat")
				.map(model => ({
					id: model.id,
					name: model.hosts?.length ? `${model.id} (${model.hosts.join(", ")})` : model.id,
					api: "openai-completions",
					reasoning: false,
					input: ["text"],
					cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
					contextWindow: CONTEXT_WINDOW,
					maxTokens: MAX_TOKENS,
				}));
		},
	});
}
