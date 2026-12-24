# <img src="internal/web/assets/mark.svg" width="48" alt="" align="absmiddle"> raidho

One private endpoint for your Claude, ChatGPT and SuperGrok subscriptions, API keys and local models. Give each machine, project or agent its own key, and track usage and API-equivalent cost in one dashboard.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/dashboard-dark.png">
  <source media="(prefers-color-scheme: light)" srcset="docs/dashboard-light.png">
  <img alt="raidho dashboard" src="docs/dashboard-dark.png">
</picture>

- **Native pass-through.** Clients speak each model's native API; raidho swaps credentials without translating formats.
- **Pooled accounts.** Sessions stick to one account to keep prompt caches warm, and exhausted accounts cool until reset.
- **Live models & prices.** Model lists refresh from upstreams hourly; pricing comes from [models.dev](https://models.dev) or the upstream itself.
- **Per-key controls.** Restrict keys by upstream or model glob (including `!` denies), set in-flight caps, and opt in to outbound secret scrubbing or payload capture.
- **Self-contained.** One static Go binary backed by SQLite, with an embedded dashboard, CLI, and Prometheus `/metrics`.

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

`raidho.env` holds the admin password hash (`raidho hash-password`) and the SHA-256 of your CLI admin token:

```sh
RAIDHO_ADMIN_PASSWORD_HASH=$argon2id$v=19$m=65536,t=3,p=4$…
RAIDHO_ADMIN_TOKEN_HASH=9f86d081884c7d65…
```

See [nix/module.nix](nix/module.nix) for all options (`hostname`, `timezone`, retention, capture, secret scrubbing, and `LoadCredential` file options).

### Go

```sh
go install github.com/adeci/raidho/cmd/raidho@latest
export RAIDHO_ADMIN_PASSWORD_HASH=$(raidho hash-password)
export RAIDHO_ADMIN_TOKEN_HASH=$(printf %s "$TOKEN" | sha256sum | cut -d' ' -f1)
raidho serve
```

Listens on `127.0.0.1:8484` and stores state in `$XDG_STATE_HOME/raidho` (`~/.local/state/raidho`). Run `raidho serve --help` for all flags.

Put a TLS reverse proxy in front of it with buffering off and a long read timeout (e.g. nginx `proxy_buffering off; proxy_read_timeout 1h;`), then open `/admin` to enroll accounts and create keys.

## Clients

| Client | Setup |
|---|---|
| Claude Code | `ANTHROPIC_BASE_URL=https://raidho.example.com` and `ANTHROPIC_AUTH_TOKEN=raidho_…` (add `CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1` to populate `/model`) |
| Claude Desktop | Gateway mode with base URL `https://raidho.example.com` and key `raidho_…` |
| Codex | `model_providers.raidho` with `base_url = "https://raidho.example.com/v1"`, `env_key = "RAIDHO_KEY"`, `wire_api = "responses"` |
| pi / omp | Link [`clients/pi/raidho.ts`](clients/pi/raidho.ts) into `~/.pi/agent/extensions/` or `~/.omp/agent/extensions/`; configure `RAIDHO_URL` & `RAIDHO_KEY` (or `~/.config/raidho/{url,key}`) |
| OpenAI-compatible | Base URL `https://raidho.example.com/v1` with key `raidho_…` |

## CLI

Talks to `RAIDHO_URL` (default `http://127.0.0.1:8484`), sending `RAIDHO_ADMIN_TOKEN` for admin commands. Every command accepts `--json`; run `raidho --help` for the full list.

```sh
raidho status
raidho usage --since 7d --by key
raidho keys create laptop --allow "claude,codex,local/*" --scrub redact
raidho upstreams add local --base-url http://127.0.0.1:8080 --auth none --price-provider free
raidho live
```

For full architecture, wire rules, scrubbing, capture, metrics and operations details, see [SPEC.md](SPEC.md).

## Note

Subscription accounts are meant for their vendor's own apps and one person; pooling them can get them suspended.

Built with the assistance of large language models.
