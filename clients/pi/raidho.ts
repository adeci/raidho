// raidho for pi and omp: registers "raidho" (general/static/Codex/Grok) and
// "raidho-claude" (OAuth Claude with Claude Code shaping), whose models are
// the ones the key may use, each called in a format its upstream serves.
//
// Link this file into ~/.pi/agent/extensions/ or ~/.omp/agent/extensions/.
// Put the router's URL in ~/.config/raidho/url and a client key in
// ~/.config/raidho/key, or set RAIDHO_URL and RAIDHO_KEY.
import { createHash } from "node:crypto";
import { mkdirSync, readFileSync, renameSync, statSync, unlinkSync, utimesSync, writeFileSync } from "node:fs";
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

type Cost = {
	input: number;
	output: number;
	cacheRead: number;
	cacheWrite: number;
	longContext?: unknown;
	tiers?: unknown;
};

// A model as the hosts take it. pi needs every field; omp drops reference
// thinking/compat inheritance for custom provider names, so ompModels resolves
// omp's native policy and bundled metadata explicitly with sanitized endpoint flags.
type Model = {
	id: string;
	name: string;
	api: string;
	baseUrl: string;
	reasoning?: boolean;
	thinking?: unknown;
	thinkingLevelMap?: unknown;
	input?: string[];
	inputLimits?: unknown;
	cost?: Cost;
	promptCache?: unknown;
	remoteCompaction?: { api: string; enabled: boolean };
	contextWindow?: number;
	maxTokens?: number;
	compat?: Record<string, unknown>;
	omitMaxOutputTokens?: boolean;
};

type Wire = Pick<Model, "api" | "baseUrl">;
type WireFn = (m: Row) => Wire | undefined;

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

// Normalize trailing slashes and an accidental "/v1" suffix so users who copy
// an OpenAI base URL do not hit /v1/v1/....
const url = setting("RAIDHO_URL", "url")
	.replace(/\/+$/, "")
	.replace(/\/v1$/i, "")
	.replace(/\/+$/, "");
const key = setting("RAIDHO_KEY", "key");

// The last list, kept on disk keyed by url+key: pi starts without the network,
// and its print mode never gets it. A list older than maxAge is fetched again
// at a start, as raidho's own list follows its upstreams hourly.
const cacheHash = createHash("sha256").update(`${url}\0${key}`).digest("hex").slice(0, 16);
const cache = join(process.env.XDG_CACHE_HOME || join(homedir(), ".cache"), "raidho", `models-${cacheHash}.json`);
const maxAge = 3_600_000;
const recentWindow = 2_000;

function cached(): { rows: Row[]; age: number } | undefined {
	try {
		const rows: unknown = JSON.parse(readFileSync(cache, "utf8"));
		return Array.isArray(rows) ? { rows, age: Date.now() - statSync(cache).mtimeMs } : undefined;
	} catch {
		return undefined;
	}
}

