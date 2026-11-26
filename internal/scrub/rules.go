package scrub

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math"
	"regexp"
	"strings"
)

type boundaryKind uint8

const (
	boundaryNone boundaryKind = iota
	boundaryWord
	boundaryNotDigit
	boundaryNotBase64
	boundaryNotB2
	boundaryNotGeneric
)

type anchorSpec struct {
	lit  string
	fold bool
}

type ruleSpec struct {
	id                  string
	category            string
	description         string
	defaultOn           bool
	priority            uint8
	pattern             string
	anchors             []anchorSpec
	secretGroup         int
	prefixAnchored      bool
	winBefore           int
	winAfter            int
	leftBoundary        boundaryKind
	rightBoundary       boundaryKind
	secretLeftBoundary  boundaryKind
	secretRightBoundary boundaryKind
	prefixLen           int
	minEntropy          float64
	minUnique           int
	maxRun              int
	preCheck            func(text []byte, litStart int) bool
	customScan          func(text []byte, litStart int) (fullStart, fullEnd, secStart, secEnd int, ok bool)
	validate            func(full, secret []byte) bool
}

type compiledRule struct {
	id                  string
	category            string
	description         string
	defaultOn           bool
	enabled             bool
	priority            uint8
	re                  *regexp.Regexp
	secretGroup         int
	prefixAnchored      bool
	winBefore           int
	winAfter            int
	leftBoundary        boundaryKind
	rightBoundary       boundaryKind
	secretLeftBoundary  boundaryKind
	secretRightBoundary boundaryKind
	prefixLen           int
	minEntropy          float64
	minUnique           int
	maxRun              int
	isCustom            bool
	preCheck            func(text []byte, litStart int) bool
	customScan          func(text []byte, litStart int) (fullStart, fullEnd, secStart, secEnd int, ok bool)
	validate            func(full, secret []byte) bool
}

type anchorEntry struct {
	ruleIdx uint16
	lit     string
	sigOff  uint8
	fold    bool
}

type rawMatch struct {
	ruleIdx  uint16
	priority uint8
	start    int
	end      int
}

func exactAnchors(lits ...string) []anchorSpec {
	out := make([]anchorSpec, len(lits))
	for i, l := range lits {
		out[i] = anchorSpec{lit: l, fold: false}
	}
	return out
}

func foldAnchors(lits ...string) []anchorSpec {
	out := make([]anchorSpec, len(lits))
	for i, l := range lits {
		out[i] = anchorSpec{lit: strings.ToLower(l), fold: true}
	}
	return out
}

var builtInStopwords = map[string]struct{}{
	"sk-ant-oat01-raidho":                      {},
	"AKIAIOSFODNN7EXAMPLE":                     {},
	"wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY": {},
}

var (
	pemHeaderRe = regexp.MustCompile(`(?i)\A-----BEGIN(?: [A-Z0-9]+)* PRIVATE KEY(?: BLOCK)?-----`)
	pemFooterRe = regexp.MustCompile(`(?i)\A-----END(?: [A-Z0-9]+)* PRIVATE KEY(?: BLOCK)?-----`)
	pemArmorHdr = regexp.MustCompile(`(?i)\A(?:Proc-Type|DEK-Info|Version|Comment|Hash|Charset|MessageID):`)
)

