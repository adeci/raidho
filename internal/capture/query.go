package capture

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const (
	defaultListLimit = 100
	exportBatchSize  = 100
	statsCacheTTL    = 30 * time.Second
)

// exportMaxBatchBytes caps cumulative raw payload bytes loaded per keyset export
// batch (minimum 1 row per batch). Overridable in tests.
var exportMaxBatchBytes int64 = 64 << 20

// Filter narrows capture listings and exports. Zero-valued fields are ignored.
type Filter struct {
	Key       string
	Model     string
	Upstream  string
	Account   string
	Route     string
	Format    string
	Outcome   string
	StickyKey string
	RequestID string
	Status    int
	Since     time.Time
	Until     time.Time
	// BeforeID paginates List results (id < BeforeID, newest-first).
	BeforeID int64
	// AfterID paginates Export results (id > AfterID, oldest-first).
	AfterID int64
	// Limit bounds the number of rows returned. List defaults to 100 when <= 0;
	// Export treats <= 0 as unlimited.
	Limit int
}

// Summary contains capture metadata without request/response payloads.
type Summary struct {
	ID              int64     `json:"id"`
	TS              time.Time `json:"ts"`
	RequestID       string    `json:"request_id"`
	KeyID           int64     `json:"key_id"`
	KeyName         string    `json:"key_name"`
	Route           string    `json:"route"`
	Format          string    `json:"format"`
	Model           string    `json:"model"`
	Upstream        string    `json:"upstream"`
	Account         string    `json:"account"`
	StickyKey       string    `json:"sticky_key,omitempty"`
	Stream          bool      `json:"stream"`
	Status          int       `json:"status"`
	Outcome         string    `json:"outcome"`
	ErrorCode       string    `json:"error_code,omitempty"`
	TTFTMS          int64     `json:"ttft_ms"`
	DurationMS      int64     `json:"duration_ms"`
	InTok           int64     `json:"in_tok"`
	CacheReadTok    int64     `json:"cache_read_tok"`
	CacheWriteTok   int64     `json:"cache_write_tok"`
	OutTok          int64     `json:"out_tok"`
	ReasoningTok    int64     `json:"reasoning_tok"`
	CostMicros      int64     `json:"cost_micros"`
	ReqRawBytes     int64     `json:"req_raw_bytes"`
	RespContentType string    `json:"resp_content_type,omitempty"`
	RespRawBytes    int64     `json:"resp_raw_bytes"`
	RespTruncated   bool      `json:"resp_truncated,omitempty"`
}

// Record is a fully hydrated capture containing rehydrated request JSON,
// assembled response JSON, sanitized headers, and optional raw wire response.
type Record struct {
	Summary
	ReqHeaders  http.Header     `json:"req_headers,omitempty"`
	Request     json.RawMessage `json:"request,omitempty"`
	RespHeaders http.Header     `json:"resp_headers,omitempty"`
	Response    json.RawMessage `json:"response,omitempty"`
	RawResponse string          `json:"raw_response,omitempty"`
}

// Stats reports aggregate capture counts and storage usage.
type Stats struct {
	Captures    int64     `json:"captures"`
	Blobs       int64     `json:"blobs"`
	RawBytes    int64     `json:"raw_bytes"`
	StoredBytes int64     `json:"stored_bytes"`
	DBBytes     int64     `json:"db_bytes"`
	OldestAt    time.Time `json:"oldest_at,omitzero"`
	NewestAt    time.Time `json:"newest_at,omitzero"`
	Dropped     int64     `json:"dropped"`
}

type rawCaptureRow struct {
	summary          Summary
	reqHeaders       []byte
	reqHeadersCodec  int
	reqEnvelopeHash  [32]byte
	respHeaders      []byte
	respHeadersCodec int
	respBody         []byte
	respCodec        int
}

const summaryColumns = `
	id, ts, request_id, key_id, key_name, route, format, model, upstream, account, sticky_key,
	stream, status, outcome, error_code, ttft_ms, duration_ms,
	in_tok, cache_read_tok, cache_write_tok, out_tok, reasoning_tok, cost_micros,
	req_raw_bytes, resp_content_type, resp_raw_bytes, resp_truncated
`

const fullCaptureColumns = `
	id, ts, request_id, key_id, key_name, route, format, model, upstream, account, sticky_key,
	stream, status, outcome, error_code, ttft_ms, duration_ms,
	in_tok, cache_read_tok, cache_write_tok, out_tok, reasoning_tok, cost_micros,
	req_headers, req_headers_codec, req_envelope_hash, req_raw_bytes,
	resp_headers, resp_headers_codec, resp_content_type, resp_body, resp_codec, resp_raw_bytes, resp_truncated
`

