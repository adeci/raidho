package upstream

// The router presents only these identities itself. Everything else it sends
// upstream comes from the client.

// Claude Code's public OAuth client and login scopes. The router names
// Claude Code 2.1.325 (recorded 2026-11-22) on its own calls: the token
// endpoint sees Claude Code's HTTP library, the other calls its User-Agent.
const (
	ClaudeOAuthClientID  = "9d1c250a-e61b-44d9-88ed-5944d1962f5e"
	ClaudeOAuthScopes    = "org:create_api_key user:profile user:inference user:sessions:claude_code user:mcp_servers user:file_upload user:plugins user:privacy_consents:write"
	ClaudeCodeVersion    = "2.1.325"
	ClaudeUserAgent      = "claude-code/" + ClaudeCodeVersion
	ClaudeTokenUserAgent = "axios/1.15.2"
)

// The Codex CLI's public OAuth client. The router names Codex CLI
// rust-v0.171.0 (2026-11-20) on refresh, model list and usage calls. Like
// the Codex CLI, device login sends no User-Agent and nothing sends an
// originator.
const (
	CodexOAuthClientID = "app_EMoamEEZ73f0CkXaXp7hrann"
	CodexClientVersion = "0.171.0"
	CodexUserAgent     = "codex_cli_rs/" + CodexClientVersion
)

// The Grok CLI's public OAuth client and login scopes, as omp and
// hermes-agent use them. Nothing else the router sends names the Grok CLI:
// the billing endpoint answers without the X-XAI-Token-Auth header omp adds.
const (
	GrokOAuthClientID = "b1a00492-073a-47ea-816f-4c329264a828"
	GrokOAuthScopes   = "openid profile email offline_access grok-cli:access api:access"
)
