package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

func open(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "router.db")
	st, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st, path
}

func version(t *testing.T, st *Store) int {
	t.Helper()
	var v int
	if err := st.db.QueryRowContext(context.Background(), "PRAGMA user_version").Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestMigrateFromEmpty(t *testing.T) {
	ctx := context.Background()
	st, path := open(t)
	if v := version(t, st); v != len(migrations) {
		t.Fatalf("version = %d; want %d", v, len(migrations))
	}
	for _, table := range []string{"keys", "accounts", "static_upstreams", "models", "prices", "attempts"} {
		var n int
		if err := st.DB().QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&n); err != nil || n != 1 {
			t.Errorf("table %s missing", table)
		}
	}
	var mode string
	st.DB().QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode)
	var sync, fk int
	st.DB().QueryRowContext(ctx, `PRAGMA synchronous`).Scan(&sync)
	st.DB().QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk)
	if mode != "wal" || sync != 2 || fk != 1 {
		t.Errorf("journal_mode=%s synchronous=%d foreign_keys=%d; want wal, 2 (FULL), 1", mode, sync, fk)
	}

	st.Close()
	again, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if v := version(t, again); v != len(migrations) {
		t.Errorf("version after reopen = %d", v)
	}

	again.DB().ExecContext(ctx, `PRAGMA user_version = 999`)
	again.Close()
	if _, err := Open(ctx, path); err == nil {
		t.Error("opened a database newer than the binary")
	}
}

