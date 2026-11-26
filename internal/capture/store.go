package capture

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "github.com/ncruces/go-sqlite3/driver" // registers "sqlite3"
)

const (
	// DefaultMaxQueueBytes is the default in-memory byte budget for queued
	// captures awaiting asynchronous SQLite writes (256 MiB).
	DefaultMaxQueueBytes = 256 << 20
)

var (
	// ErrNotFound is returned by Get when no capture matches the requested ID.
	ErrNotFound = errors.New("capture not found")
	// ErrClosed is returned by Prune when called after Close.
	ErrClosed = errors.New("capture store closed")
)

// Options configures a capture Store.
type Options struct {
	// MaxQueueBytes bounds the total in-memory bytes of queued captures waiting
	// for the writer goroutine. Defaults to DefaultMaxQueueBytes when <= 0.
	MaxQueueBytes int64
	// Log receives asynchronous write warnings. Defaults to slog.Default().
	Log *slog.Logger
	// Now returns the current time. Defaults to time.Now.
	Now func() time.Time
	// OnDrop is invoked (if non-nil) whenever Enqueue drops an item because the
	// byte budget is full or the store is closed.
	OnDrop func()
}

// Store persists captured LLM request/response payloads in a dedicated SQLite
// database with content-addressed zstd blob deduplication.
type Store struct {
	db            *sql.DB
	path          string
	maxQueueBytes int64
	log           *slog.Logger
	now           func() time.Time
	onDrop        func()

	mu          sync.Mutex
	closed      bool
	work        []workItem
	workHead    int
	queuedBytes int64
	wake        chan struct{} // buffered(1), never closed

	done      chan struct{} // closed by writerLoop on exit
	closeOnce sync.Once
	closeErr  error

	dropped atomic.Int64

	statsMu     sync.Mutex
	statsValid  bool
	statsAt     time.Time
	statsGen    uint64
	statsCached Stats

	// Owned exclusively by writerLoop.
	bodyCache    *bodyCache
	walChmodDone bool
}

// Open opens or creates the capture SQLite database at path with 0600 file
// permissions, enables incremental auto-vacuum and WAL mode, runs schema
// migrations, and starts the background writer goroutine.
func Open(ctx context.Context, path string, opts Options) (*Store, error) {
	if path == "" {
		return nil, errors.New("capture store path is empty")
	}

	isMemory := path == ":memory:"
	if !isMemory && !strings.HasPrefix(path, "file:") {
		if dir := filepath.Dir(path); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return nil, fmt.Errorf("create capture dir %s: %w", dir, err)
			}
		}
		// Pre-create with 0600 BEFORE sql.Open so SQLite's -wal and -shm files
		// inherit 0600 permissions as well.
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, fmt.Errorf("create %s: %w", path, err)
		}
		if err := f.Close(); err != nil {
			return nil, fmt.Errorf("close %s: %w", path, err)
		}
	}

	dsn := buildDSN(path, isMemory)
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	if isMemory {
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
	} else {
		db.SetMaxOpenConns(4)
		db.SetMaxIdleConns(4)
	}

	if err := migrate(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate %s: %w", path, err)
	}
	if !isMemory && !strings.HasPrefix(path, "file:") {
		chmodSidecars0600(path)
	}

	maxQueue := opts.MaxQueueBytes
	if maxQueue <= 0 {
		maxQueue = DefaultMaxQueueBytes
	}
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	s := &Store{
		db:            db,
		path:          path,
		maxQueueBytes: maxQueue,
		log:           log,
		now:           nowFn,
		onDrop:        opts.OnDrop,
		wake:          make(chan struct{}, 1),
		done:          make(chan struct{}),
		bodyCache:     newBodyCache(),
	}
	go s.writerLoop()
	return s, nil
}

func buildDSN(path string, isMemory bool) string {
	const pragmas = "_pragma=busy_timeout(10000)" +
		"&_pragma=journal_mode(WAL)" +
		"&_pragma=synchronous(NORMAL)" +
		"&_pragma=foreign_keys(1)" +
		"&_txlock=immediate"
	if isMemory {
		return "file::memory:?" + pragmas
	}
	if strings.HasPrefix(path, "file:") {
		if strings.Contains(path, "?") {
			return path + "&" + pragmas
		}
		return path + "?" + pragmas
	}
	u := url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(path),
		RawQuery: pragmas,
	}
	return u.String()
}

