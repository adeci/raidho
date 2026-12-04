package capture

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"time"

	"github.com/ncruces/go-sqlite3"
)

const (
	minQueuedItemBytes = 1024
	pruneAgeBatchSize  = 500
	pruneBlobBatchSize = 1000
	pruneMaxSizeBatch  = 100
)

// Pending is one attempt passed to Enqueue. Callers must not mutate ReqBody
// or RespBody afterward; headers are sanitized and cloned in Enqueue.
type Pending struct {
	TS              time.Time
	RequestID       string
	KeyID           int64
	KeyName         string
	Route           string
	Format          string
	Model           string
	Upstream        string
	Account         string
	StickyKey       string
	Stream          bool
	Status          int
	Outcome         string
	ErrorCode       string
	TTFTMS          int64
	DurationMS      int64
	InTok           int64
	CacheReadTok    int64
	CacheWriteTok   int64
	OutTok          int64
	ReasoningTok    int64
	CostMicros      int64
	ReqHeaders      http.Header
	ReqBody         []byte
	RespHeaders     http.Header
	RespContentType string
	RespBody        []byte
	RespRawBytes    int64 // wire bytes before truncation; <= 0 uses len(RespBody)
	RespTruncated   bool
	ScrubHits       int
	ScrubRules      map[string]int
}

type PruneResult struct {
	CapturesDeleted int64 `json:"captures_deleted"`
	BlobsDeleted    int64 `json:"blobs_deleted"`
	BytesBefore     int64 `json:"bytes_before"`
	BytesAfter      int64 `json:"bytes_after"`
}

type workKind uint8

const (
	workCapture workKind = iota
	workPrune
	workFlush
)

type pruneReq struct {
	ctx       context.Context
	olderThan time.Time
	maxBytes  int64
	resCh     chan pruneResp
}

type pruneResp struct {
	res PruneResult
	err error
}

type workItem struct {
	kind      workKind
	pending   Pending
	bytes     int64
	prune     *pruneReq
	flushDone chan struct{}
}

func pendingBytes(p Pending) int64 {
	n := int64(cap(p.ReqBody)) + int64(cap(p.RespBody))
	if n < minQueuedItemBytes {
		return minQueuedItemBytes
	}
	return n
}

// Enqueue queues p for async persistence without blocking on disk I/O.
// Returns false (and drops p) if the store is closed or MaxQueueBytes would be exceeded.
func (s *Store) Enqueue(p Pending) bool {
	p.ReqHeaders = SanitizeHeaders(p.ReqHeaders)
	p.RespHeaders = SanitizeHeaders(p.RespHeaders)
	p.ScrubRules = maps.Clone(p.ScrubRules)
	sz := pendingBytes(p)

	s.mu.Lock()
	if s.closed || s.queuedBytes+sz > s.maxQueueBytes {
		s.mu.Unlock()
		s.dropped.Add(1)
		if s.onDrop != nil {
			s.onDrop()
		}
		return false
	}
	s.work = append(s.work, workItem{
		kind:    workCapture,
		pending: p,
		bytes:   sz,
	})
	s.queuedBytes += sz
	s.signalLocked()
	s.mu.Unlock()
	return true
}

// Prune deletes captures older than olderThan (if non-zero), trims oldest rows
// until live DB bytes <= maxBytes (if > 0), and GCs orphaned blobs. Runs on the
// writer goroutine so it cannot race with blob inserts.
func (s *Store) Prune(ctx context.Context, olderThan time.Time, maxBytes int64) (PruneResult, error) {
	if err := ctx.Err(); err != nil {
		return PruneResult{}, err
	}
	req := &pruneReq{
		ctx:       ctx,
		olderThan: olderThan,
		maxBytes:  maxBytes,
		resCh:     make(chan pruneResp, 1),
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return PruneResult{}, ErrClosed
	}
	s.work = append(s.work, workItem{kind: workPrune, prune: req})
	s.signalLocked()
	s.mu.Unlock()

	select {
	case out := <-req.resCh:
		return out.res, out.err
	case <-ctx.Done():
		return PruneResult{}, ctx.Err()
	}
}