var builtInRules = []ruleSpec{
	// Raidho
	{
		id:             "raidho_client_key",
		category:       "raidho",
		description:    "Raidho client API key",
		defaultOn:      true,
		priority:       3,
		pattern:        `raidho_[0-9a-f]{64}`,
		anchors:        exactAnchors("raidho_"),
		prefixAnchored: true,
		winAfter:       80,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      7,
		minEntropy:     2.5,
		minUnique:      6,
		maxRun:         12,
	},

	// AI providers
	{
		id:             "anthropic_api_key",
		category:       "ai",
		description:    "Anthropic API key",
		defaultOn:      true,
		priority:       3,
		pattern:        `sk-ant-api03-[A-Za-z0-9_-]{80,}`,
		anchors:        exactAnchors("sk-ant-api03-"),
		prefixAnchored: true,
		winAfter:       512,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      13,
		minEntropy:     3.0,
		minUnique:      8,
		maxRun:         10,
	},
	{
		id:             "anthropic_admin_key",
		category:       "ai",
		description:    "Anthropic Admin API key",
		defaultOn:      true,
		priority:       3,
		pattern:        `sk-ant-admin01-[A-Za-z0-9_-]{80,}`,
		anchors:        exactAnchors("sk-ant-admin01-"),
		prefixAnchored: true,
		winAfter:       512,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      15,
		minEntropy:     3.0,
		minUnique:      8,
		maxRun:         10,
	},
	{
		id:             "anthropic_oauth_token",
		category:       "ai",
		description:    "Anthropic OAuth access token",
		defaultOn:      true,
		priority:       3,
		pattern:        `sk-ant-oat01-[A-Za-z0-9_-]{80,}`,
		anchors:        exactAnchors("sk-ant-oat01-"),
		prefixAnchored: true,
		winAfter:       512,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      13,
		minEntropy:     3.0,
		minUnique:      8,
		maxRun:         10,
	},
	{
		id:             "anthropic_oauth_refresh",
		category:       "ai",
		description:    "Anthropic OAuth refresh token",
		defaultOn:      true,
		priority:       3,
		pattern:        `sk-ant-ort01-[A-Za-z0-9_-]{80,}`,
		anchors:        exactAnchors("sk-ant-ort01-"),
		prefixAnchored: true,
		winAfter:       512,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      13,
		minEntropy:     3.0,
		minUnique:      8,
		maxRun:         10,
	},
	{
		id:            "openai_api_key",
		category:      "ai",
		description:   "OpenAI API key",
		defaultOn:     true,
		priority:      3,
		pattern:       `sk-(?:proj|svcacct|admin)-[A-Za-z0-9_-]{20,}T3BlbkFJ[A-Za-z0-9_-]{20,}|sk-[A-Za-z0-9]{20}T3BlbkFJ[A-Za-z0-9]{20}`,
		anchors:       exactAnchors("T3BlbkFJ"),
		winBefore:     320,
		winAfter:      320,
		leftBoundary:  boundaryWord,
		rightBoundary: boundaryWord,
		prefixLen:     3,
		minEntropy:    3.0,
		minUnique:     8,
		maxRun:        10,
		preCheck:      hasOpenAISkBefore,
	},
	{
		id:             "openrouter_api_key",
		category:       "ai",
		description:    "OpenRouter API key",
		defaultOn:      true,
		priority:       3,
		pattern:        `sk-or-v1-[0-9a-f]{64}`,
		anchors:        exactAnchors("sk-or-v1-"),
		prefixAnchored: true,
		winAfter:       80,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      9,
		minEntropy:     2.5,
		minUnique:      6,
		maxRun:         12,
	},
	{
		id:             "xai_api_key",
		category:       "ai",
		description:    "xAI API key",
		defaultOn:      true,
		priority:       3,
		pattern:        `xai-[A-Za-z0-9_-]{70,120}`,
		anchors:        exactAnchors("xai-"),
		prefixAnchored: true,
		winAfter:       135,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      4,
		minEntropy:     3.0,
		minUnique:      8,
		maxRun:         10,
	},
	{
		id:             "huggingface_token",
		category:       "ai",
		description:    "Hugging Face access token",
		defaultOn:      true,
		priority:       3,
		pattern:        `hf_[A-Za-z]{34}`,
		anchors:        exactAnchors("hf_"),
		prefixAnchored: true,
		winAfter:       45,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      3,
		minEntropy:     2.8,
		minUnique:      6,
		maxRun:         10,
	},
	{
		id:             "groq_api_key",
		category:       "ai",
		description:    "Groq API key",
		defaultOn:      true,
		priority:       3,
		pattern:        `gsk_[A-Za-z0-9]{48,60}`,
		anchors:        exactAnchors("gsk_"),
		prefixAnchored: true,
		winAfter:       70,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      4,
		minEntropy:     3.0,
		minUnique:      8,
		maxRun:         10,
	},

	// Cloud / Infra
	{
		id:             "aws_access_key_id",
		category:       "cloud",
		description:    "AWS access key ID",
		defaultOn:      true,
		priority:       3,
		pattern:        `(?:AKIA|ASIA|A3T[A-Z0-9]|ABIA|ACCA)[A-Z2-7]{16}`,
		anchors:        exactAnchors("AKIA", "ASIA", "A3T", "ABIA", "ACCA"),
		prefixAnchored: true,
		winAfter:       25,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      4,
		minEntropy:     2.5,
		minUnique:      5,
		maxRun:         8,
		validate:       validateAWSAccessKey,
	},
	{
		id:                  "aws_secret_access_key",
		category:            "cloud",
		description:         "AWS secret access key",
		defaultOn:           true,
		priority:            3,
		pattern:             `(?i)(?:aws_secret_access_key|aws_secret_key|awssecretaccesskey|secret_access_key|secretaccesskey)[\s"'` + "`" + `:=]{1,16}([A-Za-z0-9/+=]{40})`,
		anchors:             foldAnchors("aws_secret", "awssecret", "secret_access_key", "secretaccesskey"),
		secretGroup:         1,
		prefixAnchored:      true,
		winAfter:            100,
		leftBoundary:        boundaryNone,
		secretRightBoundary: boundaryNotBase64,
		minEntropy:          4.2,
		minUnique:           10,
		maxRun:              8,
		validate:            validateAWSSecretKey,
	},
	{
		id:             "gcp_api_key",
		category:       "cloud",
		description:    "Google Cloud API key",
		defaultOn:      true,
		priority:       3,
		pattern:        `AIza[0-9A-Za-z_-]{35}`,
		anchors:        exactAnchors("AIza"),
		prefixAnchored: true,
		winAfter:       45,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      4,
		minEntropy:     3.0,
		minUnique:      8,
		maxRun:         10,
	},
	{
		id:             "cloudflare_api_token",
		category:       "cloud",
		description:    "Cloudflare API token",
		defaultOn:      true,
		priority:       3,
		pattern:        `cf[ua]t_[A-Za-z0-9]{40}[a-f0-9]{8}`,
		anchors:        exactAnchors("cfut_", "cfat_"),
		prefixAnchored: true,
		winAfter:       60,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      5,
		minEntropy:     3.0,
		minUnique:      8,
		maxRun:         10,
	},
	{
		id:             "cloudflare_origin_ca",
		category:       "cloud",
		description:    "Cloudflare Origin CA key",
		defaultOn:      true,
		priority:       3,
		pattern:        `v1\.0-[a-f0-9]{24}-[a-f0-9]{146}`,
		anchors:        exactAnchors("v1.0-"),
		prefixAnchored: true,
		winAfter:       185,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      5,
		minEntropy:     2.5,
		minUnique:      6,
		maxRun:         12,
	},
	{
		id:             "tailscale_key",
		category:       "cloud",
		description:    "Tailscale auth/API/SCIM key",
		defaultOn:      true,
		priority:       3,
		pattern:        `tskey-(?:(?:auth|api|client|webhook)-)?k[A-Za-z0-9]{4,16}CNTRL-[A-Za-z0-9]{20,40}|tskey-scim-[A-Za-z0-9]{8,24}-[A-Za-z0-9]{28,40}`,
		anchors:        exactAnchors("tskey-"),
		prefixAnchored: true,
		winAfter:       95,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      6,
		minEntropy:     3.0,
		minUnique:      8,
		maxRun:         10,
	},
	{
		id:                  "backblaze_b2_key",
		category:            "cloud",
		description:         "Backblaze B2 application key",
		defaultOn:           true,
		priority:            3,
		pattern:             `(?i)(?:b2_application_key|backblaze[^\n]{0,40}?key|application_?key)[\s"'` + "`" + `:=]{1,16}(K00[0-9][A-Za-z0-9/+_-]{27})`,
		anchors:             exactAnchors("K00"),
		secretGroup:         1,
		winBefore:           100,
		winAfter:            40,
		secretLeftBoundary:  boundaryWord,
		secretRightBoundary: boundaryNotB2,
		prefixLen:           4,
		minEntropy:          3.0,
		minUnique:           8,
		maxRun:              10,
	},
	{
		id:             "digitalocean_token",
		category:       "cloud",
		description:    "DigitalOcean API token",
		defaultOn:      true,
		priority:       3,
		pattern:        `do[por]_v1_[a-f0-9]{64}`,
		anchors:        exactAnchors("dop_v1_", "doo_v1_", "dor_v1_"),
		prefixAnchored: true,
		winAfter:       80,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      7,
		minEntropy:     2.5,
		minUnique:      6,
		maxRun:         12,
	},
	{
		id:             "supabase_token",
		category:       "cloud",
		description:    "Supabase personal access token",
		defaultOn:      true,
		priority:       3,
		pattern:        `sbp_[a-z0-9_-]{40}`,
		anchors:        exactAnchors("sbp_"),
		prefixAnchored: true,
		winAfter:       50,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      4,
		minEntropy:     2.5,
		minUnique:      6,
		maxRun:         10,
	},
	{
		id:             "vault_token",
		category:       "cloud",
		description:    "HashiCorp Vault token",
		defaultOn:      true,
		priority:       3,
		pattern:        `hv[sb]\.[A-Za-z0-9_-]{24,120}`,
		anchors:        exactAnchors("hvs.", "hvb."),
		prefixAnchored: true,
		winAfter:       135,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      4,
		minEntropy:     3.0,
		minUnique:      8,
		maxRun:         10,
	},
	{
		id:             "1password_token",
		category:       "cloud",
		description:    "1Password service account token or secret key",
		defaultOn:      true,
		priority:       3,
		pattern:        `ops_eyJ[A-Za-z0-9+/=_-]{100,}|A3-[A-Z0-9]{6}-[A-Z0-9]{6}-[A-Z0-9]{5}-[A-Z0-9]{5}-[A-Z0-9]{5}`,
		anchors:        exactAnchors("ops_eyJ", "A3-"),
		prefixAnchored: true,
		winAfter:       4096,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      3,
		minEntropy:     3.0,
		minUnique:      8,
		maxRun:         10,
	},

	// VCS / Packages
	{
		id:             "github_pat",
		category:       "vcs",
		description:    "GitHub personal access token",
		defaultOn:      true,
		priority:       3,
		pattern:        `ghp_[0-9A-Za-z]{36}`,
		anchors:        exactAnchors("ghp_"),
		prefixAnchored: true,
		winAfter:       45,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      4,
		minEntropy:     3.0,
		minUnique:      8,
		maxRun:         10,
	},
	{
		id:             "github_oauth",
		category:       "vcs",
		description:    "GitHub OAuth access token",
		defaultOn:      true,
		priority:       3,
		pattern:        `gho_[0-9A-Za-z]{36}`,
		anchors:        exactAnchors("gho_"),
		prefixAnchored: true,
		winAfter:       45,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      4,
		minEntropy:     3.0,
		minUnique:      8,
		maxRun:         10,
	},
	{
		id:             "github_app_token",
		category:       "vcs",
		description:    "GitHub App user/server token",
		defaultOn:      true,
		priority:       3,
		pattern:        `gh[us]_[0-9A-Za-z]{36}`,
		anchors:        exactAnchors("ghu_", "ghs_"),
		prefixAnchored: true,
		winAfter:       45,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      4,
		minEntropy:     3.0,
		minUnique:      8,
		maxRun:         10,
	},
	{
		id:             "github_refresh_token",
		category:       "vcs",
		description:    "GitHub refresh token",
		defaultOn:      true,
		priority:       3,
		pattern:        `ghr_[0-9A-Za-z]{36,76}`,
		anchors:        exactAnchors("ghr_"),
		prefixAnchored: true,
		winAfter:       90,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      4,
		minEntropy:     3.0,
		minUnique:      8,
		maxRun:         10,
	},
	{
		id:             "github_fine_grained_pat",
		category:       "vcs",
		description:    "GitHub fine-grained personal access token",
		defaultOn:      true,
		priority:       3,
		pattern:        `github_pat_[A-Za-z0-9_]{82}`,
		anchors:        exactAnchors("github_pat_"),
		prefixAnchored: true,
		winAfter:       100,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      11,
		minEntropy:     3.0,
		minUnique:      8,
		maxRun:         10,
	},
	{
		id:             "gitlab_pat",
		category:       "vcs",
		description:    "GitLab personal access token",
		defaultOn:      true,
		priority:       3,
		pattern:        `glpat-[A-Za-z0-9_-]{20,64}(?:\.[0-9a-z]{9})?`,
		anchors:        exactAnchors("glpat-"),
		prefixAnchored: true,
		winAfter:       90,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      6,
		minEntropy:     3.0,
		minUnique:      7,
		maxRun:         10,
	},
	{
		id:             "gitlab_token",
		category:       "vcs",
		description:    "GitLab OAuth/deploy/runner/trigger/agent token",
		defaultOn:      true,
		priority:       3,
		pattern:        `gl(?:oas|dt|rt|ptt|agent)-[A-Za-z0-9_-]{20,64}`,
		anchors:        exactAnchors("gloas-", "gldt-", "glrt-", "glptt-", "glagent-"),
		prefixAnchored: true,
		winAfter:       90,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      6,
		minEntropy:     3.0,
		minUnique:      7,
		maxRun:         10,
	},
	{
		id:             "npm_token",
		category:       "vcs",
		description:    "npm access token",
		defaultOn:      true,
		priority:       3,
		pattern:        `npm_[A-Za-z0-9]{36}`,
		anchors:        exactAnchors("npm_"),
		prefixAnchored: true,
		winAfter:       45,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      4,
		minEntropy:     3.0,
		minUnique:      8,
		maxRun:         10,
	},
	{
		id:             "pypi_token",
		category:       "vcs",
		description:    "PyPI API token",
		defaultOn:      true,
		priority:       3,
		pattern:        `pypi-AgEIcHlwaS5vcmc[A-Za-z0-9_-]{50,}`,
		anchors:        exactAnchors("pypi-AgEI"),
		prefixAnchored: true,
		winAfter:       2048,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      20,
		minEntropy:     3.0,
		minUnique:      8,
		maxRun:         10,
	},

	// Payments / Comms
	{
		id:             "stripe_secret_key",
		category:       "payments",
		description:    "Stripe secret or restricted API key",
		defaultOn:      true,
		priority:       3,
		pattern:        `(?:sk|rk)_(?:live|test|prod)_[0-9A-Za-z]{16,99}`,
		anchors:        exactAnchors("sk_live_", "rk_live_", "sk_test_", "rk_test_", "sk_prod_", "rk_prod_"),
		prefixAnchored: true,
		winAfter:       120,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      8,
		minEntropy:     3.0,
		minUnique:      7,
		maxRun:         10,
	},
	{
		id:             "stripe_webhook_secret",
		category:       "payments",
		description:    "Stripe webhook signing secret",
		defaultOn:      true,
		priority:       3,
		pattern:        `whsec_[0-9A-Za-z]{24,99}`,
		anchors:        exactAnchors("whsec_"),
		prefixAnchored: true,
		winAfter:       120,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      6,
		minEntropy:     3.0,
		minUnique:      7,
		maxRun:         10,
	},
	{
		id:             "slack_token",
		category:       "comms",
		description:    "Slack bot/user/app/config token",
		defaultOn:      true,
		priority:       3,
		pattern:        `xoxb-[0-9]{10,13}-(?:[0-9]{10,13}-)?[A-Za-z0-9]{20,}|xox[aprs]-[0-9]{10,13}-[0-9]{10,13}(?:-[0-9]{10,13})?-[A-Za-z0-9]{20,}|xapp-[0-9]-[A-Z0-9]{8,}-[0-9]{10,14}-[a-z0-9]{32,}|xoxe(?:\.xox[bp])?-[0-9]-[A-Za-z0-9_-]{100,}`,
		anchors:        exactAnchors("xoxb-", "xoxa-", "xoxp-", "xoxr-", "xoxs-", "xoxe-", "xoxe.", "xapp-"),
		prefixAnchored: true,
		winAfter:       1024,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      5,
		minEntropy:     2.8,
		minUnique:      7,
		maxRun:         10,
	},
	{
		id:           "slack_webhook",
		category:     "comms",
		description:  "Slack incoming webhook URL",
		defaultOn:    true,
		priority:     3,
		pattern:      `https?://hooks\.slack\.com/(?:services|workflows|triggers)/[A-Za-z0-9+/_-]{30,}`,
		anchors:      exactAnchors("hooks.slack.com/"),
		winBefore:    10,
		winAfter:     180,
		leftBoundary: boundaryWord,
		validate:     validateSlackWebhook,
	},
	{
		id:            "discord_webhook",
		category:      "comms",
		description:   "Discord webhook URL",
		defaultOn:     true,
		priority:      3,
		pattern:       `https?://(?:ptb\.|canary\.)?discord(?:app)?\.com/api/webhooks/[0-9]{17,20}/[A-Za-z0-9_-]{60,}`,
		anchors:       exactAnchors("/api/webhooks/"),
		winBefore:     45,
		winAfter:      130,
		leftBoundary:  boundaryWord,
		rightBoundary: boundaryWord,
		validate:      validateDiscordWebhook,
	},
	{
		id:                  "discord_bot_token",
		category:            "comms",
		description:         "Discord bot token",
		defaultOn:           true,
		priority:            3,
		pattern:             `(?i)discord[^\n]{0,60}?([MN][A-Za-z0-9]{23,28}\.[A-Za-z0-9_-]{6}\.[A-Za-z0-9_-]{27,45})`,
		anchors:             foldAnchors("discord"),
		secretGroup:         1,
		prefixAnchored:      true,
		winAfter:            170,
		secretLeftBoundary:  boundaryWord,
		secretRightBoundary: boundaryWord,
		minEntropy:          3.2,
		minUnique:           10,
		maxRun:              10,
		preCheck:            hasDiscordDotPair,
	},
	{
		id:                  "telegram_bot_token",
		category:            "comms",
		description:         "Telegram bot token",
		defaultOn:           true,
		priority:            3,
		pattern:             `(?i)(?:telegram|tg_)[^\n]{0,60}?([0-9]{8,12}:AA[A-Za-z0-9_-]{33})`,
		anchors:             exactAnchors(":AA"),
		secretGroup:         1,
		winBefore:           90,
		winAfter:            45,
		secretLeftBoundary:  boundaryNotDigit,
		secretRightBoundary: boundaryWord,
		minEntropy:          3.0,
		minUnique:           8,
		maxRun:              10,
		preCheck:            hasDigitBeforeColon,
	},
	{
		id:             "sendgrid_api_key",
		category:       "comms",
		description:    "SendGrid API key",
		defaultOn:      true,
		priority:       3,
		pattern:        `SG\.[A-Za-z0-9_-]{22}\.[A-Za-z0-9_-]{43}`,
		anchors:        exactAnchors("SG."),
		prefixAnchored: true,
		winAfter:       75,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      3,
		minEntropy:     3.0,
		minUnique:      8,
		maxRun:         10,
	},
	{
		id:             "linear_api_key",
		category:       "comms",
		description:    "Linear API key",
		defaultOn:      true,
		priority:       3,
		pattern:        `lin_api_[A-Za-z0-9]{40}`,
		anchors:        exactAnchors("lin_api_"),
		prefixAnchored: true,
		winAfter:       55,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      8,
		minEntropy:     3.0,
		minUnique:      8,
		maxRun:         10,
	},
	{
		id:             "grafana_token",
		category:       "comms",
		description:    "Grafana cloud or service account token",
		defaultOn:      true,
		priority:       3,
		pattern:        `gl(?:c|sa)_[A-Za-z0-9+/=_-]{32,128}`,
		anchors:        exactAnchors("glc_", "glsa_"),
		prefixAnchored: true,
		winAfter:       145,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      4,
		minEntropy:     3.0,
		minUnique:      8,
		maxRun:         10,
	},

	// Crypto keys
	{
		id:          "private_key_pem",
		category:    "crypto",
		description: "PEM/PGP private key block or fragment",
		defaultOn:   true,
		priority:    3,
		anchors:     foldAnchors("-----begin"),
		customScan:  scanPEM,
	},
	{
		id:             "age_secret_key",
		category:       "crypto",
		description:    "Age private key",
		defaultOn:      true,
		priority:       3,
		pattern:        `AGE-SECRET-KEY-1[QPZRY9X8GF2TVDW0S3JN54KHCE6MUA7L]{58}`,
		anchors:        exactAnchors("AGE-SECRET-KEY-1"),
		prefixAnchored: true,
		winAfter:       80,
		leftBoundary:   boundaryWord,
		rightBoundary:  boundaryWord,
		prefixLen:      16,
		minEntropy:     3.0,
		minUnique:      8,
		maxRun:         10,
	},

	// Credentials
	{
		id:          "url_credentials",
		category:    "credentials",
		description: "Password in URL credentials",
		defaultOn:   true,
		priority:    2,
		anchors:     exactAnchors("://"),
		preCheck:    hasURLAtBeforeSlash,
		customScan:  scanURLCredentials,
	},

	// Tokens
	{
		id:          "jwt",
		category:    "tokens",
		description: "JSON Web Token signature",
		defaultOn:   true,
		priority:    3,
		anchors:     exactAnchors("eyJ"),
		customScan:  scanJWT,
	},

	// Tier 2 (opt-in)
	{
		id:                  "generic_env_secret",
		category:            "generic",
		description:         "Generic high-entropy secret assignment (opt-in)",
		defaultOn:           false,
		priority:            1,
		pattern:             `(?i)(?:[A-Z0-9_.-]{0,40}_)?(?:PASSWORD|PASSWD|SECRET|API_?KEY|ACCESS_?KEY|AUTH_?TOKEN|PRIVATE_?KEY|CLIENT_?SECRET|SIGNING_?KEY|MASTER_?KEY|ENCRYPTION_?KEY|WEBHOOK_?SECRET|SOPS_AGE_KEY)[ \t]*[:=][ \t]*['"]?([A-Za-z0-9/+_.=-]{16,200})['"]?`,
		anchors:             foldAnchors("password", "passwd", "secret", "api_key", "apikey", "access_key", "accesskey", "auth_token", "authtoken", "private_key", "privatekey", "signing_key", "signingkey", "master_key", "masterkey", "encryption_key", "encryptionkey", "sops_age_key"),
		secretGroup:         1,
		winBefore:           48,
		winAfter:            260,
		leftBoundary:        boundaryWord,
		secretRightBoundary: boundaryNotGeneric,
		minEntropy:          3.6,
		minUnique:           8,
		maxRun:              8,
		preCheck:            hasAssignAfterKeyword,
		validate:            validateGenericEnvSecret,
	},
}

