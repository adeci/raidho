// raidho for pi and omp: the provider "raidho", whose models are the ones the
// key may use, each called in a format its upstream serves.
//
// Link this file into ~/.pi/agent/extensions/ or ~/.omp/agent/extensions/.
// Put the router's URL in ~/.config/raidho/url and a client key in
// ~/.config/raidho/key, or set RAIDHO_URL and RAIDHO_KEY.
import { mkdirSync, readFileSync, statSync, utimesSync, writeFileSync } from "node:fs";
import { homedir } from "node:os";
import { dirname, join } from "node:path";

// A row of raidho's GET /v1/models. The price is USD per million tokens.
type Row = {
	id: string;
	display_name: string;
	owned_by: string;
	formats: string[];
	context_window: number | null;
	max_output_tokens: number | null;
	price: { input: number; output: number; cache_read: number; cache_write: number } | null;
	reasoning?: boolean;
	input?: string[];
};

// A model as the hosts take it. pi needs every field; omp fills in what is
// left out from its own catalog, by guesswork for a model it does not know.
type Model = {
	id: string;
	name: string;
	api: string;
	baseUrl: string;
	reasoning?: boolean;
	thinkingLevelMap?: unknown;
	input?: string[];
	cost?: { input: number; output: number; cacheRead: number; cacheWrite: number };
	contextWindow?: number;
	maxTokens?: number;
	compat?: unknown;
	omitMaxOutputTokens?: boolean;
};

// The part of pi's refresh context used here.
type Refresh = { allowNetwork: boolean; signal: AbortSignal };

const dir = join(process.env.XDG_CONFIG_HOME || join(homedir(), ".config"), "raidho");

function setting(env: string, file: string): string {
	const value = process.env[env];
	if (value) return value.trim();
	try {
		return readFileSync(join(dir, file), "utf8").trim();
	} catch {
		return "";
	}
}

const url = setting("RAIDHO_URL", "url").replace(/\/+$/, "");
const key = setting("RAIDHO_KEY", "key");

// The last list, kept on disk: pi starts without the network, and its print
// mode never gets it. A list older than maxAge is fetched again at a start,
// as raidho's own list follows its upstreams hourly.
const cache = join(process.env.XDG_CACHE_HOME || join(homedir(), ".cache"), "raidho", "models.json");
const maxAge = 3_600_000;

function cached(): { rows: Row[]; age: number } | undefined {
	try {
		const rows: unknown = JSON.parse(readFileSync(cache, "utf8"));
		return Array.isArray(rows) ? { rows, age: Date.now() - statSync(cache).mtimeMs } : undefined;
	} catch {
		return undefined;
	}
}

// touch dates the list now.
function touch() {
	try {
		const now = new Date();
		utimesSync(cache, now, now);
	} catch {
		// Without a file there is nothing to date.
	}
}

// Only Authorization carries the key here: with x-api-key raidho lists just
// the models served in Anthropic's format.
async function list(signal: AbortSignal): Promise<Row[]> {
	const res = await fetch(`${url}/v1/models`, { headers: { Authorization: `Bearer ${key}` }, signal });
	if (!res.ok) throw new Error(`raidho: GET /v1/models: HTTP ${res.status}`);
	const body: unknown = await res.json();
	if (!body || typeof body !== "object" || !("data" in body) || !Array.isArray(body.data)) {
		throw new Error("raidho: GET /v1/models: not a model list");
	}
	try {
		mkdirSync(dirname(cache), { recursive: true });
		writeFileSync(cache, JSON.stringify(body.data));
	} catch {
		// Without the file the next start fetches the list again.
	}
	return body.data;
}

// wire is the format a model is called in. Both hosts send Claude Code
// requests for this provider's Messages models, as raidho's Claude accounts
// require, so no other upstream is called through Messages: a model served in
// that format alone is left out.
function wire(m: Row): Pick<Model, "api" | "baseUrl"> | undefined {
	if (m.owned_by === "claude") return { api: "anthropic-messages", baseUrl: url };
	if (m.formats.includes("chat")) return { api: "openai-completions", baseUrl: `${url}/v1` };
	if (m.formats.includes("responses")) return { api: "openai-responses", baseUrl: `${url}/v1` };
	return undefined;
}