func (s *Store) popWork() (item workItem, ok bool, exit bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.workHead >= len(s.work) {
		if s.closed {
			return workItem{}, false, true
		}
		return workItem{}, false, false
	}
	item = s.work[s.workHead]
	// Clear reference so GC can reclaim large slices promptly.
	s.work[s.workHead] = workItem{}
	s.workHead++
	if s.workHead >= len(s.work) {
		s.work = s.work[:0]
		s.workHead = 0
	} else if s.workHead >= 64 && s.workHead*2 >= cap(s.work) {
		n := copy(s.work, s.work[s.workHead:])
		clear(s.work[n:])
		s.work = s.work[:n]
		s.workHead = 0
	}
	return item, true, false
}

func (s *Store) releaseQueuedBytes(n int64) {
	s.mu.Lock()
	s.queuedBytes -= n
	if s.queuedBytes < 0 {
		s.queuedBytes = 0
	}
	s.mu.Unlock()
}

func (s *Store) writerLoop() {
	defer close(s.done)
	for {
		item, ok, exit := s.popWork()
		if exit {
			return
		}
		if !ok {
			<-s.wake
			continue
		}
		switch item.kind {
		case workCapture:
			if err := s.writeCapture(item.pending); err != nil {
				s.log.Error("write capture", "request_id", item.pending.RequestID, "err", err)
			}
			s.releaseQueuedBytes(item.bytes)
		case workPrune:
			var resp pruneResp
			if err := item.prune.ctx.Err(); err != nil {
				resp.err = err
			} else {
				resp.res, resp.err = s.execPrune(item.prune.ctx, item.prune.olderThan, item.prune.maxBytes)
			}
			item.prune.resCh <- resp
		case workFlush:
			close(item.flushDone)
		}
	}
}

func (s *Store) writeCapture(p Pending) error {
	ctx := context.Background()
	nowMS := s.now().UnixMilli()
	tsMS := nowMS
	if !p.TS.IsZero() {
		tsMS = p.TS.UnixMilli()
	}

	reqHdrBytes, reqHdrCodec, err := encodeHeaders(p.ReqHeaders)
	if err != nil {
		return err
	}
	respHdrBytes, respHdrCodec, err := encodeHeaders(p.RespHeaders)
	if err != nil {
		return err
	}
	respData, respCodec := compressBytes(p.RespBody)
	respData = nonNilBytes(respData)
	respRawBytes := p.RespRawBytes
	if respRawBytes <= 0 {
		respRawBytes = int64(len(p.RespBody))
	}
	reqRawBytes := int64(len(p.ReqBody))

	bodyHash := sha256.Sum256(p.ReqBody)
	if envHash, blobHashes, hit := s.bodyCache.get(bodyHash); hit {
		err := s.insertCaptureTx(ctx, tsMS, nowMS, p,
			reqHdrBytes, reqHdrCodec, envHash, reqRawBytes,
			respHdrBytes, respHdrCodec, respData, respCodec, respRawBytes,
			nil, blobHashes)
		if err == nil {
			return nil
		}
		// Defensive fallback if an external process removed blobs from disk.
		if !errors.Is(err, sqlite3.CONSTRAINT_FOREIGNKEY) {
			return err
		}
		s.bodyCache.clear()
		s.knownBlobs.clear()
	}

	dedup, err := dedupRequestWithKnown(p.ReqBody, s.knownBlobs)
	if err != nil {
		return fmt.Errorf("dedup request: %w", err)
	}
	err = s.insertCaptureTx(ctx, tsMS, nowMS, p,
		reqHdrBytes, reqHdrCodec, dedup.envelopeHash, reqRawBytes,
		respHdrBytes, respHdrCodec, respData, respCodec, respRawBytes,
		dedup.blobs, dedup.blobHashes)
	if err != nil {
		// Self-heal if an external deletion invalidated a cached blob hash.
		if !errors.Is(err, sqlite3.CONSTRAINT_FOREIGNKEY) || len(dedup.blobs) >= len(dedup.blobHashes) {
			return err
		}
		s.knownBlobs.clear()
		s.bodyCache.clear()
		dedup, err = dedupRequestWithKnown(p.ReqBody, nil)
		if err != nil {
			return fmt.Errorf("dedup request: %w", err)
		}
		if err := s.insertCaptureTx(ctx, tsMS, nowMS, p,
			reqHdrBytes, reqHdrCodec, dedup.envelopeHash, reqRawBytes,
			respHdrBytes, respHdrCodec, respData, respCodec, respRawBytes,
			dedup.blobs, dedup.blobHashes); err != nil {
			return err
		}
	}
	for _, b := range dedup.blobs {
		s.knownBlobs.add(b.hash)
	}
	s.bodyCache.put(bodyHash, dedup.envelopeHash, dedup.blobHashes)
	return nil
}