func (s *Scrubber) buildIndex(rules []compiledRule, specs [][]anchorSpec) {
	tmp := make(map[uint16][]anchorEntry, 128)
	addKey := func(k uint16, e anchorEntry) {
		s.bitmap[k>>6] |= 1 << (k & 63)
		tmp[k] = append(tmp[k], e)
	}
	for idx, r := range rules {
		if !r.enabled {
			continue
		}
		for _, a := range specs[idx] {
			lit := a.lit
			if a.fold {
				lit = strings.ToLower(lit)
			}
			if len(lit) < 2 {
				continue
			}
			if containsJSONSimpleEscChar(lit) {
				s.hasEscKeyword = true
			}
			sigOff := chooseBestSigOffset(lit, a.fold)
			entry := anchorEntry{
				ruleIdx: uint16(idx),
				lit:     lit,
				sigOff:  uint8(sigOff),
				fold:    a.fold,
			}
			b0, b1 := lit[sigOff], lit[sigOff+1]
			if !a.fold {
				addKey(uint16(b0)<<8|uint16(b1), entry)
				continue
			}
			for _, c0 := range caseVariants(b0) {
				for _, c1 := range caseVariants(b1) {
					addKey(uint16(c0)<<8|uint16(c1), entry)
				}
			}
		}
	}
	total := 0
	for _, list := range tmp {
		total += len(list)
	}
	s.entries = make([]anchorEntry, 0, total)
	for k, list := range tmp {
		s.bucketStart[k] = uint16(len(s.entries))
		s.entries = append(s.entries, list...)
		s.bucketEnd[k] = uint16(len(s.entries))
	}
}