// omp sends reasoning.effort to Grok 4.3 to 4.19 and the 4.20 multi-agent
// model only: api.x.ai answers it with 400 on others, e.g. the 4.20
// reasoning model.
function grokTakesEffort(id: string): boolean {
	if (id.startsWith("grok-4.20-multi-agent")) return true;
	const minor = Number(/^grok-4\.(\d+)/.exec(id)?.[1]);
	return minor >= 3 && minor < 20 && !id.endsWith("reasoning");
}

// Facts is what raidho states about a model. Passing it on keeps a host from
// showing a model it does not know as free and without thinking or images.
type Facts = Pick<Model, "reasoning" | "input" | "cost" | "contextWindow" | "maxTokens">;

function facts(m: Row): Facts {
	const f: Facts = {};
	if (m.context_window) f.contextWindow = m.context_window;
	if (m.max_output_tokens) f.maxTokens = m.max_output_tokens;
	if (m.reasoning !== undefined) f.reasoning = m.reasoning;
	if (m.input) f.input = m.input;
	if (m.price) {
		f.cost = { input: m.price.input, output: m.price.output, cacheRead: m.price.cache_read, cacheWrite: m.price.cache_write };
	}
	return f;
}

function ompModels(rows: Row[]): Model[] {
	return rows.flatMap(m => {
		const w = wire(m);
		if (!w) return [];
		const model: Model = { id: m.id, name: m.display_name, ...w, ...facts(m) };
		// The ChatGPT backend refuses a cap on output tokens.
		if (m.owned_by === "codex") model.omitMaxOutputTokens = true;
		if (m.owned_by === "grok" && !grokTakesEffort(m.id)) model.compat = { supportsReasoningEffort: false };
		return [model];
	});
}

// pi describes the models it knows in its own catalog, which also holds how
// each one takes a thinking level. Limits and prices are raidho's.
async function piModels(rows: Row[]): Promise<Model[]> {
	const known = new Map<string, Model>();
	try {
		// Only pi has this module, so the import cannot be static.
		const catalog: { getBuiltinModels(provider: string): readonly Model[] } = await import(
			"@earendil-works/pi-ai/providers/all"
		);
		for (const provider of ["openai", "openai-codex", "anthropic", "xai"]) {
			for (const m of catalog.getBuiltinModels(provider)) known.set(m.id, m);
		}
	} catch {
		// A pi without that catalog gets the defaults below.
	}
	return rows.flatMap(m => {
		const w = wire(m);
		if (!w) return [];
		const k = known.get(m.id);
		const f = facts(m);
		return [
			{
				id: m.id,
				name: m.display_name,
				...w,
				reasoning: k?.reasoning ?? f.reasoning ?? false,
				thinkingLevelMap: k?.thinkingLevelMap,
				input: k?.input ?? f.input ?? ["text"],
				cost: f.cost ?? k?.cost ?? { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
				contextWindow: f.contextWindow ?? k?.contextWindow ?? 128_000,
				maxTokens: f.maxTokens ?? k?.maxTokens ?? 16_384,
				compat: k?.compat,
			},
		];
	});
}

export default async function (host: { registerProvider(name: string, config: object): void }) {
	if (!url || !key) return;
	// The list is fetched before the host goes on when the disk has none or
	// an old one, unless pi is offline. A router that does not answer is
	// asked again after another hour, not at every start.
	const last = cached();
	let rows = last?.rows;
	if (!process.env.PI_OFFLINE && (!last || last.age > maxAge)) {
		rows = await list(AbortSignal.timeout(last ? 1_500 : 3_000)).catch(() => {
			touch();
			return last?.rows;
		});
	}
	let forPi = await piModels(rows ?? []);

	host.registerProvider("raidho", {
		name: "raidho",
		baseUrl: `${url}/v1`,
		api: "openai-completions",
		// pi formats a request as Claude Code only when the key looks like an
		// Anthropic subscription token, so the key is a placeholder and the real
		// one travels in x-api-key, which raidho also reads.
		apiKey: "sk-ant-oat01-raidho",
		headers: { "x-api-key": key },
		models: [],
		// pi calls this, several times as it starts; omp calls the next one and
		// keeps its own copy for a day.
		refreshModels: async (ctx: Refresh) => {
			if (!ctx.allowNetwork) return forPi;
			try {
				forPi = await piModels(await list(AbortSignal.any([ctx.signal, AbortSignal.timeout(10_000)])));
			} catch (err) {
				if (forPi.length === 0) throw err;
			}
			return forPi;
		},
		fetchDynamicModels: async () => ompModels(await list(AbortSignal.timeout(10_000))),
	});
}