function writeCache(rows: Row[]) {
	const tmp = `${cache}.${process.pid}.${Math.random().toString(36).slice(2)}.tmp`;
	try {
		mkdirSync(dirname(cache), { recursive: true });
		writeFileSync(tmp, JSON.stringify(rows));
		renameSync(tmp, cache);
	} catch {
		try {
			unlinkSync(tmp);
		} catch {
			// Ignore cleanup failure; next start will fetch again.
		}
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
	writeCache(body.data);
	return body.data;
}

// Share one GET /v1/models fetch across both registered providers.
let inflight: Promise<Row[]> | undefined;
let recent: { rows: Row[]; at: number } | undefined;
let initialPromise: Promise<Row[]> | undefined;
let failedInitialAt = 0;

function withAbort<T>(promise: Promise<T>, signal: AbortSignal): Promise<T> {
	if (signal?.aborted) return Promise.reject(signal.reason);
	return new Promise<T>((resolve, reject) => {
		const onAbort = () => reject(signal.reason);
		signal.addEventListener("abort", onAbort, { once: true });
		promise.then(
			value => {
				signal.removeEventListener("abort", onAbort);
				resolve(value);
			},
			err => {
				signal.removeEventListener("abort", onAbort);
				reject(err);
			},
		);
	});
}

async function fetchRows(signal: AbortSignal): Promise<Row[]> {
	if (signal?.aborted) return Promise.reject(signal.reason);
	if (recent && Date.now() - recent.at < recentWindow) return recent.rows;
	if (!inflight) {
		inflight = list(AbortSignal.timeout(10_000))
			.then(rows => {
				recent = { rows, at: Date.now() };
				return rows;
			})
			.finally(() => {
				inflight = undefined;
			});
	}
	return withAbort(inflight, signal);
}

// initialRows serves pi's no-network startup / print mode lazily, fetching
// once if the disk cache is missing or older than maxAge (unless PI_OFFLINE).
function initialRows(signal: AbortSignal): Promise<Row[]> {
	if (signal?.aborted) return Promise.reject(signal.reason);
	if (recent) return Promise.resolve(recent.rows);
	if (initialPromise) return withAbort(initialPromise, signal);
	const last = cached();
	if (process.env.PI_OFFLINE || (last && last.age <= maxAge) || Date.now() - failedInitialAt < maxAge) {
		return Promise.resolve(last?.rows ?? []);
	}
	const timeout = AbortSignal.timeout(last ? 1_500 : 3_000);
	initialPromise = fetchRows(timeout)
		.catch(() => {
			failedInitialAt = Date.now();
			touch();
			return last?.rows ?? [];
		})
		.finally(() => {
			initialPromise = undefined;
		});
	return withAbort(initialPromise, signal);
}

// wireGeneral routes non-OAuth-Claude models (Codex, Grok, and all static
// upstreams including static Anthropic Messages-only upstreams) with the real
// raidho client key. Chat comes before Responses per SPEC.md so dual-format
// static aggregators keep chat-only models working; Codex and Grok list only
// "responses" and still use openai-responses.
function wireGeneral(m: Row): Wire | undefined {
	if (m.owned_by === "claude") return undefined;
	if (m.formats.includes("chat")) return { api: "openai-completions", baseUrl: `${url}/v1` };
	if (m.formats.includes("responses")) return { api: "openai-responses", baseUrl: `${url}/v1` };
	if (m.formats.includes("messages")) return { api: "anthropic-messages", baseUrl: url };
	return undefined;
}

// wireClaude routes raidho's pooled OAuth Claude accounts through the
// "raidho-claude" provider, which supplies Claude Code shaping.
function wireClaude(m: Row): Wire | undefined {
	if (m.owned_by !== "claude") return undefined;
	return { api: "anthropic-messages", baseUrl: url };
}

// api.x.ai rejects reasoning.effort on Grok 3, 4.0, and 4.20 single-agent
// models, while accepting it on grok-4.20-multi-agent*, grok-4.3+ (except
// 4.20), and grok-5+ models that support reasoning.
function grokTakesEffort(m: Row): boolean {
	if (m.reasoning === false) return false;
	if (m.id.startsWith("grok-4.20-multi-agent")) return true;
	const match = /^grok-(\d+)(?:\.(\d+))?/.exec(m.id);
	if (!match) return false;
	const major = Number(match[1]);
	if (major >= 5) return true;
	if (major === 4 && match[2] !== undefined) {
		const minor = Number(match[2]);
		return minor >= 3 && minor !== 20;
	}
	return false;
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

function strippedIds(id: string): string[] {
	const out = [id];
	let rest = id;
	while (rest.includes("/")) {
		rest = rest.slice(rest.indexOf("/") + 1);
		if (rest) out.push(rest);
	}
	return out;
}

type OmpThinking = { unverified?: boolean; [key: string]: unknown };
type OmpPolicy = {
	thinking?: OmpThinking;
	compat?: Record<string, unknown>;
	catalog?: { promptCache?: unknown };
};
type OmpResolveModelPolicy = (spec: {
	id: string;
	provider: string;
	api: string;
	baseUrl: string;
	reasoning?: boolean;
}) => OmpPolicy;
type OmpBundledModel = {
	id: string;
	provider?: string;
	api?: string;
	reasoning?: boolean;
	thinking?: OmpThinking;
	compat?: Record<string, unknown>;
	promptCache?: unknown;
	cost?: Cost & { timeBased?: unknown };
};
type OmpCatalog = {
	resolveModelPolicy?: OmpResolveModelPolicy;
	getBundledModel?: (provider: string, id: string) => OmpBundledModel | undefined;
	getBundledModels?: (provider: string) => readonly OmpBundledModel[];
};

const OMP_STATIC_PROVIDERS = [
	"openai",
	"anthropic",
	"xai-oauth",
	"xai",
	"openai-codex",
	"google",
	"deepseek",
	"moonshot",
	"minimax",
	"mistral",
	"zai",
	"qwen-portal",
	"meta",
	"stepfun",
	"xiaomi",
] as const;

// Lazy-load omp's policy resolver and bundled catalog only when ompModels is
// called, so pi never attempts failing imports and future omp subpath changes
// degrade gracefully.
let ompCatalogPromise: Promise<OmpCatalog> | undefined;

function loadOmpCatalog(): Promise<OmpCatalog> {
	if (!ompCatalogPromise) {
		ompCatalogPromise = (async () => {
			const catalog: OmpCatalog = {};
			try {
				const mod = (await import("@oh-my-pi/pi-catalog/compat/resolve")) as {
					resolveModelPolicy?: OmpResolveModelPolicy;
				};
				if (typeof mod.resolveModelPolicy === "function") {
					catalog.resolveModelPolicy = mod.resolveModelPolicy;
				}
			} catch {
				// Older or future omp without this subpath falls back to bundled catalog / defaults.
			}
			try {
				const mod = (await import("@oh-my-pi/pi-ai")) as {
					getBundledModel?: OmpCatalog["getBundledModel"];
					getBundledModels?: OmpCatalog["getBundledModels"];
				};
				if (typeof mod.getBundledModel === "function") {
					catalog.getBundledModel = mod.getBundledModel;
				}
				if (typeof mod.getBundledModels === "function") {
					catalog.getBundledModels = mod.getBundledModels;
				}
			} catch {
				// Older or future omp without bundled catalog exports degrades cleanly.
			}
			return catalog;
		})();
	}
	return ompCatalogPromise;
}

function getOmpBundled(catalog: OmpCatalog, provider: string, id: string): OmpBundledModel | undefined {
	try {
		if (catalog.getBundledModel) return catalog.getBundledModel(provider, id);
		if (catalog.getBundledModels) return catalog.getBundledModels(provider).find(m => m.id === id);
	} catch {
		// Ignore lookup errors from future omp catalog changes.
	}
	return undefined;
}

function ompWireCompatible(bundledApi: string | undefined, wireApi: string): boolean {
	if (!bundledApi) return false;
	if (bundledApi === wireApi) return true;
	return bundledApi === "openai-codex-responses" && wireApi === "openai-responses";
}

function lookupOmpStaticBundled(
	catalog: OmpCatalog,
	id: string,
	wireApi: string,
): { bundled?: OmpBundledModel; matchedId?: string; provider?: string; wireCompatible: boolean } {
	const candidates = strippedIds(id);
	let fallback: { bundled: OmpBundledModel; matchedId: string; provider: string } | undefined;
	for (const candidate of candidates) {
		for (const provider of OMP_STATIC_PROVIDERS) {
			const hit = getOmpBundled(catalog, provider, candidate);
			if (!hit) continue;
			if (ompWireCompatible(hit.api, wireApi)) {
				return { bundled: hit, matchedId: candidate, provider, wireCompatible: true };
			}
			if (!fallback) fallback = { bundled: hit, matchedId: candidate, provider };
		}
	}
	return fallback ? { ...fallback, wireCompatible: false } : { wireCompatible: false };
}

function cleanCompat(raw: Record<string, unknown>): Record<string, unknown> | undefined {
	const out: Record<string, unknown> = {};
	let any = false;
	for (const [k, v] of Object.entries(raw)) {
		if (v !== undefined) {
			out[k] = v;
			any = true;
		}
	}
	return any ? out : undefined;
}

function resolveOmpPolicySafe(
	catalog: OmpCatalog,
	spec: { id: string; provider: string; api: string; baseUrl: string; reasoning?: boolean },
): OmpPolicy | undefined {
	if (!catalog.resolveModelPolicy) return undefined;
	try {
		return catalog.resolveModelPolicy(spec);
	} catch {
		return undefined;
	}
}

async function ompModels(rows: Row[], wireFn: WireFn): Promise<Model[]> {
	const catalog = await loadOmpCatalog();
	return rows.flatMap(m => {
		const w = wireFn(m);
		if (!w) return [];
		const model: Model = { id: m.id, name: m.display_name, ...w, ...facts(m) };

		let bundled: OmpBundledModel | undefined;
		let wireCompatible = false;
		let useBundledCompat = true;
		let policyTarget: { id: string; provider: string; api: string; baseUrl: string };

		if (m.owned_by === "claude") {
			bundled = getOmpBundled(catalog, "anthropic", m.id);
			wireCompatible = true;
			policyTarget = {
				id: m.id,
				provider: "anthropic",
				api: "anthropic-messages",
				baseUrl: "https://api.anthropic.com",
			};
		} else if (m.owned_by === "codex") {
			bundled = getOmpBundled(catalog, "openai-codex", m.id);
			wireCompatible = true;
			policyTarget = {
				id: m.id,
				provider: "openai-codex",
				api: "openai-responses",
				baseUrl: "https://chatgpt.com/backend-api",
			};
		} else if (m.owned_by === "grok") {
			bundled = getOmpBundled(catalog, "xai-oauth", m.id) ?? getOmpBundled(catalog, "xai", m.id);
			wireCompatible = true;
			policyTarget = {
				id: m.id,
				provider: "xai-oauth",
				api: "openai-responses",
				baseUrl: "https://api.x.ai/v1",
			};
		} else {
			const hit = lookupOmpStaticBundled(catalog, m.id, w.api);
			bundled = hit.bundled;
			wireCompatible = hit.wireCompatible;
			const candidates = strippedIds(m.id);
			const bareId = hit.matchedId ?? candidates[candidates.length - 1];
			// Keep provider "raidho" for static OpenAI-completions and OpenAI-responses
			// upstreams so host-native/OpenAI-only flags (moonshot/deepseek direct,
			// supportsObfuscationOptOut) and Anthropic-only modes never leak onto
			// arbitrary static upstreams.
			const staticProvider =
				w.api === "anthropic-messages" && wireCompatible && hit.provider ? hit.provider : "raidho";
			useBundledCompat = staticProvider !== "raidho";
			policyTarget = {
				id: bareId,
				provider: staticProvider,
				api: w.api,
				baseUrl: w.baseUrl,
			};
		}

		const policy = resolveOmpPolicySafe(catalog, {
			...policyTarget,
			reasoning: m.reasoning ?? bundled?.reasoning,
		});

		// Forward verified thinking config. When policy resolved cleanly, trust
		// policy.thinking (even if undefined, e.g. models that omit wire effort);
		// fall back to bundled.thinking only if resolveModelPolicy is unavailable.
		const thinking = policy
			? policy.thinking && !policy.thinking.unverified
				? policy.thinking
				: undefined
			: m.reasoning !== false && wireCompatible && bundled?.thinking && !bundled.thinking.unverified
				? bundled.thinking
				: undefined;
		if (thinking !== undefined) {
			model.thinking = structuredClone(thinking);
		}

		// Merge and sanitize compat flags per upstream.
		const bundledCompat = useBundledCompat && bundled?.compat ? bundled.compat : {};
		const policyCompat = policy?.compat ?? {};
		const mergedCompat: Record<string, unknown> = { ...bundledCompat, ...policyCompat };
		const hasResolvedCompat = Object.keys(mergedCompat).length > 0;

		if (m.owned_by === "claude") {
			if (hasResolvedCompat) {
				model.compat = cleanCompat({
					...mergedCompat,
					firstPartyProvider: false,
					officialEndpoint: false,
					supportsMessageThreads: false,
				});
			}
		} else if (m.owned_by === "codex") {
			// The ChatGPT backend refuses a cap on output tokens and is stateless.
			delete model.maxTokens;
			model.omitMaxOutputTokens = true;
			model.compat = cleanCompat({
				...mergedCompat,
				officialEndpoint: false,
				storeResponses: false,
			});
		} else if (m.owned_by === "grok") {
			if (hasResolvedCompat) {
				// Future unbundled Grok models (e.g. grok-5+) may not yet have an
				// xai-oauth wire rule enabling reasoning effort; preserve effort support
				// when grokTakesEffort(m) is true while keeping OMP's exact rule for known models.
				const grokCompat =
					!bundled && grokTakesEffort(m)
						? { ...mergedCompat, supportsReasoningEffort: true, omitReasoningEffort: false }
						: mergedCompat;
				model.compat = cleanCompat(grokCompat);
			} else if (!grokTakesEffort(m)) {
				model.compat = { supportsReasoningEffort: false };
			}
		} else if (hasResolvedCompat) {
			if (w.api === "anthropic-messages") {
				model.compat = cleanCompat({
					...mergedCompat,
					firstPartyProvider: false,
					officialEndpoint: false,
					supportsMessageThreads: false,
					...(policy ? {} : { signingEndpoint: false, supportsLongCacheRetention: false }),
				});
			} else {
				delete mergedCompat.signingEndpoint;
				delete mergedCompat.supportsLongCacheRetention;
				delete mergedCompat.firstPartyProvider;
				delete mergedCompat.supportsMessageThreads;
				model.compat = cleanCompat({
					...mergedCompat,
					officialEndpoint: false,
				});
			}
		}

		// Forward promptCache TTL metadata (restores 1h prompt caching on raidho-claude).
		const promptCache =
			policy?.catalog?.promptCache ?? (useBundledCompat ? bundled?.promptCache : undefined);
		if (promptCache !== undefined) {
			model.promptCache = structuredClone(promptCache);
		}

		// Declare Anthropic remote compaction endpoint for raidho-claude models
		// that support server compaction (activates declaresAnthropicCompactionEndpoint2).
		if (m.owned_by === "claude" && model.compat?.supportsServerCompaction === true) {
			model.remoteCompaction = { api: "anthropic-messages", enabled: true };
		}

		// Preserve longContext pricing tier from bundled catalog (and fall back
		// to bundled cost when raidho omits price).
		if (model.cost) {
			if (bundled?.cost?.longContext !== undefined && model.cost.longContext === undefined) {
				model.cost = { ...model.cost, longContext: structuredClone(bundled.cost.longContext) };
			}
		} else if (bundled?.cost) {
			const { timeBased: _ignored, ...rest } = bundled.cost;
			model.cost = structuredClone(rest);
		}

		return [model];
	});
}

// Lazy-load pi's builtin catalog only when piModels is actually called, so
// omp never wastes startup work attempting a failing dynamic import.
const PI_PROVIDERS = ["openai", "anthropic", "xai", "openai-codex"] as const;
let knownPromise: Promise<Map<string, Map<string, Model>>> | undefined;

function loadKnown(): Promise<Map<string, Map<string, Model>>> {
	if (!knownPromise) {
		knownPromise = (async () => {
			const known = new Map<string, Map<string, Model>>();
			try {
				// Only pi has this module, so the import cannot be static.
				const catalog: { getBuiltinModels(provider: string): readonly Model[] } = await import(
					"@earendil-works/pi-ai/providers/all"
				);
				for (const provider of PI_PROVIDERS) {
					const byId = new Map<string, Model>();
					for (const m of catalog.getBuiltinModels(provider)) {
						if (!byId.has(m.id)) byId.set(m.id, m);
					}
					known.set(provider, byId);
				}
			} catch {
				// A pi without that catalog gets raidho's facts and the defaults below.
			}
			return known;
		})();
	}
	return knownPromise;
}

function lookupKnown(known: Map<string, Map<string, Model>>, m: Row): Model | undefined {
	if (m.owned_by === "claude") return known.get("anthropic")?.get(m.id);
	if (m.owned_by === "codex") return known.get("openai-codex")?.get(m.id);
	if (m.owned_by === "grok") return known.get("xai")?.get(m.id);
	// Static models carry "<upstream>/" (or "<upstream>/<vendor>/"): strip
	// prefixes progressively so they still inherit pi's builtin defaults.
	for (const candidate of strippedIds(m.id)) {
		for (const provider of PI_PROVIDERS) {
			const hit = known.get(provider)?.get(candidate);
			if (hit) return hit;
		}
	}
	return undefined;
}

// pi describes the models it knows in its own catalog, which also holds how
// each one takes a thinking level. Capabilities, limits and prices come from
// raidho first, falling back to pi's catalog (matched by upstream provider,
// or by bare ID across builtin providers for static models).
// pi requires numeric maxTokens for context clamping; raidho strips
// max_output_tokens server-side in codex/prepare.go.
async function piModels(rows: Row[], wireFn: WireFn): Promise<Model[]> {
	const known = await loadKnown();
	return rows.flatMap(m => {
		const w = wireFn(m);
		if (!w) return [];
		const k = lookupKnown(known, m);
		const f = facts(m);
		const cost: Cost = f.cost
			? k?.cost?.tiers !== undefined
				? { ...f.cost, tiers: structuredClone(k.cost.tiers) }
				: f.cost
			: k?.cost
				? structuredClone(k.cost)
				: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 };
		// Only inherit promptCache when wire APIs match so static OpenAI-completions
		// proxies serving Claude IDs do not trigger Anthropic cache-warming requests.
		const promptCache = k && k.api === w.api ? k.promptCache : undefined;
		const model: Model = {
			id: m.id,
			name: m.display_name,
			...w,
			reasoning: f.reasoning ?? k?.reasoning ?? false,
			thinkingLevelMap: k?.thinkingLevelMap,
			input: f.input ?? k?.input ?? ["text"],
			...(k?.inputLimits !== undefined ? { inputLimits: structuredClone(k.inputLimits) } : {}),
			cost,
			...(promptCache !== undefined ? { promptCache: structuredClone(promptCache) } : {}),
			contextWindow: f.contextWindow ?? k?.contextWindow ?? 128_000,
			maxTokens: f.maxTokens ?? k?.maxTokens ?? 16_384,
			compat: k?.compat,
		};
		if (m.owned_by === "grok" && !grokTakesEffort(m)) {
			model.compat = { ...(k?.compat && typeof k.compat === "object" ? k.compat : {}), supportsReasoningEffort: false };
		}
		return [model];
	});
}

export default async function (host: { registerProvider(name: string, config: object): void }) {
	if (!url || !key) return;

	const register = (
		name: string,
		baseUrl: string,
		api: string,
		auth: { apiKey: string; headers?: Record<string, string> },
		wireFn: WireFn,
	) => {
		let cachedPi: Model[] | undefined;
		host.registerProvider(name, {
			name,
			baseUrl,
			api,
			...auth,
			models: [],
			// pi calls this, several times as it starts; omp calls fetchDynamicModels
			// and keeps its own copy for a day.
			refreshModels: async (ctx: Refresh) => {
				if (!ctx.allowNetwork) {
					const rows = await initialRows(ctx.signal);
					cachedPi = await piModels(rows, wireFn);
					return cachedPi;
				}
				try {
					const rows = await fetchRows(AbortSignal.any([ctx.signal, AbortSignal.timeout(10_000)]));
					cachedPi = await piModels(rows, wireFn);
				} catch (err) {
					if (!cachedPi || cachedPi.length === 0) {
						const disk = cached()?.rows;
						if (disk && disk.length > 0) {
							cachedPi = await piModels(disk, wireFn);
							return cachedPi;
						}
						throw err;
					}
				}
				return cachedPi;
			},
			fetchDynamicModels: async () => ompModels(await fetchRows(AbortSignal.timeout(10_000)), wireFn),
		});
	};

	register("raidho", `${url}/v1`, "openai-completions", { apiKey: key }, wireGeneral);
	register(
		"raidho-claude",
		url,
		"anthropic-messages",
		{
			// pi and omp format a request as Claude Code only when the key looks like
			// an Anthropic subscription token, so the placeholder triggers shaping
			// while the real client key travels in x-api-key.
			apiKey: "sk-ant-oat01-raidho",
			headers: { "x-api-key": key },
		},
		wireClaude,
	);
}