func (s *Scrubber) bucketEntries(k uint16) []anchorEntry {
	return s.entries[s.bucketStart[k]:s.bucketEnd[k]]
}

func caseVariants(b byte) []byte {
	if b >= 'a' && b <= 'z' {
		return []byte{b, b - 32}
	}
	if b >= 'A' && b <= 'Z' {
		return []byte{b, b + 32}
	}
	return []byte{b}
}

func containsJSONSimpleEscChar(s string) bool {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"', '\\', '\b', '\f', '\n', '\r', '\t':
			return true
		}
	}
	return false
}

// chooseBestSigOffset picks the rarest 2-byte window inside an anchor literal.
func chooseBestSigOffset(lit string, fold bool) int {
	bestOff := 0
	bestScore := 1 << 30
	maxOff := len(lit) - 2
	if maxOff > 250 {
		maxOff = 250
	}
	for off := 0; off <= maxOff; off++ {
		score := bigramScore(lit[off], lit[off+1], fold)
		if score < bestScore {
			bestScore = score
			bestOff = off
		}
	}
	return bestOff
}

func bigramScore(a, b byte, fold bool) int {
	// Prefer punctuation/digit transitions and uppercase/mixed-case pairs over
	// frequent English/code lowercase bigrams.
	if a == '-' && b == '-' {
		return 80
	}
	if a == '/' && b == '/' {
		return 90
	}
	if !fold {
		aUpper := a >= 'A' && a <= 'Z'
		bUpper := b >= 'A' && b <= 'Z'
		aLower := a >= 'a' && a <= 'z'
		bLower := b >= 'a' && b <= 'z'
		aDigit := a >= '0' && a <= '9'
		bDigit := b >= '0' && b <= '9'
		if (aLower && bUpper) || (aUpper && bDigit) || (aDigit && bUpper) {
			return 1
		}
		if (!aLower && !aUpper) && (bUpper || bDigit) || (aUpper || aDigit) && (!bLower && !bUpper) {
			return 2
		}
		if a == '_' || b == '_' || a == '-' || b == '-' || a == ':' || b == ':' || a == '.' || b == '.' {
			if aLower || bLower {
				return 5
			}
			return 3
		}
		if aUpper && bUpper {
			return 6
		}
		if aUpper && bLower {
			return 10
		}
	} else {
		if !isASCIIAlpha(a) || !isASCIIAlpha(b) {
			return 5
		}
	}
	pair := string([]byte{toLowerASCII(a), toLowerASCII(b)})
	switch pair {
	case "th", "he", "in", "er", "an", "re", "on", "at", "en", "nd",
		"ti", "es", "or", "te", "of", "ed", "is", "it", "al", "ar",
		"st", "to", "nt", "ng", "se", "ha", "as", "ou", "io", "le",
		"ve", "co", "me", "de", "hi", "ri", "ro", "ic", "ne", "ea",
		"ra", "ce", "li", "ch", "ll", "be", "ma", "si", "om", "ur",
		"ke", "ey", "di", "pa", "ss", "ac", "pr", "tr", "ta", "sk",
		"gh", "wh", "ai", "ak", "ab", "sg", "sc", "un", "ut", "ex",
		"gl", "ts", "py", "po", "pe", "pl", "sh", "sp", "ct", "rt",
		"et", "ec", "cr", "iv", "va":
		return 100
	}
	return 20
}

