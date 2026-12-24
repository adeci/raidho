# raidho

A private LLM router for one operator's network. It pools subscription accounts, API keys and local model servers behind one endpoint, gives each machine, project or agent its own client key, and shows who used which model, how many tokens, and what it would cost.

## Principles

1. **Swap credentials, never impersonate.** Clients keep their own request shape. The router replaces the client key with an upstream credential and otherwise forwards what the client sent. The identity constants it presents itself (OAuth client ids, Codex `client_version`) live in one file.
2. **No protocol translation.** Each client calls a model in that model's native format.
3. **Observe, don't rewrite.** Usage is read from the response as it streams past. Body changes are limited to the per-upstream rules below.
4. **Live data over static sheets.** Model lists come from the upstreams, prices from models.dev.
5. **Small parts.** One Go binary, small packages, one SQLite file.

Non-goals: format translation, scheduling local models, public internet exposure, billing other people, plugin surfaces.

## Shape

```
cmd/raidho            serve and hash-password; every other command goes to internal/cli
internal/cli          the CLI, a client of the JSON API
internal/store        SQLite (ncruces/go-sqlite3), migrations by PRAGMA user_version
internal/capture      admin-only per-key payload capture SQLite store (zstd blob dedup)
internal/scrub        outbound secret detector and JSON redactor (HMAC placeholders)
internal/keys         client keys
internal/pool         accounts, health, cooldowns, session and key affinity
internal/upstream     claude, codex, grok, static; identity constants in ids.go
internal/proxy        route → account → forward → stream tap
internal/usage        token parsers per wire format
internal/catalog      live model lists
internal/prices       models.dev table, cost per attempt
internal/ledger       attempt rows, queries for the dashboard and CLI
internal/live         in-memory feed of in-flight and recent attempts
internal/metrics      Prometheus counters for /metrics
internal/web          viewer, admin, JSON API, embedded assets
nix/                  package, NixOS module, VM test
clients/pi            the extension that makes raidho a provider in pi and omp
```

## Access

- **Listener:** `127.0.0.1:<port>` behind a TLS reverse proxy on a private network, e.g. nginx on a tailnet as `raidho.example.com`.
- **Host and origin:** with one or more comma-separated hostnames configured, requests for any other `Host` except `localhost`, `127.0.0.1` and `::1` get 421; without one, the reverse proxy is trusted to route by name. Every route goes through `http.CrossOriginProtection`: cross-origin browser requests other than GET, HEAD and OPTIONS get 403. No CORS headers.
- **Client keys** (`/v1/*`, `/messages*`): `raidho_` + 32 bytes from the OS CSPRNG, hex. Only the SHA-256 is stored; the key is shown once. Accepted from `Authorization: Bearer` or `x-api-key`, either one. Each key has a name, created/revoked times, an optional dashboard hex color (`#RRGGBB`, exposed publicly for dots and charts, empty for auto palette), a cap on its requests in flight (default 16), the models it may use, an admin-only payload capture flag (off by default), and an admin-only secret scrubbing mode (`off`, `redact`, or `block`, `off` by default).
- **Key models:** a comma-separated list of `[!]UPSTREAM` or `[!]UPSTREAM/MODEL` rules, `MODEL` being the id the upstream lists and `*` matching any run of characters in either part, optionally prefixed with `!` to deny matching models. Rules are evaluated in order (last match wins): `*` alone (the default) allows every model; `!*` denies every model; a list starting with a specific `!` rule implicitly begins with `*` (e.g., `!grok`, `claude, !claude/claude-fable-*`, `*, !claude/*, claude/claude-haiku-5-5`). A model outside the rules gets what an unknown model gets, 404 `model_not_found`, and the ledger records `model_not_allowed`: on a 403, or on another code, harnesses retry, fall back to another provider or report a failed login. `GET /v1/models` lists only what the key allows, so a harness that discovers its models from the router sees exactly its key's.
- **Viewer** (`/`, `/api/*` GET): no login. Shows accounts by alias, never their e-mail, and never exposes per-key capture/scrub settings, payloads, or matched rule names.
- **Admin** (`/admin`, `/api/admin/*`): a password login page. The password's argon2id hash comes from the environment, a `*_FILE` path, or systemd `LoadCredential`; a login sets an HttpOnly, Secure, SameSite=Strict session cookie for 12 h; failed logins are throttled. The CLI uses a separate admin token (hash supplied the same way) as a Bearer.

## Client routes

| Route | Served by |
|---|---|
| `POST /v1/messages`, `/v1/messages/count_tokens`, `/messages*` | claude accounts; static upstreams listing `messages` |
| `POST /v1/responses` | codex and grok accounts; static upstreams listing `responses` |
| `POST /v1/chat/completions` | static upstreams listing `chat` |
| `GET /v1/models` | the models the key allows, each an OpenAI model object and an Anthropic one at once: `{id, object:"model", type:"model", created, created_at, display_name, owned_by, context_window, max_output_tokens, formats, price, reasoning, input}`. `owned_by` is the upstream, an undated model is dated the epoch, and each upstream's models come newest first. `price` is `{input, output, cache_read, cache_write}` in USD per million tokens at the base rate, `null` when no source prices the model and all zero when it costs nothing. `reasoning` (a boolean) and `input` (`["text"]` or `["text","image"]`) are left out when no source states them. Models an upstream hides from its own picker are not listed. Anthropic-style requests (`anthropic-version` or `x-api-key`) list only models that serve `messages` |