func (s *Store) insertCaptureTx(
	ctx context.Context,
	tsMS, nowMS int64,
	p Pending,
	reqHdr []byte, reqHdrCodec int,
	envHash [32]byte, reqRawBytes int64,
	respHdr []byte, respHdrCodec int,
	respData []byte, respCodec int, respRawBytes int64,
	blobs []blobRecord,
	blobHashes [][32]byte,
) error {
	// Default BeginTx uses _txlock=immediate.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin capture tx: %w", err)
	}
	defer tx.Rollback()

	var newBlobs, newBlobStored int64
	if len(blobs) > 0 {
		stmtBlob, err := tx.PrepareContext(ctx, `
			INSERT OR IGNORE INTO blobs (hash, codec, kind, media_type, raw_bytes, stored_bytes, data, first_seen_ms)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return fmt.Errorf("prepare blob insert: %w", err)
		}
		for _, b := range blobs {
			bRes, err := stmtBlob.ExecContext(ctx,
				b.hash[:], b.codec, b.kind, b.mediaType, b.rawBytes, b.storedBytes, nonNilBytes(b.data), nowMS,
			)
			if err != nil {
				stmtBlob.Close()
				return fmt.Errorf("insert blob: %w", err)
			}
			if n, _ := bRes.RowsAffected(); n > 0 {
				newBlobs += n
				newBlobStored += b.storedBytes
			}
		}
		if err := stmtBlob.Close(); err != nil {
			return fmt.Errorf("close blob stmt: %w", err)
		}
	}

	scrubRulesJSON := ""
	if p.ScrubHits > 0 && len(p.ScrubRules) > 0 {
		b, err := json.Marshal(p.ScrubRules)
		if err != nil {
			return fmt.Errorf("marshal scrub_rules: %w", err)
		}
		scrubRulesJSON = string(b)
	}

	res, err := tx.ExecContext(ctx, `
		INSERT INTO captures (
			ts, request_id, key_id, key_name, route, format, model, upstream, account, sticky_key,
			stream, status, outcome, error_code, ttft_ms, duration_ms,
			in_tok, cache_read_tok, cache_write_tok, out_tok, reasoning_tok, cost_micros,
			req_headers, req_headers_codec, req_envelope_hash, req_raw_bytes,
			resp_headers, resp_headers_codec, resp_content_type, resp_body, resp_codec, resp_raw_bytes, resp_truncated,
			scrub_hits, scrub_rules
		) VALUES (
			?, ?, ?, ?, ?, ?, ?, ?, ?, ?,
			?, ?, ?, ?, ?, ?,
			?, ?, ?, ?, ?, ?,
			?, ?, ?, ?,
			?, ?, ?, ?, ?, ?, ?,
			?, ?
		)`,
		tsMS, p.RequestID, p.KeyID, p.KeyName, p.Route, p.Format, p.Model, p.Upstream, p.Account, p.StickyKey,
		boolInt(p.Stream), p.Status, p.Outcome, p.ErrorCode, p.TTFTMS, p.DurationMS,
		p.InTok, p.CacheReadTok, p.CacheWriteTok, p.OutTok, p.ReasoningTok, p.CostMicros,
		nonNilBytes(reqHdr), reqHdrCodec, envHash[:], reqRawBytes,
		nonNilBytes(respHdr), respHdrCodec, p.RespContentType, nonNilBytes(respData), respCodec, respRawBytes, boolInt(p.RespTruncated),
		p.ScrubHits, scrubRulesJSON,
	)
	if err != nil {
		return fmt.Errorf("insert capture: %w", err)
	}
	captureID, err := res.LastInsertId()
	if err != nil {
		return fmt.Errorf("capture last insert id: %w", err)
	}

	if len(blobHashes) > 0 {
		stmtRef, err := tx.PrepareContext(ctx, `
			INSERT OR IGNORE INTO capture_blobs (capture_id, hash) VALUES (?, ?)`)
		if err != nil {
			return fmt.Errorf("prepare capture_blobs insert: %w", err)
		}
		for _, h := range blobHashes {
			if _, err := stmtRef.ExecContext(ctx, captureID, h[:]); err != nil {
				stmtRef.Close()
				return fmt.Errorf("insert capture_blob: %w", err)
			}
		}
		if err := stmtRef.Close(); err != nil {
			return fmt.Errorf("close capture_blobs stmt: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit capture tx: %w", err)
	}
	if !s.walChmodDone {
		chmodSidecars0600(s.path)
		s.walChmodDone = true
	}
	capStoredDelta := int64(len(respData) + len(reqHdr) + len(respHdr))
	s.recordStatsInsert(tsMS, reqRawBytes+respRawBytes, capStoredDelta, newBlobs, newBlobStored)
	return nil
}

func (s *Store) recordStatsInsert(tsMS, rawDelta, capStoredDelta, newBlobs, newBlobStored int64) {
	s.statsMu.Lock()
	defer s.statsMu.Unlock()
	s.statsGen++
	if !s.statsValid {
		return
	}
	s.statsCached.Captures++
	s.statsCached.Blobs += newBlobs
	s.statsCached.RawBytes += rawDelta
	s.statsCached.StoredBytes += capStoredDelta + newBlobStored
	ts := time.UnixMilli(tsMS).UTC()
	if s.statsCached.OldestAt.IsZero() || ts.Before(s.statsCached.OldestAt) {
		s.statsCached.OldestAt = ts
	}
	if s.statsCached.NewestAt.IsZero() || ts.After(s.statsCached.NewestAt) {
		s.statsCached.NewestAt = ts
	}
}

func (s *Store) invalidateStats() {
	s.statsMu.Lock()
	s.statsGen++
	s.statsValid = false
	s.statsMu.Unlock()
}

func (s *Store) execPrune(ctx context.Context, olderThan time.Time, maxBytes int64) (PruneResult, error) {
	start := time.Now()
	var out PruneResult
	before, err := liveDBBytes(ctx, s.db)
	if err != nil {
		return out, fmt.Errorf("measure db bytes before prune: %w", err)
	}
	out.BytesBefore = before

	if !olderThan.IsZero() {
		cutoff := olderThan.UnixMilli()
		for {
			if err := ctx.Err(); err != nil {
				out.BytesAfter, _ = liveDBBytes(ctx, s.db)
				return out, err
			}
			n, err := s.deleteExpiredBatch(ctx, cutoff, pruneAgeBatchSize)
			if err != nil {
				out.BytesAfter, _ = liveDBBytes(ctx, s.db)
				return out, err
			}
			if n > 0 {
				s.bodyCache.clear()
				s.knownBlobs.clear()
				s.invalidateStats()
				out.CapturesDeleted += n
			}
			if n < pruneAgeBatchSize {
				break
			}
		}
	}

	// GC orphaned blobs before checking maxBytes so freed pages are counted.
	gcN, err := s.gcOrphanBlobs(ctx)
	if err != nil {
		out.BytesAfter, _ = liveDBBytes(ctx, s.db)
		return out, err
	}
	if gcN > 0 {
		s.bodyCache.clear()
		s.knownBlobs.clear()
		s.invalidateStats()
		out.BlobsDeleted += gcN
	}

	if maxBytes > 0 {
		for {
			if err := ctx.Err(); err != nil {
				out.BytesAfter, _ = liveDBBytes(ctx, s.db)
				return out, err
			}
			cur, err := liveDBBytes(ctx, s.db)
			if err != nil {
				return out, fmt.Errorf("measure db bytes during prune: %w", err)
			}
			if cur <= maxBytes {
				break
			}
			var remaining int64
			if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM captures`).Scan(&remaining); err != nil {
				return out, fmt.Errorf("count captures: %w", err)
			}
			if remaining == 0 {
				break
			}
			batch := max(int64(1), min(int64(pruneMaxSizeBatch), remaining/4))
			n, err := s.deleteOldestBatch(ctx, batch)
			if err != nil {
				out.BytesAfter, _ = liveDBBytes(ctx, s.db)
				return out, err
			}
			if n == 0 {
				break
			}
			s.bodyCache.clear()
			s.knownBlobs.clear()
			s.invalidateStats()
			out.CapturesDeleted += n

			bn, err := s.gcOrphanBlobs(ctx)
			if err != nil {
				out.BytesAfter, _ = liveDBBytes(ctx, s.db)
				return out, err
			}
			if bn > 0 {
				s.knownBlobs.clear()
			}
			out.BlobsDeleted += bn
		}
	}

	if out.CapturesDeleted > 0 || out.BlobsDeleted > 0 {
		s.invalidateStats()
		_, _ = s.db.ExecContext(ctx, "PRAGMA incremental_vacuum")
		_, _ = s.db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	}
	_, _ = s.db.ExecContext(ctx, "PRAGMA optimize")

	after, err := liveDBBytes(ctx, s.db)
	if err != nil {
		return out, fmt.Errorf("measure db bytes after prune: %w", err)
	}
	out.BytesAfter = after
	if out.CapturesDeleted > 0 || out.BlobsDeleted > 0 {
		s.log.Info("pruned captures",
			"captures_deleted", out.CapturesDeleted,
			"blobs_deleted", out.BlobsDeleted,
			"bytes_before", out.BytesBefore,
			"bytes_after", out.BytesAfter,
			"duration_ms", time.Since(start).Milliseconds(),
		)
	}
	return out, nil
}