func (s *Scrubber) scanSlice(text []byte, matches *[]rawMatch) {
	n := len(text)
	if n < 2 {
		return
	}
	var nextBuf [64]int
	var nextPos []int
	if len(s.rules) <= len(nextBuf) {
		nextPos = nextBuf[:len(s.rules)]
	} else {
		nextPos = make([]int, len(s.rules))
	}
	bm := &s.bitmap
	for i := 0; i < n-1; i++ {
		k := uint16(text[i])<<8 | uint16(text[i+1])
		if bm[k>>6]&(1<<(k&63)) == 0 {
			continue
		}
		s.checkCandidates(text, i, k, nextPos, matches)
	}
}

func (s *Scrubber) checkCandidates(text []byte, sigPos int, k uint16, nextPos []int, matches *[]rawMatch) {
	entries := s.bucketEntries(k)
	n := len(text)
	for _, e := range entries {
		litStart := sigPos - int(e.sigOff)
		if litStart < nextPos[e.ruleIdx] {
			continue
		}
		litEnd := litStart + len(e.lit)
		if litStart < 0 || litEnd > n {
			continue
		}
		if e.fold {
			if !equalFoldASCII(text[litStart:litEnd], e.lit) {
				continue
			}
		} else {
			if string(text[litStart:litEnd]) != e.lit {
				continue
			}
		}

		r := &s.rules[e.ruleIdx]
		if r.preCheck != nil && !r.preCheck(text, litStart) {
			continue
		}

		if r.customScan != nil {
			fullStart, fullEnd, secStart, secEnd, ok := r.customScan(text, litStart)
			if !ok {
				continue
			}
			if fullEnd > nextPos[e.ruleIdx] {
				nextPos[e.ruleIdx] = fullEnd
			}
			if s.isAllowlisted(text[fullStart:fullEnd], text[secStart:secEnd]) {
				continue
			}
			*matches = append(*matches, rawMatch{
				ruleIdx:  e.ruleIdx,
				priority: r.priority,
				start:    secStart,
				end:      secEnd,
			})
			continue
		}

		if r.prefixAnchored {
			if !checkLeftBoundary(text, litStart, r.leftBoundary) {
				continue
			}
			winEnd := min(n, litStart+r.winAfter)
			var loc []int
			if r.secretGroup == 0 {
				loc = r.re.FindIndex(text[litStart:winEnd])
			} else {
				loc = r.re.FindSubmatchIndex(text[litStart:winEnd])
			}
			if loc == nil {
				continue
			}
			if end := litStart + loc[1]; end > nextPos[e.ruleIdx] {
				nextPos[e.ruleIdx] = end
			}
			s.acceptMatch(text, litStart, loc, e.ruleIdx, r, matches)
			continue
		}

		winStart := max(0, litStart-r.winBefore)
		winEnd := min(n, litEnd+r.winAfter)
		locs := r.re.FindAllSubmatchIndex(text[winStart:winEnd], -1)
		matched := false
		for _, loc := range locs {
			fullStart := winStart + loc[0]
			fullEnd := winStart + loc[1]
			if !r.isCustom && (fullStart > litStart || fullEnd < litEnd) {
				continue
			}
			matched = true
			if fullEnd > nextPos[e.ruleIdx] {
				nextPos[e.ruleIdx] = fullEnd
			}
			s.acceptMatch(text, winStart, loc, e.ruleIdx, r, matches)
		}
		if !matched && r.isCustom {
			if jump := litEnd + r.winBefore; jump > nextPos[e.ruleIdx] {
				nextPos[e.ruleIdx] = jump
			}
		}
	}
}

func (s *Scrubber) acceptMatch(text []byte, base int, loc []int, ruleIdx uint16, r *compiledRule, matches *[]rawMatch) {
	fullStart := base + loc[0]
	fullEnd := base + loc[1]
	if !checkLeftBoundary(text, fullStart, r.leftBoundary) {
		return
	}
	if !checkRightBoundary(text, fullEnd, r.rightBoundary) {
		return
	}

	secStart, secEnd := fullStart, fullEnd
	if r.secretGroup > 0 {
		g := r.secretGroup * 2
		if g+1 >= len(loc) || loc[g] < 0 || loc[g+1] < 0 {
			return
		}
		secStart = base + loc[g]
		secEnd = base + loc[g+1]
	}
	if secStart >= secEnd {
		return
	}
	if !checkLeftBoundary(text, secStart, r.secretLeftBoundary) {
		return
	}
	if !checkRightBoundary(text, secEnd, r.secretRightBoundary) {
		return
	}

	full := text[fullStart:fullEnd]
	secret := text[secStart:secEnd]
	if s.isAllowlisted(full, secret) {
		return
	}

	body := secret
	if r.prefixLen > 0 && len(secret) > r.prefixLen {
		body = secret[r.prefixLen:]
	}
	if r.minUnique > 0 && uniqueASCII(body) < r.minUnique {
		return
	}
	if r.maxRun > 0 && maxCharRun(body) >= r.maxRun {
		return
	}
	if r.minEntropy > 0 && shannonEntropy(body) < r.minEntropy {
		return
	}
	if !r.isCustom && r.prefixLen > 0 && hasPlaceholderSubstring(body) {
		return
	}
	if r.validate != nil && !r.validate(full, secret) {
		return
	}

	*matches = append(*matches, rawMatch{
		ruleIdx:  ruleIdx,
		priority: r.priority,
		start:    secStart,
		end:      secEnd,
	})
}

func (s *Scrubber) isAllowlisted(full, secret []byte) bool {
	if _, ok := builtInStopwords[string(secret)]; ok {
		return true
	}
	if _, ok := s.stopwords[string(secret)]; ok {
		return true
	}
	if len(s.allowHashes) > 0 {
		sum := sha256.Sum256(secret)
		if _, ok := s.allowHashes[sum]; ok {
			return true
		}
	}
	if len(full) != len(secret) {
		if _, ok := builtInStopwords[string(full)]; ok {
			return true
		}
		if _, ok := s.stopwords[string(full)]; ok {
			return true
		}
		if len(s.allowHashes) > 0 {
			sum := sha256.Sum256(full)
			if _, ok := s.allowHashes[sum]; ok {
				return true
			}
		}
	}
	return false
}

func checkLeftBoundary(text []byte, pos int, kind boundaryKind) bool {
	if pos <= 0 {
		return true
	}
	prev := text[pos-1]
	switch kind {
	case boundaryNone:
		return true
	case boundaryWord:
		return !isWordByte(prev)
	case boundaryNotDigit:
		return prev < '0' || prev > '9'
	case boundaryNotBase64:
		return !isBase64Char(prev)
	default:
		return true
	}
}