Model ids are unprefixed for claude, codex and grok (`claude-opus-5-5`, `gpt-6-sol`, `grok-4.7`) and `<upstream>/<id>` for static upstreams. An unknown id triggers one catalog refresh of the upstreams that serve that route (single-flight, at most once a minute), then 404.

## Upstreams

| Kind | Credential | Enrollment |
|---|---|---|
| `claude` | Claude subscription OAuth | PKCE paste-back: admin opens the authorize URL, pastes `code#state` |
| `codex` | ChatGPT OAuth | device code |
| `grok` | xAI OAuth (SuperGrok or X Premium+) | device code |
| `static` | base URL; auth `bearer`, `x-api-key` or `none`; formats (any of messages, responses, chat); price provider (a models.dev provider id, `free` for a server that costs nothing, or none: the prices the upstream lists itself) | form |

Each kind implements `Models`, `Admit` (the gate below), `Prepare` (inject the credential), `Classify` (response → outcome) and `Quota` (windows from response headers). OAuth kinds add `LoginStart`, `LoginFinish`, `Refresh` and `FetchQuota` (the usage endpoint).

**Forwarding.**
- Request headers: everything the client sent except credentials, hop-by-hop headers, `accept-encoding`, `cookie`, `forwarded`, `x-forwarded-*` and `x-real-ip`. Path and query unchanged, except that `/messages*` goes upstream as `/v1/messages*` and codex takes Responses at `<base>/codex/responses`.
- claude: body untouched. `oauth-2025-04-20` appended to `anthropic-beta` only if absent; `anthropic-version: 2023-06-01` only if absent.
- codex: body gets `store:false` and `max_output_tokens` is stripped. `Authorization` and `ChatGPT-Account-Id` injected. The client's `originator` and `User-Agent` pass through.
- grok: body untouched. `Authorization` injected; api.x.ai takes the token from any client. The client's `User-Agent` passes through.
- static: `model` becomes the id as the upstream lists it, without `<upstream>/`; streamed Chat gets `stream_options.include_usage:true` when absent.
- Response: status, body and every upstream header except hop-by-hop, `set-cookie`, `X-Raidho-Request-Id` and `X-Raidho-Scrubbed`, including `anthropic-ratelimit-unified-*`, `retry-after`, `x-should-retry`. The router adds `X-Raidho-Request-Id` (and `X-Raidho-Scrubbed: <hits>` when secrets were redacted).
- Errors the router makes itself use the route's native error envelope, with the message prefixed `raidho: `.

**Claude gate.** A request reaches a claude account only when `User-Agent` starts with `claude-cli/`, `x-app` starts with `cli`, and `system` has a block starting with `x-anthropic-billing-header:` or a Claude Code / Agent SDK identity line. `count_tokens` checks headers only. `anthropic-beta` is not checked. Others get 403 before any account is touched. The rule is a table test over requests recorded from the current Claude Code release: main turn, subagent, compaction, title, WebFetch, count_tokens.

**Gateway health probe.** Claude Desktop in third-party ("gateway") mode runs its chats through the Claude Code engine (which passes the gate), but periodically probes `POST /v1/messages` itself without Claude Code headers or `system` using the exact JSON body `{"model":"<id>","max_tokens":1,"messages":[{"role":"user","content":"."}]}` (also accepting `content` as `[{"type":"text","text":"."}]`). When a `POST /v1/messages` request is refused by a gate after key and model checks succeed and matches that exact shape with no extra or duplicate keys, raidho answers locally with HTTP 200 and a minimal Messages object (`id: "msg_raidho_probe_<request-id>"`, `content: [{"type":"text","text":"."}]`, `stop_reason: "max_tokens"`, zero usage) without touching any upstream account. It records one ledger row with `upstream=""`, `status=200`, `outcome=probe` (visible in `requests` and the live feed, excluded from traffic, usage, failure and rejection aggregates) and skips capture and scrubbing.