// migrations[i] advances user_version from i to i+1. Append only.
var migrations = []string{
	`
CREATE TABLE blobs (
	hash          BLOB PRIMARY KEY,
	codec         INTEGER NOT NULL,
	kind          TEXT NOT NULL,
	media_type    TEXT NOT NULL DEFAULT '',
	raw_bytes     INTEGER NOT NULL,
	stored_bytes  INTEGER NOT NULL,
	data          BLOB NOT NULL,
	first_seen_ms INTEGER NOT NULL
);

CREATE TABLE captures (
	id                 INTEGER PRIMARY KEY AUTOINCREMENT,
	ts                 INTEGER NOT NULL,
	request_id         TEXT NOT NULL,
	key_id             INTEGER NOT NULL,
	key_name           TEXT NOT NULL,
	route              TEXT NOT NULL,
	format             TEXT NOT NULL,
	model              TEXT NOT NULL,
	upstream           TEXT NOT NULL,
	account            TEXT NOT NULL,
	sticky_key         TEXT NOT NULL,
	stream             INTEGER NOT NULL,
	status             INTEGER NOT NULL,
	outcome            TEXT NOT NULL,
	error_code         TEXT NOT NULL,
	ttft_ms            INTEGER NOT NULL,
	duration_ms        INTEGER NOT NULL,
	in_tok             INTEGER NOT NULL,
	cache_read_tok     INTEGER NOT NULL,
	cache_write_tok    INTEGER NOT NULL,
	out_tok            INTEGER NOT NULL,
	reasoning_tok      INTEGER NOT NULL,
	cost_micros        INTEGER NOT NULL,
	req_headers        BLOB NOT NULL,
	req_headers_codec  INTEGER NOT NULL,
	req_envelope_hash  BLOB NOT NULL REFERENCES blobs(hash),
	req_raw_bytes      INTEGER NOT NULL,
	resp_headers       BLOB NOT NULL,
	resp_headers_codec INTEGER NOT NULL,
	resp_content_type  TEXT NOT NULL,
	resp_body          BLOB NOT NULL,
	resp_codec         INTEGER NOT NULL,
	resp_raw_bytes     INTEGER NOT NULL,
	resp_truncated     INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX idx_captures_ts ON captures(ts);
CREATE INDEX idx_captures_request_id ON captures(request_id);
CREATE INDEX idx_captures_key_ts ON captures(key_name, ts);
CREATE INDEX idx_captures_model_ts ON captures(model, ts);
CREATE INDEX idx_captures_sticky_ts ON captures(sticky_key, ts);
CREATE INDEX idx_captures_env ON captures(req_envelope_hash);

CREATE TABLE capture_blobs (
	capture_id INTEGER NOT NULL REFERENCES captures(id) ON DELETE CASCADE,
	hash       BLOB NOT NULL REFERENCES blobs(hash),
	PRIMARY KEY (capture_id, hash)
) WITHOUT ROWID;
CREATE INDEX idx_capture_blobs_hash ON capture_blobs(hash);
`,
}

func migrate(ctx context.Context, db *sql.DB) error {
	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("read user_version: %w", err)
	}
	if version > len(migrations) {
		return fmt.Errorf("schema version %d is newer than this binary (%d)", version, len(migrations))
	}
	if version == 0 {
		// Enable incremental auto-vacuum BEFORE the first CREATE TABLE so Prune
		// can reclaim freed pages without a full blocking VACUUM later.
		if _, err := db.ExecContext(ctx, "PRAGMA auto_vacuum = INCREMENTAL; VACUUM"); err != nil {
			return fmt.Errorf("set auto_vacuum: %w", err)
		}
	}
	for i := version; i < len(migrations); i++ {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", i+1)); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
	}
	return nil
}

// Dropped returns the total number of captures dropped by Enqueue due to a full
// byte budget or late calls after Close.
func (s *Store) Dropped() int64 {
	return s.dropped.Load()
}

// Flush blocks until all captures enqueued prior to Flush have been committed
// by the writer goroutine, or ctx is cancelled.
func (s *Store) Flush(ctx context.Context) error {
	done := make(chan struct{})
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		select {
		case <-s.done:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.work = append(s.work, workItem{kind: workFlush, flushDone: done})
	s.signalLocked()
	s.mu.Unlock()

	select {
	case <-done:
		return nil
	case <-s.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close marks the store closed (causing subsequent Enqueue calls to drop
// without panicking), waits for the writer goroutine to drain all queued work,
// checkpoints the WAL, and closes SQLite. Safe to call multiple times.
func (s *Store) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.signalLocked()
		s.mu.Unlock()

		<-s.done

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = s.db.ExecContext(ctx, "PRAGMA optimize")
		_, _ = s.db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
		s.closeErr = s.db.Close()
	})
	return s.closeErr
}

func (s *Store) signalLocked() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// chmodSidecars0600 enforces 0600 permissions on SQLite WAL/SHM sidecar files
// (ncruces/go-sqlite3's pure-Go VFS opens sidecars with mode 0666 & ~umask).
func chmodSidecars0600(path string) {
	if path == "" || path == ":memory:" || strings.HasPrefix(path, "file:") {
		return
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Chmod(path+suffix, 0o600)
	}
}