func checkRightBoundary(text []byte, pos int, kind boundaryKind) bool {
	if pos >= len(text) {
		return true
	}
	next := text[pos]
	switch kind {
	case boundaryNone:
		return true
	case boundaryWord:
		return !isWordByte(next)
	case boundaryNotBase64:
		return !isBase64Char(next)
	case boundaryNotB2:
		return !isWordByte(next) && next != '/' && next != '+' && next != '-'
	case boundaryNotGeneric:
		if next == '(' {
			return false
		}
		return !isWordByte(next) && next != '/' && next != '+' && next != '.' && next != '=' && next != '-'
	default:
		return true
	}
}

func isWordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isBase64Char(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '+' || b == '/' || b == '='
}

func toLowerASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + 32
	}
	return b
}

func equalFoldASCII(b []byte, lowerLit string) bool {
	if len(b) != len(lowerLit) {
		return false
	}
	for i := 0; i < len(b); i++ {
		if toLowerASCII(b[i]) != lowerLit[i] {
			return false
		}
	}
	return true
}

func shannonEntropy(b []byte) float64 {
	if len(b) == 0 {
		return 0
	}
	var counts [256]int
	for _, c := range b {
		counts[c]++
	}
	inv := 1.0 / float64(len(b))
	var ent float64
	for _, n := range counts {
		if n > 0 {
			p := float64(n) * inv
			ent -= p * math.Log2(p)
		}
	}
	return ent
}

func uniqueASCII(b []byte) int {
	var seen [4]uint64
	n := 0
	for _, c := range b {
		bit := uint64(1) << (c & 63)
		if seen[c>>6]&bit == 0 {
			seen[c>>6] |= bit
			n++
		}
	}
	return n
}

func maxCharRun(b []byte) int {
	if len(b) == 0 {
		return 0
	}
	best, cur := 1, 1
	for i := 1; i < len(b); i++ {
		if b[i] == b[i-1] {
			cur++
			if cur > best {
				best = cur
			}
		} else {
			cur = 1
		}
	}
	return best
}

func hasPlaceholderSubstring(b []byte) bool {
	lower := strings.ToLower(string(b))
	for _, p := range []string{"example", "placeholder", "your_token", "your-token", "your_key", "your-key", "redacted", "dummy", "changeme"} {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return false
}

func validateAWSAccessKey(_, secret []byte) bool {
	return !strings.Contains(strings.ToUpper(string(secret)), "EXAMPLE")
}

func validateAWSSecretKey(_, secret []byte) bool {
	upper := strings.ToUpper(string(secret))
	if strings.Contains(upper, "EXAMPLE") || strings.Contains(upper, "PLACEHOLDER") || strings.Contains(upper, "REDACTED") {
		return false
	}
	return charClasses(secret) >= 2
}

func validateSlackWebhook(full, _ []byte) bool {
	idx := bytes.LastIndexByte(full, '/')
	if idx < 0 || idx+1 >= len(full) {
		return false
	}
	tail := full[idx+1:]
	if len(tail) < 16 {
		return false
	}
	if maxCharRun(tail) >= 8 || shannonEntropy(tail) < 2.8 {
		return false
	}
	return !hasPlaceholderSubstring(full)
}

func validateDiscordWebhook(full, _ []byte) bool {
	idx := bytes.LastIndexByte(full, '/')
	if idx < 0 || idx+1 >= len(full) {
		return false
	}
	tok := full[idx+1:]
	return maxCharRun(tok) < 10 && shannonEntropy(tok) >= 3.0 && !hasPlaceholderSubstring(tok)
}

func isURLSchemeTail(b byte) bool {
	switch toLowerASCII(b) {
	case 'p', 's', 'l', 'b', 'v', '5', 'h':
		return true
	}
	return false
}

func isSupportedURLScheme(b []byte) bool {
	switch strings.ToLower(string(b)) {
	case "http", "https", "postgres", "postgresql", "mysql", "mariadb",
		"redis", "rediss", "mongodb", "mongodb+srv", "amqp", "amqps",
		"ftp", "ftps", "sftp", "socks5", "socks5h":
		return true
	}
	return false
}

func hasURLAtBeforeSlash(text []byte, litStart int) bool {
	if litStart <= 0 || !isURLSchemeTail(text[litStart-1]) {
		return false
	}
	end := min(len(text), litStart+3+390)
	firstColon := -1
	lastAt := -1
	for i := litStart + 3; i < end; i++ {
		switch text[i] {
		case '@':
			if firstColon >= 0 {
				lastAt = i
			}
		case ':':
			if firstColon < 0 {
				if i-(litStart+3) > 128 {
					return false
				}
				firstColon = i
			}
		case '/', ' ', '\t', '\r', '\n', '"', '\'', '`', '<', '>':
			goto done
		}
	}
done:
	if firstColon < 0 || lastAt < 0 {
		return false
	}
	passLen := lastAt - firstColon - 1
	return passLen >= 6 && passLen <= 256
}

func scanURLCredentials(text []byte, litStart int) (int, int, int, int, bool) {
	if litStart <= 0 || !isURLSchemeTail(text[litStart-1]) {
		return 0, 0, 0, 0, false
	}
	schemeStart := litStart
	minStart := max(0, litStart-14)
	for schemeStart > minStart {
		c := text[schemeStart-1]
		if isASCIIAlpha(c) || (c >= '0' && c <= '9') || c == '+' {
			schemeStart--
			continue
		}
		break
	}
	if schemeStart == litStart || !checkLeftBoundary(text, schemeStart, boundaryWord) {
		return 0, 0, 0, 0, false
	}
	if !isSupportedURLScheme(text[schemeStart:litStart]) {
		return 0, 0, 0, 0, false
	}

	end := min(len(text), litStart+3+390)
	firstColon := -1
	lastAt := -1
	for i := litStart + 3; i < end; i++ {
		switch text[i] {
		case '@':
			if firstColon >= 0 {
				lastAt = i
			}
		case ':':
			if firstColon < 0 {
				if i-(litStart+3) > 128 {
					return 0, 0, 0, 0, false
				}
				firstColon = i
			}
		case '/', ' ', '\t', '\r', '\n', '"', '\'', '`', '<', '>':
			goto done
		}
	}
done:
	if firstColon < 0 || lastAt < 0 {
		return 0, 0, 0, 0, false
	}
	passStart := firstColon + 1
	passEnd := lastAt
	if passEnd-passStart < 6 || passEnd-passStart > 256 {
		return 0, 0, 0, 0, false
	}
	if !validateURLPassword(text[schemeStart:lastAt+1], text[passStart:passEnd]) {
		return 0, 0, 0, 0, false
	}
	return schemeStart, lastAt + 1, passStart, passEnd, true
}

func hasOpenAISkBefore(text []byte, litStart int) bool {
	start := max(0, litStart-320)
	return bytes.Contains(text[start:litStart], []byte("sk-"))
}

func hasDiscordDotPair(text []byte, litStart int) bool {
	start := litStart + 7
	end := min(len(text), litStart+170)
	if start >= end {
		return false
	}
	if nl := bytes.IndexByte(text[start:end], '\n'); nl >= 0 {
		end = start + nl
	}
	p := start
	for p < end {
		idx := bytes.IndexByte(text[p:end], '.')
		if idx < 0 {
			return false
		}
		j := p + idx
		if j+7 < end && text[j+7] == '.' && j+34 <= end {
			return true
		}
		p = j + 1
	}
	return false
}

func hasDigitBeforeColon(text []byte, litStart int) bool {
	return litStart >= 8 && text[litStart-1] >= '0' && text[litStart-1] <= '9'
}

func hasAssignAfterKeyword(text []byte, litStart int) bool {
	end := min(len(text), litStart+40)
	i := litStart
	for i < end && (isWordByte(text[i]) || text[i] == '-' || text[i] == '.') {
		i++
	}
	for i < end && (text[i] == ' ' || text[i] == '\t') {
		i++
	}
	return i < end && (text[i] == '=' || text[i] == ':')
}

var urlPasswordPlaceholders = map[string]struct{}{
	"pass": {}, "pass123": {}, "passwd": {}, "password": {}, "secret": {},
	"token": {}, "apikey": {}, "api_key": {}, "changeme": {}, "placeholder": {},
	"example": {}, "dummy": {}, "test": {}, "testing": {}, "mysecret": {},
	"mypassword": {}, "yourpassword": {}, "your_password": {}, "your-password": {},
	"redacted": {}, "xxxxxx": {}, "123456": {}, "12345678": {}, "postgres": {},
	"root": {}, "admin": {}, "guest": {}, "default": {}, "null": {}, "none": {},
	"undefined": {}, "p@ssword": {}, "password123": {},
}

func validateURLPassword(_, secret []byte) bool {
	if len(secret) < 6 {
		return false
	}
	switch secret[0] {
	case '$', '{', '<', '%', '[':
		return false
	}
	lower := strings.ToLower(string(secret))
	if _, bad := urlPasswordPlaceholders[lower]; bad {
		return false
	}
	for _, sub := range []string{"redacted", "placeholder", "your_", "your-", "changeme", "example", "dummy"} {
		if strings.Contains(lower, sub) {
			return false
		}
	}
	if uniqueASCII(secret) < 4 || maxCharRun(secret) >= 6 || shannonEntropy(secret) < 2.0 {
		return false
	}
	return true
}

func isB64URLChar(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_' || b == '-'
}

func scanJWT(text []byte, litStart int) (int, int, int, int, bool) {
	if !checkLeftBoundary(text, litStart, boundaryWord) {
		return 0, 0, 0, 0, false
	}
	const maxJWTLen = 65536
	limit := min(len(text), litStart+maxJWTLen)

	p := litStart + 3
	for p < limit && isB64URLChar(text[p]) {
		p++
	}
	if p-litStart < 13 || p >= limit || text[p] != '.' {
		return 0, 0, 0, 0, false
	}
	seg1 := text[litStart:p]
	p++

	if p+3 > limit || text[p] != 'e' || text[p+1] != 'y' || text[p+2] != 'J' {
		return 0, 0, 0, 0, false
	}
	seg2Start := p
	p += 3
	for p < limit && isB64URLChar(text[p]) {
		p++
	}
	if p-seg2Start < 13 || p >= limit || text[p] != '.' {
		return 0, 0, 0, 0, false
	}
	seg2 := text[seg2Start:p]
	p++

	sigStart := p
	for p < limit && isB64URLChar(text[p]) {
		p++
	}
	sigEnd := p
	if sigEnd-sigStart < 16 {
		return 0, 0, 0, 0, false
	}
	if !checkRightBoundary(text, sigEnd, boundaryWord) {
		return 0, 0, 0, 0, false
	}
	sig := text[sigStart:sigEnd]
	if !validateJWTParts(seg1, seg2, sig) {
		return 0, 0, 0, 0, false
	}
	return litStart, sigEnd, sigStart, sigEnd, true
}

func validateJWTParts(seg1, seg2, sig []byte) bool {
	if uniqueASCII(sig) < 6 || maxCharRun(sig) >= 10 || shannonEntropy(sig) < 2.8 {
		return false
	}
	hdrBytes, err := decodeBase64URL(seg1)
	if err != nil || len(hdrBytes) < 2 || hdrBytes[0] != '{' || !bytes.Contains(hdrBytes, []byte(`"alg"`)) {
		return false
	}
	var hdr map[string]any
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		return false
	}
	alg, ok := hdr["alg"].(string)
	if !ok || alg == "" {
		return false
	}

	payBytes, err := decodeBase64URL(seg2)
	if err != nil || len(payBytes) < 2 || payBytes[0] != '{' {
		return false
	}
	var claims map[string]any
	if err := json.Unmarshal(payBytes, &claims); err != nil {
		return false
	}
	if sub, _ := claims["sub"].(string); sub == "1234567890" {
		if name, _ := claims["name"].(string); name == "John Doe" {
			return false
		}
	}
	return true
}