**Desktop direct title request.** On each new chat, Claude Desktop also attempts a direct one-shot `POST /v1/messages` request for session title generation without Claude Code headers (`{"model":"<id>","max_tokens":N,"system":"You write short session titles. Reply with only the tagged fields the prompt asks for.","messages":[{"role":"user","content":"..."}]}` with exact keys, string `system` and `content`, `1 <= max_tokens <= 8192`, body ≤ 64 KiB). When a gate-refused `POST /v1/messages` request matches this exact shape after key and model checks succeed, raidho still refuses it locally with HTTP 403 `permission_error` and `X-Should-Retry: false` (never forwarding it upstream; 403 avoids Desktop's `model_rejected` retry path and makes it fall back directly to spawning Claude Code for the title), records one ledger row with `upstream=""`, `status=403`, `outcome=rejected`, `error_code=client_fallback` (visible in `requests` and the live feed as a neutral fallback, excluded from traffic, usage, failure, and policy aggregates), increments `raidho_client_fallbacks_total{kind="desktop_title"}` without drift, and skips capture and scrubbing.

**Credentials.**
- Refresh on use within 5 min of expiry, single-flight per account. The rotated refresh token is committed (`synchronous=FULL`) before the new access token is used. The refresh grant sends no `scope`.
- Only a final OAuth error from the token endpoint sets `auth_error`: Claude's and Grok's `invalid_grant` (other OAuth errors count as drift), and for Codex the errors the Codex CLI treats as final. Network errors, 429 and 5xx change nothing; the request fails over.
- Grok's token endpoint is the one auth.x.ai's discovery document names, taken only on an https x.ai host.
- One process only. A restored `router.db` needs every OAuth account logged in again. No credential import.

## Routing

**Account choice:** (1) when a session id is present (`x-claude-code-session-id`, `metadata.user_id.session_id`, `prompt_cache_key`, `session-id`), the session's bound account for this upstream; (2) otherwise (stateless requests), the account this client key used last on this upstream; (3) least in-flight, breaking ties by most shared-window headroom (avoided accounts only when nothing else is ready). Each step requires the account healthy, not cooling for the model, and not already tried in this request. Session and key bindings commit once an upstream starts a 2xx response and live 24 h in memory.

**Failures:**

| Upstream result | Account | This request |
|---|---|---|
| 401 / 403 (Grok: 401, 400 "Incorrect API key"; Static: 401 only) | OAuth: one forced refresh and one retry on the same account (not a failover); still rejected → `auth_error`. Static: `auth_error` until the upstream is edited or the router restarts | fail over |
| 429, rejected shared window (Claude 5h/7d; Codex `usage_limit_reached`, `usage_not_included`; Grok out of credits, at its spending limit or without a subscription, as 403 or 429) | cooling until the reset: Claude `anthropic-ratelimit-unified-reset`, else the window's reset, else `retry-after`, else 30 min; Codex the later of `error.resets_at` and `retry-after`, else 30 min; Grok the later of `retry-after` and 30 min, which the next quota poll ends or extends to the window's reset | fail over |
| 429, only a model-scoped window rejected; Codex unsupported model; Grok 404 for a model the account lacks | cool (account, model); unsupported model for 1 h | fail over |
| 429 with `retry-after`, no rejected window | cooling for that long | fail over |
| 429 without rate-limit headers, `x-should-retry: false`, 400/404/413/422, policy refusals, Static 403, any other Grok 403 | none | return the upstream response |
| 529, 503, overload before the body | none | fail over |
| network error, other 5xx | none | fail over |

- Each account is tried at most once per request. When all tried accounts fail, the last upstream response is returned, or 502 when none answered.
- When every eligible account is cooling: 429, `Retry-After` in integer seconds until the earliest reset. With no eligible account at all: 503 with `X-Should-Retry: false` (retrying cannot recover until an account is enrolled, enabled, or re-authenticated).
- Streams are not held. A stream that ends with a capacity error before any output unbinds the session from that account and avoids the account for 2 min, so the client's own retry lands elsewhere.
- Rate limits and quota readings move an account only between healthy and cooling and never touch disabled, `auth_error` or deleted accounts. They never shorten a cooldown, except that a poll showing headroom ends one. Enable clears disabled and `auth_error` and keeps a cooling deadline.

**Quota:** read from response headers on live traffic and merged non-destructively into the stored snapshot (updating matching windows by canonical name, appending newly seen ones, and preserving poll-only windows such as Claude `7d_fable` and Codex `additional_rate_limits`, along with `plan` and `polled_at`). Full usage-endpoint polls replace the snapshot and persist `polled_at`; they run at enrollment, re-login, boot (skipping accounts whose persisted `polled_at` is still fresh), on admin refresh (`POST /api/admin/accounts/refresh-quota`, serialized with a 30 s per-account cooldown; per-account `POST /api/admin/accounts/{id}/refresh-quota` with a 15 s cooldown), and periodically every 5 min with ±25% per-account jitter (`3m45s..6m15s`) for healthy and cooling accounts (after a 10 min settle delay when cooling with a known reset, never for `Retry-After` cooldowns), plus early when quota is absent or a window's reset passed (with a 2 min retry guard). Multiple due accounts of the same upstream are paced sequentially (250 ms); 429 and other HTTP error responses are never retried and preserve the last-good snapshot, except a 401 with an unrefreshed token triggers one forced OAuth refresh (so revoked tokens surface `auth_error` promptly without letting a broken usage endpoint take down working inference) and a pre-response transport timeout/reset retries once after 500 ms. Claude window names are canonicalized across headers and `/api/oauth/usage` (`5h`, `7d`, `7d_<suffix>`, `5h_<suffix>`, and `7d_oi` → `7d_fable`, including dynamic scoped `limits[]` entries). Only shared windows drive cooling. Grok answers carry rate limits but no quota, so Grok windows come from the billing endpoint alone. Its weekly credits `7d` and monthly included quota `month` are shared windows that drive cooling at 100% (wallet-safe: an `on_demand` cap is shown as a non-shared window for visibility rather than burning paid overage after included quota is spent). Each product's share of the credits is a note. The Grok plan name is `subscription_tier_display` from the same host's `/v1/settings`, read with the quota.

## Models and prices

- **Models:** each upstream's own list (Claude `GET /v1/models`; Codex `GET <base>/codex/models?client_version=…`; Grok `GET <base>/v1/models`, leaving out image and video models, which have no price per output text token; static `GET <base>/v1/models`), unioned across accounts. Refreshed at boot, hourly, on a miss, and from admin, so a model an upstream drops leaves within the hour. Per-account entitlement is learned as model cooldowns. A failed refresh keeps the last list.
  - Limits, release dates, reasoning and image input come from the upstream where its list states them (Claude `capabilities`; Codex `supported_reasoning_levels` and `input_modalities`; Grok's image price and `reasoning_effort`), else from models.dev.
  - Codex models whose `visibility` is not `list` are hidden: routed, because the Codex CLI calls some itself, but left out of `/v1/models`.
  - A static row is read tolerantly, from the row or from an object in it (unlid keeps a model's facts in `unlid`): `context_window`, `max_input_tokens`, `context_length` or `max_model_len`; `max_output_tokens`, `max_tokens` or `max_output`; `supports_reasoning`; and a `pricing` object with `input_usd_per_m`, `output_usd_per_m` and `cached_input_usd_per_m`. Its `created` or `created_at` values are release dates only when they span more than a day: many servers put one constant or the time of the request there.
- **Prices:** `https://models.dev/api.json`, fetched at boot, every 6 h and when adding or editing an upstream whose price provider is not yet loaded, with `If-None-Match` (skipped when the configured provider set changes); every model belonging to a configured price provider is kept. A failed fetch keeps the last table and shows on the dashboard. Lookup: claude → `anthropic/<id>`, codex → `openai/<id>`, grok → `xai/<id>`, static → `<price provider>/<id>`; ids are lower-cased with a trailing `[...]` suffix dropped and fall back from dated snapshot suffixes (`-YYYYMMDD` or `-YYYY-MM-DD`) to the base model id. A model the provider lacks, and every model of an upstream without one, has the price its upstream lists (Grok's `*_token_price` fields, a static row's `pricing`).
- **Cost** is computed when an attempt's row is written and stored in micro-USD. Rows without a price store NULL and are repriced when one appears.
  - A context tier applies to the whole request when `input + cache_read + cache_write + cache_write_long` exceeds its size.
  - Long-TTL cache writes cost 2× input (Anthropic 1 h) or 2.5× input (OpenAI 12 h) at the applicable tier.
  - `service_tier` / `speed` select a mode price when models.dev lists one.
  - A `free` upstream costs $0. A model no source prices is unpriced, never free: it shows "—", its rows store NULL and the count of unpriced rows is shown with every total.
  - Subscription traffic is the API-equivalent cost, not what was billed.

## Ledger

One row per upstream attempt, plus one per request the router refuses after the key check (key cap, bad or oversized body, unknown model, model outside the key's rules, gate 403, pool saturated, no account, no upstream answered) and one per locally answered gateway health probe (`outcome=probe`) or expected client-fallback refusal (`error_code=client_fallback`), both excluded from traffic, usage, failure and rejection aggregates:

```
id, request_id, ts, key_id, session, route, upstream, account_id, model,
status, outcome (completed|failed|incomplete|truncated|client_closed|upstream_error|rejected|probe),
error_code, tier, duration_ms, ttft_ms, sticky (bound|key|new),
input, cache_read, cache_write, cache_write_long, output, reasoning, cost_micros,
scrub_hits, scrub_rules
```

- `input` is billed at the base rate and excludes cache reads and writes. `output` includes reasoning; `reasoning` is a subset, never priced separately. NULL when not reported.
- Anthropic: `message_start` usage overlaid by every field of the last `message_delta` usage; never summed. 5 m vs 1 h writes from `usage.cache_creation`. `end_turn`, `stop_sequence`, `tool_use`, `pause_turn`, and `compaction` stop reasons record `completed`; `max_tokens` records `incomplete`; `refusal` records `failed`.
- Responses: the terminal response's usage (`response.completed`, `.incomplete` or `.failed`); `input = input_tokens − cached_tokens − cache_write_tokens`. 30 m vs 12 h writes from `cache_write_tokens_details`.
- Chat: the final usage object; `input = prompt_tokens − cached_tokens`.
- `count_tokens` records no tokens.
- Request counts use `COUNT(DISTINCT request_id)`. Rows are kept 730 days by default (`--retention-days`).

## Capture

Optional per-key payload capture, off by default and strictly admin-only (never surfaced on `/api/keys`, `/`, or logs).

- **Per-key toggle:** enabled at creation (`POST /api/admin/keys` with `"capture": true`) or toggled live via `POST /api/admin/keys/{name}/capture` (`{"capture": true|false}`). Toggles apply immediately to new requests; requests already in flight keep their request-start snapshot. `GET /api/admin/keys` includes `"capture"`; public `GET /api/keys` never does.
- **Scope:** captures every upstream attempt (2xx streaming/non-streaming, non-2xx error bodies, and prepare/network/refresh failures) for keys with capture enabled, skipping `count_tokens`. Stores the client request body and credential-free headers (plus sanitized response headers stripping `Set-Cookie`, `anthropic-organization-id`, and `openai-organization`).
- **Storage (`<state-dir>/captures.db`):** separate 0600 SQLite database (WAL with 4000-page autocheckpoint, `auto_vacuum=INCREMENTAL`, `WITHOUT ROWID` blob references), written asynchronously by a single writer goroutine behind a 256 MiB byte-budgeted queue (overflows increment `raidho_capture_dropped_total`; responses are tapped up to 32 MiB on the hot path with zero allocation when capture is off). Requests are deduplicated at element granularity (`system[]`, `tools[]`, `messages[]`/`input[]`, plus recursive base64 attachments) into content-addressed zstd blobs, with an in-memory 16,384-entry committed blob-hash cache (cleared on prune and self-healing on foreign-key miss) to skip redundant zstd compression and blob inserts across multi-turn conversations; raw wire responses/SSE are stored compressed and assembled on read (`show`/`export`, with `?raw=1` optionally including the raw stream).
- **Retention:** pruned daily alongside the ledger via `--capture-retention-days` (default `90`, `0` disables age expiry) and `--capture-max-gb` (default `0`, unlimited; measured by live SQLite pages), or on demand via `POST /api/admin/captures/prune`. Excluded from `router.db` backups.
- **Admin API:** `GET /api/admin/captures` (paginated summaries filtered by `key`, `model`, `session`, `request_id`, `outcome`, `from`, `to`, `since`, `before`, `limit`), `GET /api/admin/captures/{id}` (numeric capture ID or all attempts for a `request_id`, optional `?raw=1`), `GET /api/admin/captures/stats`, `GET /api/admin/captures/export` (streaming NDJSON with keyset pagination and optional `?raw=1`), `POST /api/admin/captures/prune`.

## Secret Scrubbing

Optional per-key outbound secret detection and redaction, `off` by default, running synchronously after `parseBody` + `Admit` and before upstream `Prepare` or `captures.db` capture across all inference routes (including `/v1/messages/count_tokens`).

- **Modes:** `off` (default), `redact` (recommended for coding agents), or `block`. Configured per key at creation (`POST /api/admin/keys` with `"scrub"`) or updated live via `POST /api/admin/keys/{name}/scrub` (`{"scrub": "off"|"redact"|"block"}`). Toggles apply immediately to new requests; changing a key's scrub output mid-session busts prompt caches once and may require `/clear` on Claude thinking sessions.
- **Irreversible deterministic placeholders:** in `redact` mode, matched secrets are spliced at raw JSON byte offsets (no `json.Marshal` re-encoding, preserving escapes and surrogates; zero-copy identity on clean bodies) as `[REDACTED:<rule>:<8hex>]` using `HMAC-SHA256(key, key_id || 0x00 || rule || 0x00 || secret)[:4]`. No response rehydration and no plaintext secret vault; both upstreams and `captures.db` receive only the scrubbed bytes. Redacted responses carry `X-Raidho-Scrubbed: <hits>` (stripped from upstream headers so upstreams cannot spoof it).
- **Master key (`<state-dir>/scrub.key`):** 32-byte key auto-created atomically with mode `0600` (64 hex chars), overridable via `RAIDHO_SCRUB_HMAC_KEY` (64 hex chars), `RAIDHO_SCRUB_HMAC_KEY_FILE` (32 raw bytes or 64 hex chars), or systemd `LoadCredential` (`scrub_hmac_key`). Boot fails closed if the key file is malformed or group/world-readable.
- **Blocking and errors:** `block` mode (or an unrewritable finding in a JSON object key under `redact` mode) rejects with HTTP `400` (`secret_blocked`) and `X-Should-Retry: false` so SDKs do not retry; the message carries only hit count, sorted rule IDs, and `request_id` (never secret values). Body inspection failures return HTTP `400` (`scrub_error`) with `X-Should-Retry: false`. Blocked requests write a `rejected` ledger row (`upstream=""`) and live event without forwarding upstream or capturing.
- **Skip zones:** never scanned, rewritten, or blocked — Anthropic `thinking`, `signature`, `redacted_thinking.data`, base64 `source.data` (non-text media types); Responses `reasoning.encrypted_content`, `input_image` `data:...;base64,`, `input_file.file_data`; Chat `image_url` `data:...;base64,`. Skip zones (and captures of them) can still hold raw text; image/PDF OCR is a non-goal.
- **Rules and config:** built-in Tier-1 rulepack (44 rules on by default; `generic_env_secret` opt-in off by default), customizable via `--scrub-config` / `RAIDHO_SCRUB_CONFIG` JSON (`disable_rules`, `enable_rules`, `custom_rules`, `allowlist_hashes`, `allowlist_stopwords`). Realistic fixture tokens in source/test files are redacted unless exempted via `allowlist_hashes` or `allowlist_stopwords`.
- **Visibility & admin API:** public `/api/keys` never exposes `"scrub"`; public `/api/requests`, `/api/live`, and `/metrics` never expose rule names (only `scrub_hits`, `scrub_action` on SSE, `scrubbed_requests` on overview, `?scrubbed=1` filter on `/api/requests`, and `raidho_scrub_requests_total{action}` / `raidho_scrub_redactions_total{action}` on `/metrics`). Per-key mode (`GET /api/admin/keys`, `POST /api/admin/keys/{name}/scrub`) and per-rule stats (`GET /api/admin/scrub/stats`, deduplicated per `request_id`) are admin-only.

## Dashboard

Plain HTML, CSS and a little JS embedded in the binary; fonts vendored (IBM Plex Sans, IBM Plex Mono). Dark ink-indigo palette by default and a light counterpart behind a header toggle, brass rules, verdigris/amber/rust states, element glyph per upstream kind (fire claude, water codex, aether grok, air API key, earth local). The mark is the rune ᚱ centered in a ring with three small circles on it; the login page draws it in. Numbers in mono, tables first, no decoration that carries no data.

- **Overview:** compact headline numbers (in flight, requests today, tokens today, API-equivalent $ today), each with one secondary figure; activity by upstream over a selectable timeframe (`1h`, `6h`, `24h`, `7d` or `30d` — bucketed into clock-aligned 3 m, 10 m, 30 m, 3 h or local-day buckets) and metric (`req`, `tok` or `$`), drawn as stacked bars with nice Y-axis ticks, a muted gold trend curve tucked behind them, exact per-bucket hover readouts, failures marked and an outcome strip (overloaded, quota, policy, saturated) beside the pool clock; full-width fixed-height live feed; full-width usage breakdown; full-width accounts; full-width tabbed, fixed-height models by upstream.
- **Pool clock:** a unified 270° runway dial (`0%` to `100%` clockwise from 12 o'clock to 9 o'clock) with an outer `1d–7d` chapter ring, neutral hairline reset ticks on each track showing when the window refills, and an open top-left quadrant holding untruncated account labels. Each healthy or cooling subscription account gets a ring grouped by provider (`claude`, `codex`, `grok`, then alphabetical) and alias, showing the share left in its primary shared window paired with a slim concentric inner sub-arc for a shorter shared burst window (such as `5h`) when present — amber at or under 30% or while cooling, and rust at or under 10%, depleted or rejected; past six such accounts the dial keeps the six with the least headroom in their tightest shared window (then groups those six by provider and alias) and states the least the others have. Live SSE in-flight state signals directly on each active account's ring and row (flat live pulse while waiting, flow shimmer while streaming), returning static as soon as attempts finish. Hovering a ring or table row shows a shared tooltip (cross-highlighting ring and row); clicking an account navigates to `#requests?account=<alias>`. Beside it, a table no taller than the dial, scrolling past that, lists every account grouped by provider and alias in one row per account with aligned `account | 5h | 7d` columns (any additional scoped windows such as `7d_sonnet` stacked cleanly under `7d`), showing `%` left and time to reset (highlighting resets within 12 h). Here and in Accounts, a window whose reset time has passed reads as reset, full, until the quota is read again.
- **Live feed:** a fixed-height scrolling list (8 compact rows visible under a sticky header, so arriving and finishing attempts never shift the page): the attempts in flight, oldest first, above the last 80 finished, latest first, pushed over SSE (`/api/live`: a snapshot, then `start`, `output` at an attempt's first output token, `end`, and 15 s `ping` heartbeats): start time, key, model, account, state (waiting, streaming, then the outcome or error code), time to first token, duration, prompt tokens with the share read from cache, output tokens, cost. Never request or response content.
- **Usage breakdown (overview):** selectable grouping (`by key` or `by model`), metric (`$`, `tok` or `req`) and timeframe (`24h`, `7d` or `30d` via `/api/usage/series`), keeping fixed heights so switching controls never shifts the page. A 2-tier proportional flame strip (keys or providers on top, constituent models aligned underneath by provider color) sits above a 50/50 split of a fixed-height ranked usage table (sticky header, `last seen` relative age, proportion bars, revoked keys with activity in the window marked) and a smooth monotone spline area chart of the top series with hover crosshair, linear/`log` Y-scale toggle, cumulative `Σ` toggle, and focus Y-axis rescaling (honoring per-key custom colors when set); clicking any flame parent, table row or legend chip smoothly zooms the flame strip to 100% width for that parent while spotlighting it across all three views (with `← all` / `Esc` or a second click zooming back out, and Tier 2 clicks spotlighting a model inside the zoomed parent).
- **Accounts:** alias, kind, plan, state with cooling countdown, in-flight, bound sessions, aligned `5h` and `7d` quota meters (plus any scoped windows) with `%` left colored by the 30%/10% thresholds and reset countdowns, quota age, month attempts / tokens / cost.
- **Models (overview):** horizontal provider tabs (each upstream with its element glyph and model count, plus `all` when multiple upstreams exist, showing the active upstream's formats in the header and remembering the selected tab across reloads) above a fixed-height scrollable table with a sticky header so switching tabs or filtering never shifts the page. Lists models sorted by release date descending (undated after dated, id tie-breaker) with redundant `<upstream>/` prefixes stripped on single-provider tabs (full ids stay in tooltips, search and the `all` tab alongside formats), release date, context, price per million tokens (a dash without a known price, tagged `free` when all its rates are zero) and today's requests and cost. Models the upstream serves but keeps out of its own list come last, dimmed and tagged `hidden`, and do not count toward the tab total. A filter updates every tab's match count live and surfaces cross-provider matches in `all` when the active provider has none.
- **Models (tab):** every model under its upstream (headed with its formats), sorted by release date descending (hidden last), in a fixed-layout table (horizontally scrollable below 820 px): id, display name where it says more than the id (hidden below 1200 px), release date, limits, prices and today's use. Long ids and names truncate with ellipsis and full tooltips so every column fits without clipping.
- **Usage:** a 52-week daily activity heatmap calendar (via `/api/usage/heatmap`, toggleable between `$` and `tok`, respecting active key/model/account filters; clicking a day focuses the time range to that local day), above filters by time, key, model and account, grouping by any of them or by day, and per-request detail.
- **Admin:** keys (create, revoke, model allow/deny picker, dashboard color picker, in-flight cap, capture toggle, scrub mode, aggregate capture & scrub stats), accounts (enroll, alias, enable, disable, re-login, remove, refresh quota), static upstreams (add, edit, remove), refresh models and prices.

Between its 10 s polls, which stay the source of truth, the overview updates the in-flight count and peak from the live stream. Usage and Requests take a quick or absolute time range kept in the URL hash, and every list tab has a row search that `/` focuses.

## CLI

The same binary: `raidho <noun> <verb> [flags]`, talking to the server's JSON API at `--url`, else `RAIDHO_URL`, else `http://127.0.0.1:8484`. Admin commands send `RAIDHO_ADMIN_TOKEN` as a Bearer. Every command takes `--json`; human output is aligned tables. `--help` on every level explains what each command shows. Exit status: 0; 1 when the server or the network reports an error; 2 for a bad command line or a missing admin token.

```
raidho serve [--listen A] [--hostname H] [--state-dir D] [--tz TZ] [--retention-days N] [--capture-retention-days N] [--capture-max-gb F] [--scrub-config FILE]
raidho hash-password                read a password on stdin, print its argon2id hash
raidho status                       pool summary, like the overview
raidho usage [--since 24h] [--by key|model|account|day] [--key K] [--model M] [--account A]
raidho requests [--since 1h] [--key K] [--model M] [--account A] [--scrubbed] [--limit 50] [--before ID]
raidho live [--last 10]             tail the live feed
raidho models [refresh]
raidho accounts [add claude|codex|grok [--alias NAME] | alias ID NAME | enable|disable|relogin|remove ID | refresh [ID]]
raidho keys [--admin | create NAME [--cap N] [--allow RULES] [--capture] [--scrub off|redact|block] [--color #RRGGBB] | revoke NAME | cap NAME N | allow NAME RULES | capture NAME on|off | scrub NAME off|redact|block | color NAME COLOR]
raidho captures [list | show ID [--raw] | export [--key K] [--model M] [--session S] [--request-id ID] [--outcome O] [--since D] [--from T] [--to T] [--limit N] [--raw] [--out PATH] | stats | prune [--days N] [--max-gb F]]
raidho upstreams [add NAME --base-url U [--auth bearer|x-api-key|none] [--formats chat,responses,messages] [--price-provider P] | edit NAME [--base-url U] [--auth ...] [--formats ...] [--price-provider P] [--read-key] | remove NAME]
raidho prices [refresh]
raidho scrub [test [--config FILE] [--format auto|text|json] [FILE|-] | rules [--config FILE]]   offline secret-scrubbing tools
```

## Clients

| Harness | Claude pool | Codex pool | Grok pool | static |
|---|---|---|---|---|
| Claude Code | `ANTHROPIC_BASE_URL=https://raidho.example.com`, `ANTHROPIC_AUTH_TOKEN=<key>`; run from a `CLAUDE_CONFIG_DIR` that never ran `/login`. `CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1` fills `/model` from `/v1/models` at each start, keeping ids that contain `claude` | — | — | Messages upstreams |
| Claude Desktop (third-party / gateway mode) | Base URL `https://raidho.example.com` and key `raidho_…`; chats run on the Claude Code engine and pass the gate, Desktop's gateway health probe is answered locally, and its direct title request is refused so Desktop titles chats through Claude Code | — | — | Messages upstreams |
| codex | — | `model_providers.raidho` with `base_url=https://raidho.example.com/v1`, `env_key`, `wire_api="responses"`; its model list stays its own | untested | Responses upstreams |
| pi, omp | the `raidho-claude` provider of `clients/pi/raidho.ts` | the `raidho` provider | the same | the same |
| opencode | — | `@ai-sdk/openai` (raidho strips `max_output_tokens`) | untested | any format |
| Chat-only SDKs | — | — | — | Chat upstreams |

**pi and omp.** `clients/pi/raidho.ts` is one extension for both. Linked into `~/.pi/agent/extensions/` or `~/.omp/agent/extensions/`, it reads the key's allowed models from `/v1/models` and registers two providers: `raidho` for Codex, Grok and all static upstreams (Chat Completions, else Responses, else Messages — including Messages-only static upstreams) and `raidho-claude` for the OAuth Claude pool (Messages with Claude Code shaping). It takes the router's URL from `~/.config/raidho/url` and the key from `~/.config/raidho/key`, or from `RAIDHO_URL` and `RAIDHO_KEY`.

- omp keeps the list for a day; `omp models refresh` reloads it. pi reloads it when it starts interactively or opens `/model`. For pi's starts without the network the extension keeps the last list atomically in `~/.cache/raidho/models-<sha256[:16]>.json` (keyed by URL and key); when that file is missing or over an hour old it fetches the list before the host goes on, and a router that does not answer is asked again an hour later.
- The Claude pool takes Claude Code requests only. pi and omp format a request as Claude Code when the key looks like an Anthropic subscription token, so `raidho-claude` configures the placeholder key `sk-ant-oat01-raidho` and sends the real client key in `x-api-key`, while `raidho` sends the real key directly so static Messages upstreams do not receive Claude Code shaping. The same two settings give a hand-written `models.json` or `models.yml` provider Claude Code requests.
- The extension passes on what `/v1/models` states: limits, price, reasoning and image input. A host shows a model it does not know as free and without thinking or images otherwise, and omp guesses its limits from similarly named models. For a model the host knows, its own catalog still decides how thinking levels are sent.
- api.x.ai rejects `reasoning.effort` on Grok 3, 4.0 and 4.20 single-agent models while accepting it on `grok-4.20-multi-agent*`, Grok 4.3+ (except 4.20) and Grok 5+ models that support reasoning; the extension sets `compat.supportsReasoningEffort = false` on the other Grok models.

**Claude Code** calls models the user did not pick: Haiku for some built-in subagents, Sonnet 5 to review actions in auto mode, and an older model when the chosen one refuses. Give its key the `claude` upstream rather than single models.

## Operations

`raidho serve` takes its settings from flags; each flag defaults to its environment variable.

| Flag | Environment | Default |
|---|---|---|
| `--listen` | `RAIDHO_LISTEN` | `127.0.0.1:8484` |
| `--hostname` | `RAIDHO_HOSTNAME` | none: any `Host` |
| `--state-dir` | `RAIDHO_STATE_DIR` | `$XDG_STATE_HOME/raidho`, else `~/.local/state/raidho` |
| `--retention-days` | `RAIDHO_RETENTION_DAYS` | 730 |
| `--capture-retention-days` | `RAIDHO_CAPTURE_RETENTION_DAYS` | 90 (`0` disables age expiry) |
| `--capture-max-gb` | `RAIDHO_CAPTURE_MAX_GB` | 0 (unlimited) |
| `--scrub-config` | `RAIDHO_SCRUB_CONFIG` | none: built-in rules |
| `--tz` | `RAIDHO_TZ` | system local timezone |
| | `RAIDHO_ADMIN_PASSWORD_HASH`, `RAIDHO_ADMIN_PASSWORD_HASH_FILE` (or `$CREDENTIALS_DIRECTORY/admin_password_hash`) | none: no password login |
| | `RAIDHO_ADMIN_TOKEN_HASH`, `RAIDHO_ADMIN_TOKEN_HASH_FILE` (or `$CREDENTIALS_DIRECTORY/admin_token_hash`) | none: no admin token |
| | `RAIDHO_SCRUB_HMAC_KEY`, `RAIDHO_SCRUB_HMAC_KEY_FILE` (or `$CREDENTIALS_DIRECTORY/scrub_hmac_key`) | `<state-dir>/scrub.key` (auto-created 0600) |
| | `RAIDHO_CLAUDE_API_URL`, `RAIDHO_CLAUDE_AUTH_URL`, `RAIDHO_CODEX_API_URL`, `RAIDHO_CODEX_AUTH_URL`, `RAIDHO_GROK_API_URL` (also replaces the billing host), `RAIDHO_GROK_AUTH_URL`, `RAIDHO_MODELS_DEV_URL` | the real services; tests point them at mocks |

- **NixOS module** `services.raidho`: `enable`, `package`, `listen` (default `127.0.0.1:8484`), `hostname` (default null; supports comma-separated hosts), `timezone` (default `config.time.timeZone`), `retentionDays` (default 730), `captureRetentionDays` (default 90), `captureMaxGB` (default 0), `scrubConfig` (default null), `scrubHmacKeyFile` (default null), `environmentFile`, `adminPasswordHashFile` and `adminTokenHashFile` (secret file paths are typed as `str` so they are never copied into the Nix store and loaded via systemd `LoadCredential`). The service runs as a static system user `raidho:raidho` with `StateDirectory` (0700) and systemd hardening; the CLI goes on the system path.
- **Backup:** copy `router.db` with `sqlite3 .backup` while it runs (`captures.db` is excluded).
- **Health:** `/healthz`; `/metrics` in Prometheus text: accounts by upstream and state, attempts in flight, attempts by upstream and outcome, tokens by upstream and class, cost by upstream, OAuth refresh failures by error, dropped captures (`raidho_capture_dropped_total`), expected client fallbacks (`raidho_client_fallbacks_total{kind}`), secret scrubber counters (`raidho_scrub_requests_total{action}`, `raidho_scrub_redactions_total{action}`), and drift counters (401/403 surviving a refresh, Claude 429 without unified headers, "Third-party apps" 400s, org-disabled 401/403s, gate rejections of `claude-cli/` agents, Claude and Grok refresh errors other than `invalid_grant`, completed streams without usage, catalog and price fetch failures).
- **Limits:** 64 MiB request body, 10 s connect timeout, no stream timeout, upstream canceled when the client disconnects. Logs never contain bodies, keys or tokens.
- **Tests:** unit tests per package against recorded requests and responses; a NixOS VM test against mock upstreams.

## Later

- Codex's own model catalog at a `model_catalog_url`, so its model picker follows the key.

## References

Reviewed commits, to diff against:
- `ghuntley/underclass` d7a0ccf and `brittonr/underclass` af8ca95 (`src/claude.rs`, `codex.rs`, `proxy.rs`, `pool.rs`, `tokens.rs`, `usage.rs`; issues).
- `router-for-me/CLIProxyAPI` 6960763 (`internal/auth/{claude,codex}`, `internal/runtime/executor/helps/claude_ratelimit.go`, `claude_client_detection.go`).
- `KarpelesLab/teamclaude` 135af0f.
- `openai/codex` (`codex-rs/login`, `model-provider-info`, `codex-api/src/rate_limits.rs`, `codex-api/src/endpoint/models.rs`).
- `can1357/oh-my-pi` v18.20.3 (`packages/catalog/src/compat/rules/auth/xai-oauth.kdl`, `rules/providers/xai-oauth.kdl`, `packages/ai/src/registry/oauth/xai-oauth.ts`, `packages/ai/src/usage/xai-oauth.ts`), `NousResearch/hermes-agent` d37574775 (`hermes_cli/auth.py`, xAI OAuth recovery tests), `earendil-works/pi` d91ac96a (`packages/ai/src/auth/oauth/xai.ts`); api.x.ai, its billing proxy and auth.x.ai's userinfo as a SuperGrok token saw them on 2026-11-23.
- Anthropic: Claude Code gateway protocol and changelog, legal-and-compliance page, Usage Policy.