func (s *Store) deleteExpiredBatch(ctx context.Context, cutoffMS int64, limit int) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin expired prune tx: %w", err)
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx, `
		DELETE FROM captures WHERE id IN (
			SELECT id FROM captures WHERE ts < ? ORDER BY ts ASC, id ASC LIMIT ?
		)`, cutoffMS, limit)
	if err != nil {
		return 0, fmt.Errorf("delete expired captures: %w", err)
	}
	n, _ := res.RowsAffected()
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit expired prune tx: %w", err)
	}
	return n, nil
}

func (s *Store) deleteOldestBatch(ctx context.Context, limit int64) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin oldest prune tx: %w", err)
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx, `
		DELETE FROM captures WHERE id IN (
			SELECT id FROM captures ORDER BY ts ASC, id ASC LIMIT ?
		)`, limit)
	if err != nil {
		return 0, fmt.Errorf("delete oldest captures: %w", err)
	}
	n, _ := res.RowsAffected()
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit oldest prune tx: %w", err)
	}
	return n, nil
}

func (s *Store) gcOrphanBlobs(ctx context.Context) (int64, error) {
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return total, fmt.Errorf("begin orphan gc tx: %w", err)
		}
		res, err := tx.ExecContext(ctx, `
			DELETE FROM blobs WHERE hash IN (
				SELECT b.hash FROM blobs b
				WHERE NOT EXISTS (SELECT 1 FROM capture_blobs cb WHERE cb.hash = b.hash)
				LIMIT ?
			)`, pruneBlobBatchSize)
		if err != nil {
			tx.Rollback()
			return total, fmt.Errorf("delete orphan blobs: %w", err)
		}
		n, _ := res.RowsAffected()
		if err := tx.Commit(); err != nil {
			return total, fmt.Errorf("commit orphan gc tx: %w", err)
		}
		total += n
		if n < pruneBlobBatchSize {
			break
		}
	}
	return total, nil
}

type queryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func liveDBBytes(ctx context.Context, q queryRower) (int64, error) {
	var pageCount, freelistCount, pageSize int64
	if err := q.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pageCount); err != nil {
		return 0, err
	}
	if err := q.QueryRowContext(ctx, "PRAGMA freelist_count").Scan(&freelistCount); err != nil {
		return 0, err
	}
	if err := q.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize); err != nil {
		return 0, err
	}
	used := pageCount - freelistCount
	if used < 0 {
		used = 0
	}
	return used * pageSize, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