func decodeBase64URL(b []byte) ([]byte, error) {
	b = bytes.TrimRight(b, "=")
	dst := make([]byte, base64.RawURLEncoding.DecodedLen(len(b)))
	n, err := base64.RawURLEncoding.Decode(dst, b)
	if err != nil {
		return nil, err
	}
	return dst[:n], nil
}

func validateGenericEnvSecret(_, secret []byte) bool {
	if len(secret) < 16 {
		return false
	}
	switch secret[0] {
	case '$', '{', '<', '%', '/', '[':
		return false
	}
	s := string(secret)
	lower := strings.ToLower(s)
	for _, pfx := range []string{"./", "../", "http://", "https://"} {
		if strings.HasPrefix(lower, pfx) {
			return false
		}
	}
	for _, sub := range []string{"example", "dummy", "changeme", "placeholder", "your_", "your-", "xxxx", "test_", "fake", "redacted", "sample", "default"} {
		if strings.Contains(lower, sub) {
			return false
		}
	}
	if isDottedIdentifier(s) {
		return false
	}
	return charClasses(secret) >= 2
}

func isDottedIdentifier(s string) bool {
	if !strings.ContainsRune(s, '.') {
		return false
	}
	parts := strings.Split(s, ".")
	if len(parts) < 2 {
		return false
	}
	for _, p := range parts {
		if len(p) == 0 {
			return false
		}
		if !isASCIIAlpha(p[0]) && p[0] != '_' {
			return false
		}
		for i := 1; i < len(p); i++ {
			if !isWordByte(p[i]) && p[i] != '-' {
				return false
			}
		}
	}
	return true
}

func charClasses(b []byte) int {
	var lower, upper, digit, sym bool
	for _, c := range b {
		switch {
		case c >= 'a' && c <= 'z':
			lower = true
		case c >= 'A' && c <= 'Z':
			upper = true
		case c >= '0' && c <= '9':
			digit = true
		case c != '_' && c != '-' && c != '.':
			sym = true
		}
	}
	n := 0
	if lower {
		n++
	}
	if upper {
		n++
	}
	if digit {
		n++
	}
	if sym {
		n++
	}
	return n
}

