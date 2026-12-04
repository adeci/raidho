# <img src="internal/web/assets/mark.svg" width="48" alt="" align="absmiddle"> raidho

One endpoint for your Claude, ChatGPT and SuperGrok subscriptions, API keys and local models. Every machine, project or agent gets its own key, and a dashboard shows who used which model, how many tokens, and what it would have cost at API prices.

- Requests pass through as the client sent them, apart from the credential and the few fields an upstream needs, so clients speak each model's native API.
- Subscription accounts are pooled: a session sticks to one account to keep its prompt cache warm, and an account out of quota rests until its window resets.
- Model lists come from the upstreams and are refreshed hourly. Prices come from [models.dev](https://models.dev), else from the upstream's own list; a model nobody prices counts as unpriced, not free.
- Each key can be limited to some upstreams or models; its `/v1/models` lists only those, so harnesses that discover models show exactly what the key may use.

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

Other options: `adminPasswordHashFile` and `adminTokenHashFile` (alternatives to `environmentFile`, loaded via systemd `LoadCredential`), `listen` (default `127.0.0.1:8484`), `hostname` (default unset; when set, requests for any other host except `localhost`, `127.0.0.1` and `::1` get 421) and `retentionDays` (default 730).

### Other systems

One static binary:

```sh
go install github.com/adeci/raidho/cmd/raidho@latest
export RAIDHO_ADMIN_PASSWORD_HASH=$(raidho hash-password)
export RAIDHO_ADMIN_TOKEN_HASH=$(printf %s "$TOKEN" | sha256sum | cut -d' ' -f1)
raidho serve
```

It listens on `127.0.0.1:8484` and keeps `router.db` in `$XDG_STATE_HOME/raidho`, else `~/.local/state/raidho`; `raidho serve --help` lists the flags. Secrets can also be passed via `RAIDHO_ADMIN_PASSWORD_HASH_FILE` / `RAIDHO_ADMIN_TOKEN_HASH_FILE` or systemd `LoadCredential` (`admin_password_hash`, `admin_token_hash`).

Put a TLS reverse proxy in front of it for other machines, then open `/admin` to add accounts and upstreams and create a key per client. Disable response buffering (e.g. nginx `proxy_buffering off`) so streamed model responses and `/api/live` flush immediately, and raise read timeouts (e.g. `proxy_read_timeout 10m`) so long turns, `/api/live`, and device-code logins are not cut short.

## Clients

| Client | Setup |
|---|---|
| claude-code | `ANTHROPIC_BASE_URL=https://raidho.example.com ANTHROPIC_AUTH_TOKEN=raidho_… claude`; `CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1` fills `/model` from the key's models |
| Claude Desktop | Third-party / gateway mode with base URL `https://raidho.example.com` and key `raidho_…`; chats run on the Claude Code engine and pass the Claude gate, while Desktop's health probe is answered locally |
| codex | a `model_providers.raidho` with `base_url = "https://raidho.example.com/v1"`, `env_key = "RAIDHO_KEY"`, `wire_api = "responses"` |
| pi, omp | link [`clients/pi/raidho.ts`](clients/pi/raidho.ts) into `~/.pi/agent/extensions/` or `~/.omp/agent/extensions/`, and put the URL in `~/.config/raidho/url` and a key in `~/.config/raidho/key`; the key's models appear under `raidho` (Codex, Grok, static) and `raidho-claude` (OAuth Claude) |
| OpenAI-compatible | `https://raidho.example.com/v1` with key `raidho_…` |

## CLI

The same binary talks to a running router at `RAIDHO_URL` (default `http://127.0.0.1:8484`); admin commands send `RAIDHO_ADMIN_TOKEN`. Every command takes `--json`, and `raidho --help` lists them all.

```sh
raidho status
raidho usage --since 7d --by key
raidho upstreams add local --base-url http://127.0.0.1:8080 --auth none --price-provider free
raidho live
```

## Acknowledgments

Subscription accounts are meant for their vendor's own apps and one person; pooling them can get them suspended.

raidho was built with the assistance of large language models.
