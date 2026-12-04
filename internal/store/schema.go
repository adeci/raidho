package store

// migrations[i] moves user_version from i to i+1. Append only. Times are Unix
// milliseconds.
var migrations = []string{
	`
CREATE TABLE keys (
	id           INTEGER PRIMARY KEY,
	name         TEXT NOT NULL,
	hash         BLOB NOT NULL UNIQUE, -- SHA-256 of the key; the key itself is never stored
	created_at   INTEGER NOT NULL,
	revoked_at   INTEGER,
	inflight_cap INTEGER NOT NULL,
	allow        TEXT NOT NULL -- comma-separated rules, see keys.ParseAllow
);
CREATE UNIQUE INDEX keys_active_name ON keys(name) WHERE revoked_at IS NULL;

CREATE TABLE accounts (
	id                  INTEGER PRIMARY KEY,
	kind                TEXT NOT NULL,
	alias               TEXT NOT NULL,
	label               TEXT NOT NULL DEFAULT '', -- e-mail; admin only
	plan                TEXT NOT NULL DEFAULT '',
	status              TEXT NOT NULL DEFAULT 'active',
	cooling_until       INTEGER NOT NULL DEFAULT 0,
	access_token        TEXT NOT NULL DEFAULT '',
	refresh_token       TEXT NOT NULL DEFAULT '',
	expires_at          INTEGER NOT NULL DEFAULT 0,
	upstream_account_id TEXT NOT NULL DEFAULT '',
	quota               TEXT, -- JSON of the last observed quota
	quota_at            INTEGER,
	created_at          INTEGER NOT NULL,
	deleted_at          INTEGER
);
CREATE UNIQUE INDEX accounts_live_alias ON accounts(alias) WHERE deleted_at IS NULL;

CREATE TABLE static_upstreams (
	name           TEXT PRIMARY KEY,
	base_url       TEXT NOT NULL,
	auth           TEXT NOT NULL, -- bearer | x-api-key | none
	api_key        TEXT NOT NULL DEFAULT '',
	formats        TEXT NOT NULL, -- comma-separated
	price_provider TEXT NOT NULL DEFAULT '',
	created_at     INTEGER NOT NULL
);

CREATE TABLE models (
	upstream          TEXT NOT NULL,
	id                TEXT NOT NULL,
	display_name      TEXT NOT NULL DEFAULT '',
	context_window    INTEGER NOT NULL DEFAULT 0,
	max_output_tokens INTEGER NOT NULL DEFAULT 0,
	released          INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (upstream, id)
);

-- The last models.dev price table, cut down to catalog models.
CREATE TABLE prices (
	id         INTEGER PRIMARY KEY CHECK (id = 1),
	etag       TEXT NOT NULL,
	fetched_at INTEGER NOT NULL,
	wanted     TEXT NOT NULL, -- JSON array of the price keys the table was cut to
	prices     TEXT NOT NULL  -- JSON object: price key -> price
);

CREATE TABLE attempts (
	id               INTEGER PRIMARY KEY,
	request_id       TEXT NOT NULL,
	ts               INTEGER NOT NULL,
	key_id           INTEGER REFERENCES keys(id),
	session          TEXT NOT NULL DEFAULT '',
	route            TEXT NOT NULL,
	upstream         TEXT NOT NULL DEFAULT '',
	account_id       INTEGER REFERENCES accounts(id),
	model            TEXT NOT NULL DEFAULT '',
	status           INTEGER NOT NULL,
	outcome          TEXT NOT NULL,
	error_code       TEXT,
	tier             TEXT,
	duration_ms      INTEGER NOT NULL,
	ttft_ms          INTEGER,
	sticky           TEXT,
	input            INTEGER,
	cache_read       INTEGER,
	cache_write      INTEGER,
	cache_write_long INTEGER,
	output           INTEGER,
	reasoning        INTEGER,
	cost_micros      INTEGER
);
CREATE INDEX attempts_ts ON attempts(ts);
CREATE INDEX attempts_request ON attempts(request_id);
CREATE INDEX attempts_key ON attempts(key_id, ts);
CREATE INDEX attempts_unpriced ON attempts(upstream, model)
	WHERE cost_micros IS NULL AND (input IS NOT NULL OR output IS NOT NULL);
`,
	`
ALTER TABLE models ADD COLUMN facts TEXT NOT NULL DEFAULT ''; -- JSON, see modelFacts

-- An upstream without a price provider used to cost $0. It is now priced by
-- its own list, so its rows wait for a price.
UPDATE attempts SET cost_micros = NULL
	WHERE upstream IN (SELECT name FROM static_upstreams WHERE price_provider = '');
`,
	`
ALTER TABLE keys ADD COLUMN capture INTEGER NOT NULL DEFAULT 0;
`,
	`
ALTER TABLE keys ADD COLUMN scrub TEXT NOT NULL DEFAULT 'off';
ALTER TABLE attempts ADD COLUMN scrub_hits INTEGER NOT NULL DEFAULT 0;
ALTER TABLE attempts ADD COLUMN scrub_rules TEXT;
CREATE INDEX attempts_scrubbed ON attempts(ts) WHERE scrub_hits > 0;
`,
	`
ALTER TABLE keys ADD COLUMN color TEXT NOT NULL DEFAULT '';
`,
}