func scanPEM(text []byte, litStart int) (int, int, int, int, bool) {
	limit := min(len(text), litStart+32768)
	hdrLoc := pemHeaderRe.FindIndex(text[litStart:limit])
	if hdrLoc == nil {
		return 0, 0, 0, 0, false
	}
	pos := litStart + hdrLoc[1]
	pos = skipHorizSpace(text, pos, limit)

	// Single-line space-separated PEM (header <base64> optional footer).
	if next, ok := consumePEMBreak(text, pos, limit); !ok {
		runStart := pos
		for pos < limit && isBase64Char(text[pos]) {
			pos++
		}
		body := text[runStart:pos]
		if len(body) < 64 || shannonEntropy(body) < 3.0 || maxCharRun(body) >= 16 {
			return 0, 0, 0, 0, false
		}
		end := pos
		after := skipHorizSpace(text, pos, limit)
		if fLoc := pemFooterRe.FindIndex(text[after:limit]); fLoc != nil {
			end = after + fLoc[1]
		}
		return litStart, end, litStart, end, true
	} else {
		pos = next
	}

	// Optional RFC1421/PGP armor header lines before base64 body.
	for range 16 {
		p := skipPEMLinePrefix(text, pos, limit)
		if next, ok := consumePEMBreak(text, p, limit); ok {
			pos = next
			continue
		}
		if pemArmorHdr.FindIndex(text[p:limit]) != nil {
			endLine, afterLine := advanceToPEMBreak(text, p, limit)
			if endLine == afterLine {
				return 0, 0, 0, 0, false
			}
			pos = afterLine
			continue
		}
		break
	}

	var b64Buf []byte
	lastGoodEnd := 0
	for pos < limit {
		lineStart := skipPEMLinePrefix(text, pos, limit)
		if fLoc := pemFooterRe.FindIndex(text[lineStart:limit]); fLoc != nil {
			lastGoodEnd = lineStart + fLoc[1]
			break
		}
		runStart := lineStart
		p := lineStart
		for p < limit && isBase64Char(text[p]) {
			p++
		}
		runLen := p - runStart
		if runLen == 0 {
			break
		}
		afterRun := skipHorizSpace(text, p, limit)
		nextLine, hasBreak := consumePEMBreak(text, afterRun, limit)
		atFooter := !hasBreak && afterRun < limit && pemFooterRe.FindIndex(text[afterRun:limit]) != nil
		atDelim := !hasBreak && afterRun == p && afterRun < limit && isPEMEndDelim(text[afterRun])
		if !hasBreak && afterRun < limit && !atFooter && !atDelim {
			break
		}
		if runLen < 16 {
			// Accept short final base64 line or PGP CRC24 (=XXXX) only if followed by footer.
			if !hasBreak {
				if atFooter {
					fLoc := pemFooterRe.FindIndex(text[afterRun:limit])
					b64Buf = append(b64Buf, text[runStart:p]...)
					lastGoodEnd = afterRun + fLoc[1]
				}
				break
			}
			if !nextLineHasPEMFooter(text, nextLine, limit) {
				break
			}
		}
		b64Buf = append(b64Buf, text[runStart:p]...)
		lastGoodEnd = p
		if !hasBreak {
			if atFooter {
				fLoc := pemFooterRe.FindIndex(text[afterRun:limit])
				lastGoodEnd = afterRun + fLoc[1]
			}
			break
		}
		pos = nextLine
	}

	if len(b64Buf) < 64 || shannonEntropy(b64Buf) < 3.0 || maxCharRun(b64Buf) >= 16 {
		return 0, 0, 0, 0, false
	}
	return litStart, lastGoodEnd, litStart, lastGoodEnd, true
}

// skipPEMLinePrefix skips horizontal indentation plus optional tool-output line
// prefixes (cat -n, nl, Read N→, grep/rg path:N:, L2:, markdown >, diff +/-).
func skipPEMLinePrefix(b []byte, pos, limit int) int {
	p := skipHorizSpace(b, pos, limit)
	if p >= limit || pemFooterRe.FindIndex(b[p:limit]) != nil {
		return p
	}

	// Markdown quote, pipe, or diff marker.
	switch b[p] {
	case '>', '|':
		p = skipHorizSpace(b, p+1, limit)
		if p >= limit || pemFooterRe.FindIndex(b[p:limit]) != nil {
			return p
		}
	case '-':
		if p+1 < limit && b[p+1] != '-' {
			p = skipHorizSpace(b, p+1, limit)
			if p >= limit || pemFooterRe.FindIndex(b[p:limit]) != nil {
				return p
			}
		}
	case '+':
		if p+1 < limit && (b[p+1] == ' ' || b[p+1] == '\t' || b[p+1] == '-') {
			p = skipHorizSpace(b, p+1, limit)
			if p >= limit || pemFooterRe.FindIndex(b[p:limit]) != nil {
				return p
			}
		}
	}

	// Optional L<digits>: prefix (e.g. "L2: ").
	if (b[p] == 'L' || b[p] == 'l') && p+1 < limit && b[p+1] >= '0' && b[p+1] <= '9' {
		q := p + 1
		for q < limit && q-(p+1) < 8 && b[q] >= '0' && b[q] <= '9' {
			q++
		}
		if q < limit && b[q] == ':' {
			return skipHorizSpace(b, q+1, limit)
		}
	}

	// Leading line number: <digits> followed by tab, literal \t, UTF-8 →, :, or |.
	if b[p] >= '0' && b[p] <= '9' {
		q := p
		for q < limit && q-p < 8 && b[q] >= '0' && b[q] <= '9' {
			q++
		}
		if next, ok := consumeLineNumSep(b, q, limit); ok {
			return skipHorizSpace(b, next, limit)
		}
	}

	// grep -n / rg -n / rg -C prefix: <path>:<digits>: or <path>-<digits>-.
	maxScan := min(limit, p+220)
	for q := p; q < maxScan; q++ {
		c := b[q]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '"' {
			break
		}
		if (c == ':' || c == '-') && q > p && q+1 < maxScan && b[q+1] >= '0' && b[q+1] <= '9' {
			r := q + 1
			for r < maxScan && r-(q+1) < 8 && b[r] >= '0' && b[r] <= '9' {
				r++
			}
			if r < maxScan && b[r] == c {
				return skipHorizSpace(b, r+1, limit)
			}
		}
	}

	return p
}

func consumeLineNumSep(b []byte, q, limit int) (int, bool) {
	if q >= limit {
		return q, false
	}
	if b[q] == '\t' {
		return q + 1, true
	}
	if b[q] == '\\' && q+1 < limit && b[q+1] == 't' {
		return q + 2, true
	}
	s := skipHorizSpace(b, q, limit)
	if s >= limit {
		return q, false
	}
	if b[s] == ':' || b[s] == '|' {
		return s + 1, true
	}
	// UTF-8 right arrow U+2192 (→): 0xE2 0x86 0x92
	if s+3 <= limit && b[s] == 0xe2 && b[s+1] == 0x86 && b[s+2] == 0x92 {
		return s + 3, true
	}
	return q, false
}

func isPEMEndDelim(b byte) bool {
	switch b {
	case '"', '\'', '`', '}', ']', ')', ',', ';', '<', '>':
		return true
	}
	return false
}

func skipHorizSpace(b []byte, i, limit int) int {
	for i < limit {
		if b[i] == ' ' || b[i] == '\t' {
			i++
			continue
		}
		if b[i] == '\\' && i+1 < limit && b[i+1] == 't' {
			i += 2
			continue
		}
		break
	}
	return i
}

func consumePEMBreak(b []byte, i, limit int) (int, bool) {
	if i >= limit {
		return i, false
	}
	switch b[i] {
	case '\n':
		return i + 1, true
	case '\r':
		if i+1 < limit && b[i+1] == '\n' {
			return i + 2, true
		}
		return i + 1, true
	case '\\':
		if i+1 < limit && b[i+1] == 'n' {
			return i + 2, true
		}
		if i+3 < limit && b[i+1] == 'r' && b[i+2] == '\\' && b[i+3] == 'n' {
			return i + 4, true
		}
	}
	return i, false
}

func advanceToPEMBreak(b []byte, i, limit int) (int, int) {
	for i < limit {
		if next, ok := consumePEMBreak(b, i, limit); ok {
			return i, next
		}
		i++
	}
	return i, i
}

func nextLineHasPEMFooter(b []byte, pos, limit int) bool {
	p := skipPEMLinePrefix(b, pos, limit)
	if pemFooterRe.FindIndex(b[p:limit]) != nil {
		return true
	}
	// PGP armor CRC-24 line (=XXXX) immediately before footer.
	if p+5 <= limit && b[p] == '=' && isBase64Char(b[p+1]) && isBase64Char(b[p+2]) && isBase64Char(b[p+3]) && isBase64Char(b[p+4]) {
		q := skipHorizSpace(b, p+5, limit)
		if next, ok := consumePEMBreak(b, q, limit); ok {
			r := skipPEMLinePrefix(b, next, limit)
			return pemFooterRe.FindIndex(b[r:limit]) != nil
		}
	}
	return false
}