// Migration 2 on a database from before it: the rows of a static upstream
// without a price provider, recorded as $0, wait for a price again, and the
// stored models stay.
func TestMigrateOwnListPrices(t *testing.T) {
	ctx := context.Background()
	all := migrations
	defer func() { migrations = all }()
	migrations = all[:1]
	st, path := open(t)
	for _, q := range []string{
		`INSERT INTO static_upstreams (name, base_url, auth, formats, price_provider, created_at)
			VALUES ('unlid', 'https://u', 'bearer', 'chat', '', 0), ('groq', 'https://g', 'bearer', 'chat', 'groq', 0)`,
		`INSERT INTO attempts (request_id, ts, route, upstream, model, status, outcome, duration_ms, input, output, cost_micros) VALUES
			('unlid', 1, 'chat', 'unlid', 'unlid/m', 200, 'completed', 5, 100, 10, 0),
			('groq', 2, 'chat', 'groq', 'groq/m', 200, 'completed', 5, 100, 10, 0),
			('claude', 3, 'messages', 'claude', 'claude-x', 200, 'completed', 5, 100, 10, 700)`,
		`INSERT INTO models (upstream, id, display_name) VALUES ('unlid', 'm', 'M')`,
	} {
		if _, err := st.DB().ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()

	migrations = all
	st, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	rows, err := st.DB().QueryContext(ctx, `SELECT request_id, cost_micros FROM attempts ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]sql.NullInt64{}
	for rows.Next() {
		var id string
		var cost sql.NullInt64
		if err := rows.Scan(&id, &cost); err != nil {
			t.Fatal(err)
		}
		got[id] = cost
	}
	if got["unlid"].Valid || got["groq"] != (sql.NullInt64{Valid: true}) || got["claude"] != (sql.NullInt64{Int64: 700, Valid: true}) {
		t.Errorf("costs after the migration = %+v", got)
	}
	models, err := st.Models(ctx)
	if err != nil || !reflect.DeepEqual(models["unlid"], []upstream.Model{{ID: "m", DisplayName: "M"}}) {
		t.Errorf("models = %+v, %v", models, err)
	}
}

func TestModelFacts(t *testing.T) {
	ctx := context.Background()
	st, _ := open(t)
	want := []upstream.Model{
		{
			ID: "a", DisplayName: "A", ContextWindow: 262144, MaxOutputTokens: 65536, Released: fromMS(1790000000000),
			Hidden: true, Reasoning: new(false), Images: new(true),
			Rates: &upstream.Rates{Input: 0.24, Output: 0.96, CacheRead: 0.084, CacheWrite: 0.24},
			Tiers: []upstream.Tier{{Size: 128000, Rates: upstream.Rates{Input: 0.48, Output: 1.92}}},
		},
		{ID: "b"},
	}
	if err := st.ReplaceModels(ctx, "unlid", want); err != nil {
		t.Fatal(err)
	}
	got, err := st.Models(ctx)
	if err != nil || !reflect.DeepEqual(got["unlid"], want) {
		t.Errorf("models = %+v, %v\nwant %+v", got["unlid"], err, want)
	}
}

func TestOpenSpecialPath(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state?a=1#frag%20space.db")
	st, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("open special path: %v", err)
	}
	var autoVacuum int
	if err := st.DB().QueryRowContext(ctx, "PRAGMA auto_vacuum").Scan(&autoVacuum); err != nil {
		t.Fatal(err)
	}
	if autoVacuum != 2 {
		t.Errorf("auto_vacuum = %d; want 2 (INCREMENTAL)", autoVacuum)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close special path: %v", err)
	}
}

func TestAccounts(t *testing.T) {
	ctx := context.Background()
	st, _ := open(t)
	now := time.UnixMilli(1763800000000)
	creds := upstream.Credentials{AccessToken: "at", RefreshToken: "rt", ExpiresAt: now.Add(time.Hour), AccountID: "acct-1"}
	id, err := st.InsertAccount(ctx, Account{Kind: "codex", Alias: "one", Label: "a@example.com", Plan: "pro", Credentials: creds}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.InsertAccount(ctx, Account{Kind: "codex", Alias: "one"}, now); !errors.Is(err, ErrExists) {
		t.Errorf("duplicate alias: %v", err)
	}
	quota := []byte(`{"windows":[]}`)
	state := AccountState{Status: StatusAuthError, CoolingUntil: now.Add(time.Hour), Plan: "pro", Quota: quota}
	if err := st.SaveAccountState(ctx, id, state); err != nil {
		t.Fatal(err)
	}
	rotated := upstream.Credentials{AccessToken: "at2", RefreshToken: "rt2", ExpiresAt: now.Add(2 * time.Hour), AccountID: "acct-1"}
	if err := st.SaveLogin(ctx, id, rotated, "b@example.com", ""); err != nil {
		t.Fatal(err)
	}
	// Empty label on re-login preserves the stored e-mail.
	if err := st.SaveLogin(ctx, id, rotated, "", ""); err != nil {
		t.Fatal(err)
	}
	list, err := st.Accounts(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("accounts = %v, %v", list, err)
	}
	a := list[0]
	if a.Status != StatusActive || !a.CoolingUntil.Equal(now.Add(time.Hour)) || a.Plan != "pro" ||
		a.Credentials != rotated || a.Label != "b@example.com" || string(a.Quota) != string(quota) {
		t.Errorf("after re-login: %+v", a)
	}
	if err := st.DeleteAccount(ctx, id, now); err != nil {
		t.Fatal(err)
	}
	var alias, label, upID, at, rt string
	if err := st.DB().QueryRowContext(ctx,
		`SELECT alias, label, upstream_account_id, access_token, refresh_token FROM accounts WHERE id = ?`, id).
		Scan(&alias, &label, &upID, &at, &rt); err != nil {
		t.Fatal(err)
	}
	if alias != "one" || label != "" || upID != "" || at != "" || rt != "" {
		t.Errorf("after delete: alias=%q label=%q upstream_account_id=%q at=%q rt=%q", alias, label, upID, at, rt)
	}
	if list, _ := st.Accounts(ctx); len(list) != 0 {
		t.Errorf("removed account listed: %+v", list)
	}
	if err := st.SaveCredentials(ctx, id, creds); !errors.Is(err, ErrNotFound) {
		t.Errorf("credentials saved on a removed account: %v", err)
	}
	if _, err := st.InsertAccount(ctx, Account{Kind: "codex", Alias: "one"}, now); err != nil {
		t.Errorf("alias of a removed account: %v", err)
	}
}

func TestPrune(t *testing.T) {
	ctx := context.Background()
	st, _ := open(t)
	old := time.UnixMilli(1700000000000)
	for i := range 3 {
		if _, err := st.DB().ExecContext(ctx, `
			INSERT INTO attempts (request_id, ts, route, status, outcome, duration_ms)
			VALUES ('r', ?, 'chat', 200, 'completed', 1)`, old.Add(time.Duration(i)*24*time.Hour).UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	n, err := st.Prune(ctx, old.Add(36*time.Hour))
	if err != nil || n != 2 {
		t.Fatalf("pruned %d, %v; want 2", n, err)
	}
}

func TestMigrateKeyCaptureAndToggle(t *testing.T) {
	ctx := context.Background()
	all := migrations
	defer func() { migrations = all }()
	migrations = all[:2]
	st, path := open(t)
	now := time.UnixMilli(1763800000000)
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO keys (name, hash, created_at, inflight_cap, allow) VALUES ('legacy', X'01020304', ?, 16, '*')`,
		ms(now)); err != nil {
		t.Fatal(err)
	}
	st.Close()

	migrations = all
	st, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if v := version(t, st); v != len(migrations) {
		t.Fatalf("version = %d; want %d", v, len(migrations))
	}

	list, err := st.Keys(ctx)
	if err != nil || len(list) != 1 || list[0].Name != "legacy" || list[0].Capture {
		t.Fatalf("legacy keys after v3 migration = %+v, %v", list, err)
	}

	if _, err := st.InsertKey(ctx, Key{
		Name: "captured", Hash: []byte{5, 6, 7, 8}, CreatedAt: now, Cap: 8, Allow: []string{"*"}, Capture: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetKeyCapture(ctx, "legacy", true); err != nil {
		t.Fatal(err)
	}
	if err := st.SetKeyCapture(ctx, "captured", false); err != nil {
		t.Fatal(err)
	}
	list, err = st.Keys(ctx)
	if err != nil || len(list) != 2 {
		t.Fatalf("keys = %+v, %v", list, err)
	}
	if !list[0].Capture || list[1].Capture {
		t.Fatalf("capture flags = [%v, %v], want [true, false]", list[0].Capture, list[1].Capture)
	}

	if err := st.RevokeKey(ctx, "legacy", now); err != nil {
		t.Fatal(err)
	}
	if err := st.SetKeyCapture(ctx, "legacy", false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetKeyCapture on revoked key = %v, want ErrNotFound", err)
	}
	if err := st.SetKeyCapture(ctx, "missing", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetKeyCapture on missing key = %v, want ErrNotFound", err)
	}
}

func TestMigrateV4Scrub(t *testing.T) {
	ctx := context.Background()
	all := migrations
	defer func() { migrations = all }()
	migrations = all[:3]
	st, path := open(t)
	now := time.UnixMilli(1763800000000)
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO keys (name, hash, created_at, inflight_cap, allow, capture) VALUES ('legacy', X'01020304', ?, 16, '*', 0)`,
		ms(now)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO attempts (request_id, ts, route, status, outcome, duration_ms) VALUES ('r1', ?, 'messages', 200, 'completed', 5)`,
		ms(now)); err != nil {
		t.Fatal(err)
	}
	st.Close()

	migrations = all
	st, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if v := version(t, st); v != len(migrations) {
		t.Fatalf("version = %d; want %d", v, len(migrations))
	}

	list, err := st.Keys(ctx)
	if err != nil || len(list) != 1 || list[0].Scrub != "off" {
		t.Fatalf("legacy key after v4 = %+v, %v", list, err)
	}

	var hits int
	var rules sql.NullString
	if err := st.DB().QueryRowContext(ctx, `SELECT scrub_hits, scrub_rules FROM attempts WHERE request_id = 'r1'`).Scan(&hits, &rules); err != nil {
		t.Fatal(err)
	}
	if hits != 0 || rules.Valid {
		t.Fatalf("legacy attempt scrub = (%d, %v), want (0, NULL)", hits, rules)
	}

	var idxCount int
	if err := st.DB().QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = 'attempts_scrubbed'`).Scan(&idxCount); err != nil || idxCount != 1 {
		t.Fatalf("attempts_scrubbed index count = %d, %v", idxCount, err)
	}

	if _, err := st.InsertKey(ctx, Key{
		Name: "scrubbed", Hash: []byte{5, 6, 7, 8}, CreatedAt: now, Cap: 8, Allow: []string{"*"}, Scrub: "redact",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetKeyScrub(ctx, "legacy", "block"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetKeyColor(ctx, "legacy", "#c9a25e"); err != nil {
		t.Fatal(err)
	}
	list, err = st.Keys(ctx)
	if err != nil || len(list) != 2 || list[0].Scrub != "block" || list[0].Color != "#c9a25e" || list[1].Scrub != "redact" || list[1].Color != "" {
		t.Fatalf("keys after SetKeyScrub/Color = %+v, %v", list, err)
	}

	if err := st.RevokeKey(ctx, "legacy", now); err != nil {
		t.Fatal(err)
	}
	if err := st.SetKeyScrub(ctx, "legacy", "off"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetKeyScrub on revoked = %v, want ErrNotFound", err)
	}
	if err := st.SetKeyColor(ctx, "legacy", "#112233"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetKeyColor on revoked = %v, want ErrNotFound", err)
	}
	if err := st.SetKeyScrub(ctx, "missing", "redact"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetKeyScrub on missing = %v, want ErrNotFound", err)
	}
	if err := st.SetKeyColor(ctx, "missing", "#112233"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetKeyColor on missing = %v, want ErrNotFound", err)
	}
}
