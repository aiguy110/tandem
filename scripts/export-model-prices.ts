// Writes runtime/history/prices.json, the list prices history importers use to
// estimate what a Claude Code or Codex call costs, from oh-my-pi's catalog:
//
//   bun scripts/export-model-prices.ts <oh-my-pi checkout>
//
// Calls already recorded keep the cost they were recorded with.
import { join, resolve } from "node:path";

const checkout = process.argv[2];
if (!checkout) throw new Error("usage: export-model-prices.ts <oh-my-pi checkout>");
const catalog = await import(resolve(checkout, "packages/catalog/src/models.ts"));

const providers: Record<string, Record<string, unknown>> = {};
for (const provider of ["anthropic", "openai", "openai-codex"]) {
  const models = (catalog.getBundledModels(provider) as Array<{ id: string; cost: unknown }>)
    .filter((model) => catalog.getModelPricingStatus(model) === "fixed")
    .sort((a, b) => a.id < b.id ? -1 : 1);
  providers[provider] = Object.fromEntries(models.map(({ id, cost }) => [id, cost]));
}
const path = join(import.meta.dir, "..", "runtime", "history", "prices.json");
const date = new Date().toISOString().slice(0, 10);
await Bun.write(path, `${JSON.stringify({ date, source: "oh-my-pi catalog, USD per million tokens", providers }, null, 1)}\n`);
console.log(Object.entries(providers).map(([name, models]) => `${name}: ${Object.keys(models).length} models`).join("\n"));