func buildWhereClause(f Filter, extraCond string, extraArg any) (string, []any) {
	var conds []string
	var args []any
	add := func(cond string, arg any) {
		conds = append(conds, cond)
		args = append(args, arg)
	}
	if f.Key != "" {
		add("key_name = ?", f.Key)
	}
	if f.Model != "" {
		add("model = ?", f.Model)
	}
	if f.Upstream != "" {
		add("upstream = ?", f.Upstream)
	}
	if f.Account != "" {
		add("account = ?", f.Account)
	}
	if f.Route != "" {
		add("route = ?", f.Route)
	}
	if f.Format != "" {
		add("format = ?", f.Format)
	}
	if f.Outcome != "" {
		add("outcome = ?", f.Outcome)
	}
	if f.StickyKey != "" {
		add("sticky_key = ?", f.StickyKey)
	}
	if f.RequestID != "" {
		add("request_id = ?", f.RequestID)
	}
	if f.Status > 0 {
		add("status = ?", f.Status)
	}
	if !f.Since.IsZero() {
		add("ts >= ?", f.Since.UnixMilli())
	}
	if !f.Until.IsZero() {
		add("ts <= ?", f.Until.UnixMilli())
	}
	if f.BeforeID > 0 {
		add("id < ?", f.BeforeID)
	}
	if f.AfterID > 0 {
		add("id > ?", f.AfterID)
	}
	if extraCond != "" {
		add(extraCond, extraArg)
	}
	if len(conds) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

// List returns capture summaries matching f ordered newest-first (by id DESC).
func (s *Store) List(ctx context.Context, f Filter) ([]Summary, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = defaultListLimit
	}
	where, args := buildWhereClause(f, "", nil)
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx,
		"SELECT "+summaryColumns+" FROM captures"+where+" ORDER BY id DESC LIMIT ?",
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("list captures: %w", err)
	}
	defer rows.Close()

	out := []Summary{}
	for rows.Next() {
		sum, err := scanSummary(rows)
		if err != nil {
			return nil, fmt.Errorf("scan capture summary: %w", err)
		}
		out = append(out, sum)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate captures: %w", err)
	}
	return out, nil
}

// Get returns a single fully hydrated capture by its numeric ID, or ErrNotFound.
func (s *Store) Get(ctx context.Context, id int64, includeRaw bool) (Record, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Record{}, fmt.Errorf("begin get tx: %w", err)
	}
	defer tx.Rollback()

	row := tx.QueryRowContext(ctx, "SELECT "+fullCaptureColumns+" FROM captures WHERE id = ?", id)
	rawRow, err := scanRawCaptureRow(row)
	if err != nil {
		if err == sql.ErrNoRows {
			return Record{}, ErrNotFound
		}
		return Record{}, fmt.Errorf("get capture %d: %w", id, err)
	}

	rawBlobs, err := fetchBlobsForCaptures(ctx, tx, []int64{rawRow.summary.ID})
	if err != nil {
		return Record{}, err
	}
	// Close read snapshot before decompressing/rehydrating.
	_ = tx.Rollback()

	blobs, err := decompressBlobMap(rawBlobs)
	if err != nil {
		return Record{}, err
	}
	return hydrateRecord(rawRow, blobs, includeRaw)
}

