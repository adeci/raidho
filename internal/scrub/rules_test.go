package scrub

import (
	"encoding/base64"
	"strings"
	"testing"
)

func makeJWT(headerJSON, payloadJSON, sig string) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(headerJSON)) + "." + enc([]byte(payloadJSON)) + "." + sig
}

func TestAllBuiltInRulesPositiveAndNegative(t *testing.T) {
	defaultScrubber := newTestScrubber(t, Config{})
	genericScrubber := newTestScrubber(t, Config{EnableRules: []string{"generic_env_secret"}})

	realJWT := makeJWT(`{"alg":"HS256","typ":"JWT"}`, `{"sub":"usr_928374","role":"admin","iat":1700000000}`, "a9B8c7D6e5F4g3H2i1J0k9L8m7N6o5P4q3R2s1T0u9V")
	jwtIOSample := makeJWT(`{"alg":"HS256","typ":"JWT"}`, `{"sub":"1234567890","name":"John Doe","iat":1516239022}`, "SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c")
	jwtIOSampleV2 := makeJWT(`{"alg":"HS256","typ":"JWT"}`, `{"sub":"1234567890","name":"John Doe","admin":true,"iat":1516239022}`, "KMUFsIDTnFmyG3nMiGM6H9FNFUROf3wh7SmqJp-QV30")
	nonJSONDotted := "eyJub3Rqc29uMTIzNDU2Nzg5MA.eyJub3Rqc29uOTg3NjU0MzIxMA.a9B8c7D6e5F4g3H2i1J0k9L8m7N6o5P4"

	pemBody := "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7o3x9Q2zR1wE5\ntY8uK4mN6pL9vX2cB0fD5gH7jK1lM3nP5qR8sT0uV2wX4yZ6aB8cD0eF2gH4iJ6k"
	fullPEM := "-----BEGIN RSA PRIVATE KEY-----\n" + pemBody + "\n-----END RSA PRIVATE KEY-----"
	truncPEM := "-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjEAAAAABG5vbmUAAAAEbm9uZQAAAAAAAAABAAAAMwAAAAtzc2gtZWQyNTUxOQAAACB8x9Q2zR1wE5tY8uK4mN6p"
	litNewlinePEM := `-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7o3x9Q2zR1wE5tY8uK4mN\n-----END PRIVATE KEY-----`

	long84 := "aB1cD2eF3gH4iJ5kL6mN7oP8qR9sT0uV1wX2yZ3aB4cD5eF6gH7iJ8kL9mN0oP1qR2sT3uV4wX5yZ6aB7cD8"
	hex64 := "0123456789abcdef1234567890fedcba0123456789abcdef1234567890fedcba"
	ageBody58 := "QPZRY9X8GF2TVDW0S3JN54KHCE6MUA7LQPZRY9X8GF2TVDW0S3JN54KHCE"

	cases := []struct {
		rule      string
		scrubber  *Scrubber
		positives []string
		negatives []string
	}{
		{
			rule:      "raidho_client_key",
			positives: []string{"Bearer raidho_" + hex64},
			negatives: []string{"raidho_" + strings.Repeat("a", 64), "raidho_short", "xraidho_" + hex64},
		},
		{
			rule:      "anthropic_api_key",
			positives: []string{"ANTHROPIC_API_KEY=sk-ant-api03-" + long84},
			negatives: []string{"sk-ant-api03-short", "sk-ant-api03-" + strings.Repeat("a", 90)},
		},
		{
			rule:      "anthropic_admin_key",
			positives: []string{"sk-ant-admin01-" + long84},
			negatives: []string{"sk-ant-admin01-short"},
		},
		{
			rule:      "anthropic_oauth_token",
			positives: []string{"sk-ant-oat01-" + long84},
			negatives: []string{"sk-ant-oat01-raidho", "sk-ant-oat01-short"},
		},
		{
			rule:      "anthropic_oauth_refresh",
			positives: []string{"sk-ant-ort01-" + long84},
			negatives: []string{"sk-ant-ort01-short"},
		},
		{
			rule: "openai_api_key",
			positives: []string{
				"sk-proj-aB1cD2eF3gH4iJ5kL6mN7oP8qR9sT0uV1wX2yZ3T3BlbkFJaB1cD2eF3gH4iJ5kL6mN7oP8qR9sT0uV1wX2yZ3",
				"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",
			},
			negatives: []string{"sk-proj-short", "sk-notanopenaikey12345678901234567890"},
		},
		{
			rule:      "openrouter_api_key",
			positives: []string{"sk-or-v1-" + hex64},
			negatives: []string{"sk-or-v1-short", "sk-or-v1-" + strings.Repeat("0", 64)},
		},
		{
			rule:      "xai_api_key",
			positives: []string{"xai-" + long84[:80]},
			negatives: []string{"xai-short", "xai-" + strings.Repeat("x", 80)},
		},
		{
			rule:      "huggingface_token",
			positives: []string{"hf_AbCdEfGhIjKlMnOpQrStUvWxYzAbCdEfGh"},
			negatives: []string{"hf_short", "hf_" + strings.Repeat("a", 34)},
		},
		{
			rule:      "groq_api_key",
			positives: []string{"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"},
			negatives: []string{"gsk_short", "gsk_" + strings.Repeat("a", 52)},
		},
		{
			rule:      "aws_access_key_id",
			positives: []string{"AKIA47CR2N3P5Q7R6S2T", "ASIA72MN4P6Q7R3S5T7U", "ABIA47CR2N3P5Q7R6S2T"},
			negatives: []string{"AKIAIOSFODNN7EXAMPLE", "AKIA47CR2N3P5EXAMPLE", "AKIAAAAAAAAAAAAAAAAA"},
		},
		{
			rule:      "aws_secret_access_key",
			positives: []string{`AWS_SECRET_ACCESS_KEY="k9LmN2pQ7rS4tU8vW1xY6zA3bC5dE0fG+hI/jK2l"`, `PROD_AWS_SECRET_KEY=k9LmN2pQ7rS4tU8vW1xY6zA3bC5dE0fG+hI/jK2l`},
			negatives: []string{`AWS_SECRET_ACCESS_KEY="wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"`, `AWS_SECRET_ACCESS_KEY="aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"`},
		},
		{
			rule:      "gcp_api_key",
			positives: []string{"AIzaSyD4k9LmN2pQ7rS4tU8vW1xY6zA3bC5dE0f"},
			negatives: []string{"AIzaShort", "AIza" + strings.Repeat("x", 35)},
		},
		{
			rule:      "cloudflare_api_token",
			positives: []string{"cfut_aB1cD2eF3gH4iJ5kL6mN7oP8qR9sT0uV1wX2yZ3a0123abcd"},
			negatives: []string{"cfut_short", "cfut_" + strings.Repeat("a", 48)},
		},
		{
			rule:      "cloudflare_origin_ca",
			positives: []string{"v1.0-0123456789abcdef12345678-" + hex64 + hex64 + "0123456789abcdef12"},
			negatives: []string{"v1.0-short-token"},
		},
		{
			rule:      "tailscale_key",
			positives: []string{"tskey-auth-k9LmN2pQ7rCNTRL-aB1cD2eF3gH4iJ5kL6mN7oP8qR9sT0uV"},
			negatives: []string{"tskey-auth-short", "tskey-placeholder-only"},
		},
		{
			rule:      "backblaze_b2_key",
			positives: []string{`B2_APPLICATION_KEY=K004aB1cD2eF3gH4iJ5kL6mN7oP8qR9`},
			negatives: []string{`K004aB1cD2eF3gH4iJ5kL6mN7oP8qR9`}, // unanchored bare K00 must NOT match
		},
		{
			rule:      "digitalocean_token",
			positives: []string{"dop_v1_" + hex64, "doo_v1_" + hex64},
			negatives: []string{"dop_v1_" + strings.Repeat("0", 64), "dop_v1_short"},
		},
		{
			rule:      "supabase_token",
			positives: []string{"sbp_0123456789abcdef1234567890fedcba01234567"},
			negatives: []string{"sbp_short", "sbp_" + strings.Repeat("a", 40)},
		},
		{
			rule:      "vault_token",
			positives: []string{"hvs.CAESIJ9kLmN2pQ7rS4tU8vW1xY6zA3bC5dE0fG2h"},
			negatives: []string{"hvs.short", "hvs." + strings.Repeat("x", 30)},
		},
		{
			rule:      "1password_token",
			positives: []string{"ops_eyJ" + long84 + "aB1cD2eF3gH4iJ5kL6mN7oP8qR9sT0uV", "A3-K9LM2P-Q7RS4T-U8VW1-XY6ZA-3BC5D"},
			negatives: []string{"ops_eyJshort", "A3-SHORT"},
		},
		{
			rule:      "github_pat",
			positives: []string{"ghp_a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8"},
			negatives: []string{"ghp_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx", "ghp_short", "my_ghp_a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8"},
		},
		{
			rule:      "github_oauth",
			positives: []string{"gho_a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8"},
			negatives: []string{"gho_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		},
		{
			rule:      "github_app_token",
			positives: []string{"ghu_a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8", "ghs_a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8"},
			negatives: []string{"ghs_000000000000000000000000000000000000"},
		},
		{
			rule:      "github_refresh_token",
			positives: []string{"ghr_a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8s9T0u1V2w3X4"},
			negatives: []string{"ghr_short"},
		},
		{
			rule:      "github_fine_grained_pat",
			positives: []string{"github_pat_" + long84[:82]},
			negatives: []string{"github_pat_short", "github_pat_" + strings.Repeat("a", 82)},
		},
		{
			rule:      "gitlab_pat",
			positives: []string{"glpat-aB1cD2eF3gH4iJ5kL6mN7oP8"},
			negatives: []string{"glpat-short", "glpat-xxxxxxxxxxxxxxxxxxxx"},
		},
		{
			rule:      "gitlab_token",
			positives: []string{"gloas-aB1cD2eF3gH4iJ5kL6mN7oP8", "glrt-aB1cD2eF3gH4iJ5kL6mN7oP8"},
			negatives: []string{"gloas-short"},
		},
		{
			rule:      "npm_token",
			positives: []string{"npm_a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8"},
			negatives: []string{"npm_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"},
		},
		{
			rule:      "pypi_token",
			positives: []string{"pypi-AgEIcHlwaS5vcmc" + long84[:60]},
			negatives: []string{"pypi-AgEIcHlwaS5vcmcshort"},
		},
		{
			rule:      "stripe_secret_key",
			positives: []string{"sk_live_aB1cD2eF3gH4iJ5kL6mN7oP8", "rk_test_aB1cD2eF3gH4iJ5kL6mN7oP8", "sk_prod_aB1cD2eF3gH4iJ5kL6mN7oP8"},
			negatives: []string{"pk_live_aB1cD2eF3gH4iJ5kL6mN7oP8", "pk_test_aB1cD2eF3gH4iJ5kL6mN7oP8", "sk_live_xxxxxxxxxxxxxxxxxxxxxxxx"},
		},
		{
			rule:      "stripe_webhook_secret",
			positives: []string{"whsec_aB1cD2eF3gH4iJ5kL6mN7oP8qR9sT0uV"},
			negatives: []string{"whsec_short", "whsec_" + strings.Repeat("x", 32)},
		},
		{
			rule: "slack_token",
			positives: []string{
				"xoxb-123456789012-1234567890123-aB1cD2eF3gH4iJ5kL6mN7oP8",
				"xoxp-123456789012-123456789012-123456789012-0123456789abcdef1234567890fedcba",
				"xapp-1-A0123456789-1234567890123-0123456789abcdef1234567890fedcba0123456789abcdef",
			},
			negatives: []string{"xoxb-your-token-here", "xoxb-test-token-placeholder", "xoxp-not-digits-here"},
		},
		{
			rule:      "slack_webhook",
			positives: []string{"https://hooks.slack.com/services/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"},
			negatives: []string{"https://hooks.slack.com/services/T00000000/B00000000/XXXXXXXXXXXXXXXXXXXXXXXX"},
		},
		{
			rule:      "discord_webhook",
			positives: []string{"https://discord.com/api/webhooks/123456789012345678/" + long84[:68]},
			negatives: []string{"https://discord.com/api/webhooks/12345/short"},
		},
		{
			rule:      "discord_bot_token",
			positives: []string{"DISCORD_BOT_TOKEN=MTIzNDU2Nzg5MDEyMzQ1Njc4OTA1.GhIjKl.aB1cD2eF3gH4iJ5kL6mN7oP8qR9sT0uV"},
			negatives: []string{"MTIzNDU2Nzg5MDEyMzQ1Njc4OTA1.GhIjKl.aB1cD2eF3gH4iJ5kL6mN7oP8qR9sT0uV"}, // bare without discord context
		},
		{
			rule:      "telegram_bot_token",
			positives: []string{"TELEGRAM_BOT_TOKEN=123456789:AAHdqTcvCH1vGWJxfSeofSAs0K5PALDsaw2", "https://api.telegram.org/bot123456789:AAHdqTcvCH1vGWJxfSeofSAs0K5PALDsaw2/getMe"},
			negatives: []string{"123456789:AAHdqTcvCH1vGWJxfSeofSAs0K5PALDsaw2"}, // bare without telegram/tg_ context
		},
		{
			rule:      "sendgrid_api_key",
			positives: []string{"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"},
			negatives: []string{"SG.short.key"},
		},
		{
			rule:      "linear_api_key",
			positives: []string{"lin_api_aB1cD2eF3gH4iJ5kL6mN7oP8qR9sT0uV1wX2yZ3a"},
			negatives: []string{"lin_api_short", "lin_api_" + strings.Repeat("x", 40)},
		},
		{
			rule:      "grafana_token",
			positives: []string{"glsa_aB1cD2eF3gH4iJ5kL6mN7oP8qR9sT0uV1wX2yZ3a", "glc_aB1cD2eF3gH4iJ5kL6mN7oP8qR9sT0uV1wX2yZ3a"},
			negatives: []string{"glsa_short"},
		},
		{
			rule:      "private_key_pem",
			positives: []string{fullPEM, truncPEM, litNewlinePEM},
			negatives: []string{
				`// detect -----BEGIN PRIVATE KEY----- headers` + "\nfunc foo() { return bar }",
				"-----BEGIN PRIVATE KEY-----\nshort\n-----END PRIVATE KEY-----",
				"-----BEGIN PRIVATE KEY-----\n" + strings.Repeat("A", 80) + "\n-----END PRIVATE KEY-----",
			},
		},
		{
			rule:      "age_secret_key",
			positives: []string{"AGE-SECRET-KEY-1" + ageBody58},
			negatives: []string{"ENC[AES256_GCM,data:abc123def456,iv:xyz789,tag:123456,type:str]", "AGE-SECRET-KEY-1SHORT"},
		},
		{
			rule:      "url_credentials",
			positives: []string{"postgres://appuser:Tr0ub4dor99Secret@db.internal:5432/prod", "redis://:rEdIs99SecretKey@127.0.0.1:6379/0"},
			negatives: []string{
				"https://github.com/adeci/raidho",
				"postgres://user:password@localhost:5432/db",
				"https://user:pass@example.com",
				"https://user:secret@example.com",
				"https://user:${DB_PASS}@example.com",
				"https://user:<password>@example.com",
				"https://example.com/path user@example.com",
			},
		},
		{
			rule:      "jwt",
			positives: []string{"Authorization: Bearer " + realJWT},
			negatives: []string{jwtIOSample, jwtIOSampleV2, nonJSONDotted},
		},
		{
			rule:      "generic_env_secret",
			scrubber:  genericScrubber,
			positives: []string{`DB_PASSWORD="Kj9mP2xL8vR4nW7qZ1"`, `MASTER_KEY=9f8e7d6c5b4a3210fedcba9876543210`},
			negatives: []string{
				`apiKey: "sk-ant-oat01-raidho"`,
				`apiKey: process.env.ANTHROPIC_API_KEY`,
				`privateKey = config.sops.secrets.db_pass`,
				`API_KEY="your_api_key_placeholder_value"`,
				`SECRET="my_very_long_snake_case_identifier"`,
				`PASSWORD="https://example.com/auth/login"`,
				`API_KEY="${ANTHROPIC_API_KEY_VALUE}"`,
			},
		},
	}

	// Ensure every single built-in rule is covered by this table.
	covered := make(map[string]bool, len(cases))
	for _, tc := range cases {
		covered[tc.rule] = true
		sc := tc.scrubber
		if sc == nil {
			sc = defaultScrubber
		}
		for _, pos := range tc.positives {
			res, err := sc.ScrubText(1, Redact, []byte(pos))
			if err != nil {
				t.Errorf("%s positive %q: err=%v", tc.rule, pos, err)
				continue
			}
			if res.Hits == 0 || res.RuleCounts[tc.rule] == 0 {
				t.Errorf("%s positive did NOT match: %q (hits=%d counts=%v)", tc.rule, pos, res.Hits, res.RuleCounts)
			}
		}
		for _, neg := range tc.negatives {
			res, err := sc.ScrubText(1, Redact, []byte(neg))
			if err != nil {
				t.Errorf("%s negative %q: err=%v", tc.rule, neg, err)
				continue
			}
			if res.Hits != 0 {
				t.Errorf("%s negative FALSE POSITIVE: %q -> %s (counts=%v)", tc.rule, neg, res.Body, res.RuleCounts)
			}
		}
	}
	for _, r := range builtInRules {
		if !covered[r.id] {
			t.Errorf("built-in rule %q has no test case in TestAllBuiltInRulesPositiveAndNegative", r.id)
		}
	}
}

func TestGenericEnvSecretOffByDefault(t *testing.T) {
	s := newTestScrubber(t, Config{})
	in := []byte(`DB_PASSWORD="Kj9mP2xL8vR4nW7qZ1"`)
	res, err := s.ScrubText(1, Redact, in)
	if err != nil {
		t.Fatal(err)
	}
	if res.Hits != 0 || res.Changed {
		t.Fatalf("generic_env_secret should be OFF by default, got hits=%d body=%s", res.Hits, res.Body)
	}
}

func TestSurgicalReplacementsAndOverlaps(t *testing.T) {
	s := newTestScrubber(t, Config{})

	// 1. url_credentials redacts ONLY password.
	u := []byte("postgres://appuser:Tr0ub4dor99Secret@db.internal:5432/prod")
	res, err := s.ScrubText(1, Redact, u)
	if err != nil {
		t.Fatal(err)
	}
	out := string(res.Body)
	if !strings.HasPrefix(out, "postgres://appuser:[REDACTED:url_credentials:") || !strings.HasSuffix(out, "]@db.internal:5432/prod") {
		t.Fatalf("url_credentials output unexpected: %s", out)
	}

	// 2. jwt redacts ONLY the 3rd signature segment.
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	pay := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"usr_42","scope":"read"}`))
	sig := "a9B8c7D6e5F4g3H2i1J0k9L8m7N6o5P4q3R2s1T0u9V"
	res, err = s.ScrubText(1, Redact, []byte(hdr+"."+pay+"."+sig))
	if err != nil {
		t.Fatal(err)
	}
	out = string(res.Body)
	wantPrefix := hdr + "." + pay + ".[REDACTED:jwt:"
	if !strings.HasPrefix(out, wantPrefix) || !strings.HasSuffix(out, "]") || strings.Contains(out, sig) {
		t.Fatalf("jwt output unexpected: %s", out)
	}

	// 3. Overlapping https://oauth2:glpat-...@ produces one clean gitlab_pat replacement.
	ov := []byte("git clone https://oauth2:glpat-aB1cD2eF3gH4iJ5kL6mN7oP8@gitlab.com/org/repo.git")
	res, err = s.ScrubText(1, Redact, ov)
	if err != nil {
		t.Fatal(err)
	}
	out = string(res.Body)
	if res.Hits != 1 || res.RuleCounts["gitlab_pat"] != 1 || res.RuleCounts["url_credentials"] != 0 {
		t.Fatalf("overlap counts unexpected: hits=%d counts=%v out=%s", res.Hits, res.RuleCounts, out)
	}
	if !strings.HasPrefix(out, "git clone https://oauth2:[REDACTED:gitlab_pat:") || !strings.HasSuffix(out, "]@gitlab.com/org/repo.git") {
		t.Fatalf("overlap output unexpected: %s", out)
	}

	// 4. Truncated PEM stops before following prose instead of swallowing the rest of the file.
	truncWithTail := []byte("before\n-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7o3x9Q2zR1wE5tY8uK4mN\nnormal prose after key should survive intact")
	res, err = s.ScrubText(1, Redact, truncWithTail)
	if err != nil {
		t.Fatal(err)
	}
	out = string(res.Body)
	if res.Hits != 1 || !strings.HasPrefix(out, "before\n[REDACTED:private_key_pem:") || !strings.HasSuffix(out, "]\nnormal prose after key should survive intact") {
		t.Fatalf("truncated PEM swallowed tail or failed: %q", out)
	}

	// 5. url_credentials handles raw '@' inside password.
	atURL := []byte("https://appuser:p4ss@w0rd99@db.example.com/app")
	res, err = s.ScrubText(1, Redact, atURL)
	if err != nil {
		t.Fatal(err)
	}
	out = string(res.Body)
	if res.Hits != 1 || !strings.HasPrefix(out, "https://appuser:[REDACTED:url_credentials:") || !strings.HasSuffix(out, "]@db.example.com/app") {
		t.Fatalf("raw @ in URL password failed: %s", out)
	}
}

func TestPrefixedAndLineNumberedPEM(t *testing.T) {
	s := newTestScrubber(t, Config{})
	b1 := "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7o3x9Q2zR1wE5"
	b2 := "tY8uK4mN6pL9vX2cB0fD5gH7jK1lM3nP5qR8sT0uV2wX4yZ6aB8cD0eF2gH4iJ6k"

	cases := []struct {
		name string
		in   string
		tail string
	}{
		{
			name: "cat_n_complete",
			in:   "     1\t-----BEGIN RSA PRIVATE KEY-----\n     2\t" + b1 + "\n     3\t" + b2 + "\n     4\t-----END RSA PRIVATE KEY-----",
		},
		{
			name: "cat_n_truncated",
			in:   "     1\t-----BEGIN RSA PRIVATE KEY-----\n     2\t" + b1 + "\n     3\t" + b2 + "\n     4\tnormal prose tail",
			tail: "\n     4\tnormal prose tail",
		},
		{
			name: "read_arrow_complete",
			in:   "  1→-----BEGIN OPENSSH PRIVATE KEY-----\n  2→" + b1 + "\n  3→" + b2 + "\n  4→-----END OPENSSH PRIVATE KEY-----",
		},
		{
			name: "read_arrow_truncated",
			in:   "  1→-----BEGIN OPENSSH PRIVATE KEY-----\n  2→" + b1 + "\n  3→" + b2 + "\n  4→following code line",
			tail: "\n  4→following code line",
		},
		{
			name: "grep_n_complete",
			in:   "keys/prod.pem:1:-----BEGIN PRIVATE KEY-----\nkeys/prod.pem:2:" + b1 + "\nkeys/prod.pem:3:" + b2 + "\nkeys/prod.pem:4:-----END PRIVATE KEY-----",
		},
		{
			name: "grep_n_truncated",
			in:   "keys/prod.pem:1:-----BEGIN PRIVATE KEY-----\nkeys/prod.pem:2:" + b1 + "\nkeys/prod.pem:3:" + b2 + "\nkeys/prod.pem:4:end of output",
			tail: "\nkeys/prod.pem:4:end of output",
		},
		{
			name: "L_prefix_complete",
			in:   "L1: -----BEGIN PRIVATE KEY-----\nL2: " + b1 + "\nL3: " + b2 + "\nL4: -----END PRIVATE KEY-----",
		},
		{
			name: "L_prefix_truncated",
			in:   "L1: -----BEGIN PRIVATE KEY-----\nL2: " + b1 + "\nL3: " + b2 + "\nL4: regular text here",
			tail: "\nL4: regular text here",
		},
		{
			name: "quote_complete",
			in:   "> -----BEGIN EC PRIVATE KEY-----\n> " + b1 + "\n> " + b2 + "\n> -----END EC PRIVATE KEY-----",
		},
		{
			name: "quote_truncated",
			in:   "> -----BEGIN EC PRIVATE KEY-----\n> " + b1 + "\n> " + b2 + "\n> trailing markdown note",
			tail: "\n> trailing markdown note",
		},
		{
			name: "diff_minus_complete",
			in:   "- -----BEGIN PRIVATE KEY-----\n-" + b1 + "\n-" + b2 + "\n------END PRIVATE KEY-----",
		},
		{
			name: "literal_escaped_cat_n",
			in:   `     1\t-----BEGIN PRIVATE KEY-----\n     2\t` + b1 + `\n     3\t` + b2 + `\n     4\t-----END PRIVATE KEY-----`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := s.ScrubText(1, Redact, []byte(tc.in))
			if err != nil {
				t.Fatal(err)
			}
			out := string(res.Body)
			if res.Hits != 1 || res.RuleCounts["private_key_pem"] != 1 {
				t.Fatalf("hits=%d counts=%v out=%q", res.Hits, res.RuleCounts, out)
			}
			if strings.Contains(out, b1) || strings.Contains(out, b2) {
				t.Fatalf("PEM body leaked: %q", out)
			}
			if tc.tail != "" && !strings.HasSuffix(out, tc.tail) {
				t.Fatalf("truncated PEM swallowed tail; want suffix %q, got %q", tc.tail, out)
			}
		})
	}

	// Negative: line-numbered code referencing PEM header must not match.
	neg := []byte("   1\t// -----BEGIN PRIVATE KEY-----\n   2\tfunc parsePEM() { return }\n")
	res, err := s.ScrubText(1, Redact, neg)
	if err != nil || res.Hits != 0 {
		t.Fatalf("numbered code comment false positive: hits=%d body=%q", res.Hits, res.Body)
	}
}

func TestLongEntraStyleJWT(t *testing.T) {
	s := newTestScrubber(t, Config{})
	var groups strings.Builder
	groups.WriteString(`{"sub":"usr_entra","groups":[`)
	for i := range 240 {
		if i > 0 {
			groups.WriteByte(',')
		}
		groups.WriteString(`"11111111-2222-3333-4444-555555555555"`)
	}
	groups.WriteString(`]}`)
	sig := "a9B8c7D6e5F4g3H2i1J0k9L8m7N6o5P4q3R2s1T0u9V"
	longJWT := makeJWT(`{"alg":"RS256","typ":"JWT","kid":"k1"}`, groups.String(), sig)
	if len(longJWT) < 12000 {
		t.Fatalf("expected >=12KB JWT fixture, got %d bytes", len(longJWT))
	}

	res, err := s.ScrubText(1, Redact, []byte("Bearer "+longJWT))
	if err != nil {
		t.Fatal(err)
	}
	out := string(res.Body)
	if res.Hits != 1 || res.RuleCounts["jwt"] != 1 {
		t.Fatalf("long JWT missed: hits=%d counts=%v", res.Hits, res.RuleCounts)
	}
	if strings.Contains(out, sig) || !strings.Contains(out, ".[REDACTED:jwt:") {
		t.Fatalf("long JWT signature not cleanly redacted")
	}
}
