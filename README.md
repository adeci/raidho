# <img src="internal/web/assets/mark.svg" width="48" alt="" align="absmiddle"> raidho

One endpoint for your Claude, ChatGPT and SuperGrok subscriptions, API keys and local models. Every machine, project or agent gets its own key, and a dashboard shows who used which model, how many tokens, and what it would have cost at API prices.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/dashboard-dark.png">
  <source media="(prefers-color-scheme: light)" srcset="docs/dashboard-light.png">
  <img alt="raidho dashboard showing today's totals, activity, pool clock, live feed, and usage breakdown" src="docs/dashboard-dark.png">
</picture>

- **Native APIs, no translation.** Requests pass through as the client sent them, apart from the upstream credential and the few fields an upstream requires.
- **Pooled subscription accounts.** Sessions stick to one account to keep prompt caches warm; accounts out of quota rest until their window resets, while live quota headroom and reset timers stay visible on the pool clock.
- **Live models and pricing.** Model lists come from the upstreams hourly; prices come from [models.dev](https://models.dev), else the upstream's own list. Unpriced models stay unpriced, never free.
- **Per-key controls.** Limit each key with ordered allow/deny globs (e.g. `claude, !claude/claude-fable-*`), in-flight caps and custom dashboard colors; `/v1/models` exposes only what the key may call.
- **Optional secret scrubbing and payload capture.** Per-key outbound secret detection (`redact` with deterministic HMAC placeholders or `block`) and admin-only, zstd-deduplicated payload capture in a separate bounded SQLite store.
- **Single binary, embedded UI, Prometheus metrics.** One static Go binary serves the proxy, real-time dashboard, admin UI, `/metrics` and CLI — backed by SQLite with no external services.

## Install

### NixOS

```nix
# flake input: raidho.url = "github:adeci/raidho";
imports = [ inputs.raidho.nixosModules.default ];
services.raidho = {
  enable = true;
  environmentFile = "/run/secrets/raidho.env";
};
```

The environment file holds the admin password hash from `raidho hash-password` and the SHA-256 of the CLI's admin token:

```sh
RAIDHO_ADMIN_PASSWORD_HASH=$argon2id$v=19$m=65536,t=3,p=4$…
RAIDHO_ADMIN_TOKEN_HASH=9f86d081884c7d65…
```

Other module options: `adminPasswordHashFile`, `adminTokenHashFile`, `scrubHmacKeyFile` (loaded via systemd `LoadCredential`), `listen` (default `127.0.0.1:8484`), `hostname` (comma-separated allowed `Host` names; others except loopback get 421), `timezone` (default `config.time.timeZone`), `retentionDays` (default 730), `captureRetentionDays` (default 90), `captureMaxGB` (default 0, unlimited), and `scrubConfig`.

### Other systems

One static binary:

```sh
go install github.com/adeci/raidho/cmd/raidho@latest
export RAIDHO_ADMIN_PASSWORD_HASH=$(raidho hash-password)
export RAIDHO_ADMIN_TOKEN_HASH=$(printf %s "$TOKEN" | sha256sum | cut -d' ' -f1)
raidho serve
```

It listens on `127.0.0.1:8484` and keeps its SQLite state in `$XDG_STATE_HOME/raidho`, else `~/.local/state/raidho`; `raidho serve --help` lists all flags and environment variables. Secrets can also be passed via `*_FILE` paths or systemd `LoadCredential`.

Put a TLS reverse proxy in front of it on your private network, then open `/admin` to enroll accounts, add static upstreams and create a key per client. Disable response buffering (e.g. nginx `proxy_buffering off`) so streamed responses and `/api/live` flush immediately, and raise read timeouts (e.g. `proxy_read_timeout 1h`) so long turns, `/api/live` and device-code logins are not cut short.

## Clients

| Client | Setup |
|---|---|
| Claude Code | `ANTHROPIC_BASE_URL=https://raidho.example.com ANTHROPIC_AUTH_TOKEN=raidho_… claude`; `CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1` fills `/model` from the key's models |
| Claude Desktop | Third-party / gateway mode with base URL `https://raidho.example.com` and key `raidho_…`; chats run on the Claude Code engine and pass the Claude gate, while Desktop's health probe is answered locally |
| Codex | `model_providers.raidho` with `base_url = "https://raidho.example.com/v1"`, `env_key = "RAIDHO_KEY"`, `wire_api = "responses"` |
| pi, omp | Link [`clients/pi/raidho.ts`](clients/pi/raidho.ts) into `~/.pi/agent/extensions/` or `~/.omp/agent/extensions/`, and put the URL in `~/.config/raidho/url` and a key in `~/.config/raidho/key` (or `RAIDHO_URL` / `RAIDHO_KEY`); models appear under `raidho` (Codex, Grok, static) and `raidho-claude` (OAuth Claude) |
| OpenAI-compatible | `https://raidho.example.com/v1` with key `raidho_…` |

## CLI

The same binary talks to a running router at `RAIDHO_URL` (default `http://127.0.0.1:8484`); admin commands send `RAIDHO_ADMIN_TOKEN`. Every command supports `--json`, and `raidho --help` lists them all.

```sh
raidho status
raidho usage --since 7d --by key
raidho keys create laptop --allow "claude,codex,local/*" --scrub redact
raidho upstreams add local --base-url http://127.0.0.1:8080 --auth none --price-provider free
raidho scrub test ./config.json
raidho live
```

See [SPEC.md](SPEC.md) for the full architecture, wire rules, secret scrubbing, payload capture, Prometheus metrics and operations reference.

## Acknowledgments

Subscription accounts are meant for their vendor's own apps and one person; pooling them can get them suspended.

raidho was built with the assistance of large language models.