// GetByRequestID returns all captured attempts sharing reqID ordered oldest-first
// (by id ASC). Returns an empty slice when no attempts match.
func (s *Store) GetByRequestID(ctx context.Context, reqID string, includeRaw bool) ([]Record, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin get-by-request tx: %w", err)
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx,
		"SELECT "+fullCaptureColumns+" FROM captures WHERE request_id = ? ORDER BY id ASC",
		reqID,
	)
	if err != nil {
		return nil, fmt.Errorf("get captures by request_id: %w", err)
	}
	var rawRows []rawCaptureRow
	var ids []int64
	for rows.Next() {
		r, err := scanRawCaptureRow(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan capture: %w", err)
		}
		rawRows = append(rawRows, r)
		ids = append(ids, r.summary.ID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("iterate captures by request_id: %w", err)
	}
	rows.Close()

	if len(rawRows) == 0 {
		return []Record{}, nil
	}
	rawBlobs, err := fetchBlobsForCaptures(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	_ = tx.Rollback()

	blobs, err := decompressBlobMap(rawBlobs)
	if err != nil {
		return nil, err
	}
	out := make([]Record, 0, len(rawRows))
	for _, rr := range rawRows {
		rec, err := hydrateRecord(rr, blobs, includeRaw)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, nil
}

// Export streams hydrated captures matching f in ascending ID order using
// keyset pagination across short read-only transactions so long exports never
// block WAL checkpoints.
func (s *Store) Export(ctx context.Context, f Filter, includeRaw bool, emit func(Record) error) error {
	lastID := f.AfterID
	// Clear AfterID on the copied filter because we pass keyset cursor explicitly.
	baseFilter := f
	baseFilter.AfterID = 0
	emitted := 0

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		batchLimit := exportBatchSize
		if f.Limit > 0 {
			rem := f.Limit - emitted
			if rem <= 0 {
				return nil
			}
			if rem < batchLimit {
				batchLimit = rem
			}
		}

		rawRows, rawBlobs, more, err := s.readExportBatch(ctx, baseFilter, lastID, batchLimit, exportMaxBatchBytes)
		if err != nil {
			return err
		}
		if len(rawRows) == 0 {
			return nil
		}

		// Hydrate and emit outside any SQLite transaction.
		blobs, err := decompressBlobMap(rawBlobs)
		if err != nil {
			return err
		}
		for _, rr := range rawRows {
			if err := ctx.Err(); err != nil {
				return err
			}
			rec, err := hydrateRecord(rr, blobs, includeRaw)
			if err != nil {
				return err
			}
			if err := emit(rec); err != nil {
				return err
			}
			lastID = rr.summary.ID
			emitted++
			if f.Limit > 0 && emitted >= f.Limit {
				return nil
			}
		}
		if !more {
			return nil
		}
	}
}

func (s *Store) readExportBatch(ctx context.Context, f Filter, afterID int64, limit int, maxBatchBytes int64) ([]rawCaptureRow, []compressedBlob, bool, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, false, fmt.Errorf("begin export batch tx: %w", err)
	}
	defer tx.Rollback()

	extraCond := ""
	var extraArg any
	if afterID > 0 {
		extraCond = "id > ?"
		extraArg = afterID
	}
	where, args := buildWhereClause(f, extraCond, extraArg)
	args = append(args, limit)

	// Step 1: scan lightweight sizes first so a batch of huge attachment rows
	// never loads gigabytes into memory at once (minimum 1 row per batch).
	metaRows, err := tx.QueryContext(ctx,
		"SELECT id, req_raw_bytes, resp_raw_bytes FROM captures"+where+" ORDER BY id ASC LIMIT ?",
		args...,
	)
	if err != nil {
		return nil, nil, false, fmt.Errorf("query export batch meta: %w", err)
	}
	var ids []int64
	var batchBytes int64
	scanned := 0
	hitByteCap := false
	for metaRows.Next() {
		var id, reqBytes, respBytes int64
		if err := metaRows.Scan(&id, &reqBytes, &respBytes); err != nil {
			metaRows.Close()
			return nil, nil, false, fmt.Errorf("scan export meta: %w", err)
		}
		scanned++
		rowBytes := reqBytes + respBytes
		if len(ids) > 0 && maxBatchBytes > 0 && batchBytes+rowBytes > maxBatchBytes {
			hitByteCap = true
			break
		}
		ids = append(ids, id)
		batchBytes += rowBytes
	}
	if err := metaRows.Err(); err != nil {
		metaRows.Close()
		return nil, nil, false, fmt.Errorf("iterate export meta: %w", err)
	}
	metaRows.Close()

	if len(ids) == 0 {
		return nil, nil, false, nil
	}

	// Step 2: load full rows and distinct blobs for only the byte-budgeted IDs
	// inside the same consistent read-only snapshot.
	placeholders := strings.Repeat("?,", len(ids))
	placeholders = placeholders[:len(placeholders)-1]
	idArgs := make([]any, len(ids))
	for i, id := range ids {
		idArgs[i] = id
	}

	rows, err := tx.QueryContext(ctx,
		"SELECT "+fullCaptureColumns+" FROM captures WHERE id IN ("+placeholders+") ORDER BY id ASC",
		idArgs...,
	)
	if err != nil {
		return nil, nil, false, fmt.Errorf("query export batch rows: %w", err)
	}
	rawRows := make([]rawCaptureRow, 0, len(ids))
	for rows.Next() {
		r, err := scanRawCaptureRow(rows)
		if err != nil {
			rows.Close()
			return nil, nil, false, fmt.Errorf("scan export row: %w", err)
		}
		rawRows = append(rawRows, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, false, fmt.Errorf("iterate export batch: %w", err)
	}
	rows.Close()

	rawBlobs, err := fetchBlobsForCaptures(ctx, tx, ids)
	if err != nil {
		return nil, nil, false, err
	}
	more := hitByteCap || scanned == limit
	return rawRows, rawBlobs, more, nil
}

// Stats returns aggregate capture counts, raw/stored byte totals, live SQLite
// page bytes, oldest/newest timestamps, and dropped count. Results are cached
// for 30s (updated live on capture inserts and invalidated on Prune) so
// periodic dashboard polling does not repeatedly full-scan blob leaf pages.
func (s *Store) Stats(ctx context.Context) (Stats, error) {
	if err := ctx.Err(); err != nil {
		return Stats{}, err
	}

	now := s.now()
	s.statsMu.Lock()
	if s.statsValid && now.Sub(s.statsAt) < statsCacheTTL {
		out := s.statsCached
		s.statsMu.Unlock()
		dbBytes, err := liveDBBytes(ctx, s.db)
		if err != nil {
			return Stats{}, fmt.Errorf("query db bytes: %w", err)
		}
		out.DBBytes = dbBytes
		out.Dropped = s.Dropped()
		return out, nil
	}
	gen := s.statsGen
	s.statsMu.Unlock()

	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Stats{}, fmt.Errorf("begin stats tx: %w", err)
	}
	defer tx.Rollback()

	var st Stats
	var oldestMS, newestMS sql.NullInt64
	var capStoredBytes int64
	if err := tx.QueryRowContext(ctx, `
		SELECT
			COUNT(*),
			COALESCE(SUM(req_raw_bytes + resp_raw_bytes), 0),
			COALESCE(SUM(LENGTH(resp_body) + LENGTH(req_headers) + LENGTH(resp_headers)), 0),
			MIN(ts),
			MAX(ts)
		FROM captures
	`).Scan(&st.Captures, &st.RawBytes, &capStoredBytes, &oldestMS, &newestMS); err != nil {
		return Stats{}, fmt.Errorf("query capture stats: %w", err)
	}

	var blobStoredBytes int64
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(SUM(stored_bytes), 0) FROM blobs
	`).Scan(&st.Blobs, &blobStoredBytes); err != nil {
		return Stats{}, fmt.Errorf("query blob stats: %w", err)
	}
	st.StoredBytes = capStoredBytes + blobStoredBytes

	dbBytes, err := liveDBBytes(ctx, tx)
	if err != nil {
		return Stats{}, fmt.Errorf("query db bytes: %w", err)
	}
	st.DBBytes = dbBytes

	if oldestMS.Valid {
		st.OldestAt = time.UnixMilli(oldestMS.Int64).UTC()
	}
	if newestMS.Valid {
		st.NewestAt = time.UnixMilli(newestMS.Int64).UTC()
	}
	_ = tx.Rollback()

	s.statsMu.Lock()
	if s.statsGen == gen {
		s.statsCached = st
		s.statsAt = s.now()
		s.statsValid = true
	}
	s.statsMu.Unlock()

	st.Dropped = s.Dropped()
	return st, nil
}

type compressedBlob struct {
	hash  [32]byte
	codec int
	kind  string
	data  []byte
}

func fetchBlobsForCaptures(ctx context.Context, tx *sql.Tx, ids []int64) ([]compressedBlob, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	placeholders := strings.Repeat("?,", len(ids))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT b.hash, b.codec, b.kind, b.data
		FROM capture_blobs cb
		JOIN blobs b ON b.hash = cb.hash
		WHERE cb.capture_id IN (`+placeholders+`)
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("fetch blobs: %w", err)
	}
	defer rows.Close()

	var out []compressedBlob
	for rows.Next() {
		var hBytes []byte
		var b compressedBlob
		if err := rows.Scan(&hBytes, &b.codec, &b.kind, &b.data); err != nil {
			return nil, fmt.Errorf("scan blob: %w", err)
		}
		if len(hBytes) != 32 {
			return nil, fmt.Errorf("invalid blob hash length %d", len(hBytes))
		}
		copy(b.hash[:], hBytes)
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate blobs: %w", err)
	}
	return out, nil
}

func decompressBlobMap(rawBlobs []compressedBlob) (map[[32]byte]BlobData, error) {
	m := make(map[[32]byte]BlobData, len(rawBlobs))
	for _, b := range rawBlobs {
		data, err := decompressBytes(b.data, b.codec)
		if err != nil {
			return nil, fmt.Errorf("decompress blob: %w", err)
		}
		m[b.hash] = BlobData{Kind: b.kind, Data: data}
	}
	return m, nil
}

func hydrateRecord(rr rawCaptureRow, blobs map[[32]byte]BlobData, includeRaw bool) (Record, error) {
	reqHdr, err := decodeHeaders(rr.reqHeaders, rr.reqHeadersCodec)
	if err != nil {
		return Record{}, fmt.Errorf("decode req_headers for capture %d: %w", rr.summary.ID, err)
	}
	respHdr, err := decodeHeaders(rr.respHeaders, rr.respHeadersCodec)
	if err != nil {
		return Record{}, fmt.Errorf("decode resp_headers for capture %d: %w", rr.summary.ID, err)
	}

	env, ok := blobs[rr.reqEnvelopeHash]
	if !ok {
		return Record{}, fmt.Errorf("missing envelope blob for capture %d", rr.summary.ID)
	}
	reqJSON, err := RehydrateRequest(env.Kind, env.Data, blobs)
	if err != nil {
		return Record{}, fmt.Errorf("rehydrate request for capture %d: %w", rr.summary.ID, err)
	}

	rawResp, err := decompressBytes(rr.respBody, rr.respCodec)
	if err != nil {
		return Record{}, fmt.Errorf("decompress resp_body for capture %d: %w", rr.summary.ID, err)
	}

	var respJSON json.RawMessage
	if len(rawResp) > 0 || rr.summary.RespTruncated || rr.summary.Status > 0 {
		respJSON = AssembleResponse(
			rr.summary.Format,
			rr.summary.Stream,
			rr.summary.RespContentType,
			rr.summary.Status,
			rawResp,
			rr.summary.RespTruncated,
		)
	}

	rec := Record{
		Summary:     rr.summary,
		ReqHeaders:  reqHdr,
		Request:     reqJSON,
		RespHeaders: respHdr,
		Response:    respJSON,
	}
	if includeRaw {
		rec.RawResponse = string(rawResp)
	}
	return rec, nil
}

type scanner interface {
	Scan(dest ...any) error
}

func scanSummary(sc scanner) (Summary, error) {
	var sum Summary
	var tsMS int64
	var streamInt, truncInt int
	if err := sc.Scan(
		&sum.ID, &tsMS, &sum.RequestID, &sum.KeyID, &sum.KeyName,
		&sum.Route, &sum.Format, &sum.Model, &sum.Upstream, &sum.Account, &sum.StickyKey,
		&streamInt, &sum.Status, &sum.Outcome, &sum.ErrorCode, &sum.TTFTMS, &sum.DurationMS,
		&sum.InTok, &sum.CacheReadTok, &sum.CacheWriteTok, &sum.OutTok, &sum.ReasoningTok, &sum.CostMicros,
		&sum.ReqRawBytes, &sum.RespContentType, &sum.RespRawBytes, &truncInt,
	); err != nil {
		return Summary{}, err
	}
	sum.TS = time.UnixMilli(tsMS).UTC()
	sum.Stream = streamInt != 0
	sum.RespTruncated = truncInt != 0
	return sum, nil
}

func scanRawCaptureRow(sc scanner) (rawCaptureRow, error) {
	var rr rawCaptureRow
	var tsMS int64
	var streamInt, truncInt int
	var envHashBytes []byte
	if err := sc.Scan(
		&rr.summary.ID, &tsMS, &rr.summary.RequestID, &rr.summary.KeyID, &rr.summary.KeyName,
		&rr.summary.Route, &rr.summary.Format, &rr.summary.Model, &rr.summary.Upstream, &rr.summary.Account, &rr.summary.StickyKey,
		&streamInt, &rr.summary.Status, &rr.summary.Outcome, &rr.summary.ErrorCode, &rr.summary.TTFTMS, &rr.summary.DurationMS,
		&rr.summary.InTok, &rr.summary.CacheReadTok, &rr.summary.CacheWriteTok, &rr.summary.OutTok, &rr.summary.ReasoningTok, &rr.summary.CostMicros,
		&rr.reqHeaders, &rr.reqHeadersCodec, &envHashBytes, &rr.summary.ReqRawBytes,
		&rr.respHeaders, &rr.respHeadersCodec, &rr.summary.RespContentType, &rr.respBody, &rr.respCodec, &rr.summary.RespRawBytes, &truncInt,
	); err != nil {
		return rawCaptureRow{}, err
	}
	if len(envHashBytes) != 32 {
		return rawCaptureRow{}, fmt.Errorf("invalid req_envelope_hash length %d", len(envHashBytes))
	}
	copy(rr.reqEnvelopeHash[:], envHashBytes)
	rr.summary.TS = time.UnixMilli(tsMS).UTC()
	rr.summary.Stream = streamInt != 0
	rr.summary.RespTruncated = truncInt != 0
	return rr, nil
}
