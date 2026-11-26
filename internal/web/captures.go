package web

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/adeci/raidho/internal/capture"
)

type CapturesResponse struct {
	Captures   []capture.Summary `json:"captures"`
	NextBefore int64             `json:"next_before"`
}

type CaptureResponse struct {
	Capture capture.Record `json:"capture"`
}

type RequestCapturesResponse struct {
	RequestID string           `json:"request_id"`
	Captures  []capture.Record `json:"captures"`
}

type PruneCapturesRequest struct {
	OlderThanDays *int     `json:"older_than_days,omitempty"`
	MaxGB         *float64 `json:"max_gb,omitempty"`
}

func (s *Server) listCaptures(w http.ResponseWriter, r *http.Request) {
	if s.Capture == nil {
		writeError(w, http.StatusServiceUnavailable, "capture store unavailable")
		return
	}
	f, err := s.captureFilter(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	q := r.URL.Query()
	limit := 50
	if v := q.Get("limit"); v != "" {
		if limit, err = strconv.Atoi(v); err != nil || limit < 1 || limit > 1000 {
			writeError(w, http.StatusBadRequest, "limit: want 1 to 1000")
			return
		}
	}
	if v := q.Get("before"); v != "" {
		before, err := strconv.ParseInt(v, 10, 64)
		if err != nil || before < 1 {
			writeError(w, http.StatusBadRequest, "before: want a positive capture id")
			return
		}
		f.BeforeID = before
	}
	f.Limit = limit + 1
	list, err := s.Capture.List(r.Context(), f)
	if err != nil {
		s.writeFailure(w, r, err)
		return
	}
	var nextBefore int64
	if len(list) > limit {
		list = list[:limit]
		nextBefore = list[len(list)-1].ID
	}
	writeJSON(w, http.StatusOK, CapturesResponse{
		Captures:   list,
		NextBefore: nextBefore,
	})
}

func (s *Server) captureStats(w http.ResponseWriter, r *http.Request) {
	if s.Capture == nil {
		writeError(w, http.StatusServiceUnavailable, "capture store unavailable")
		return
	}
	st, err := s.Capture.Stats(r.Context())
	if err != nil {
		s.writeFailure(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) getCapture(w http.ResponseWriter, r *http.Request) {
	if s.Capture == nil {
		writeError(w, http.StatusServiceUnavailable, "capture store unavailable")
		return
	}
	includeRaw, err := parseBoolQuery(r.URL.Query().Get("raw"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "raw: "+err.Error())
		return
	}
	id := r.PathValue("id")
	if numID, err := strconv.ParseInt(id, 10, 64); err == nil && numID > 0 && !strings.HasPrefix(id, "+") {
		rec, err := s.Capture.Get(r.Context(), numID, includeRaw)
		if err != nil {
			s.writeFailure(w, r, err)
			return
		}
		writeJSONNoEscape(w, http.StatusOK, CaptureResponse{Capture: rec})
		return
	}
	recs, err := s.Capture.GetByRequestID(r.Context(), id, includeRaw)
	if err != nil {
		s.writeFailure(w, r, err)
		return
	}
	if len(recs) == 0 {
		writeError(w, http.StatusNotFound, capture.ErrNotFound.Error())
		return
	}
	writeJSONNoEscape(w, http.StatusOK, RequestCapturesResponse{RequestID: id, Captures: recs})
}

func (s *Server) exportCaptures(w http.ResponseWriter, r *http.Request) {
	if s.Capture == nil {
		writeError(w, http.StatusServiceUnavailable, "capture store unavailable")
		return
	}
	f, err := s.captureFilter(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	q := r.URL.Query()
	if v := q.Get("limit"); v != "" {
		limit, err := strconv.Atoi(v)
		if err != nil || limit < 0 {
			writeError(w, http.StatusBadRequest, "limit: want a non-negative integer")
			return
		}
		f.Limit = limit
	}
	if v := q.Get("before"); v != "" {
		before, err := strconv.ParseInt(v, 10, 64)
		if err != nil || before < 1 {
			writeError(w, http.StatusBadRequest, "before: want a positive capture id")
			return
		}
		f.BeforeID = before
	}
	if v := q.Get("after"); v != "" {
		after, err := strconv.ParseInt(v, 10, 64)
		if err != nil || after < 0 {
			writeError(w, http.StatusBadRequest, "after: want a non-negative capture id")
			return
		}
		f.AfterID = after
	}
	includeRaw, err := parseBoolQuery(q.Get("raw"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "raw: "+err.Error())
		return
	}

	h := w.Header()
	h.Set("Content-Type", "application/x-ndjson")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)

	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	rc := http.NewResponseController(w)
	emitted := 0
	var writeErr error
	err = s.Capture.Export(r.Context(), f, includeRaw, func(rec capture.Record) error {
		if err := enc.Encode(rec); err != nil {
			writeErr = err
			return err
		}
		emitted++
		if emitted%16 == 0 {
			if ferr := rc.Flush(); ferr != nil && !errors.Is(ferr, http.ErrNotSupported) {
				writeErr = ferr
				return ferr
			}
		}
		return nil
	})
	if err != nil {
		if r.Context().Err() == nil {
			s.Log.Error("export captures failed", "err", err)
			if writeErr == nil {
				// Emit a terminal NDJSON error line so streaming clients detect
				// mid-stream failures instead of silently accepting partial output.
				_ = enc.Encode(map[string]string{"error": "export failed"})
				_ = rc.Flush()
			}
		}
		return
	}
	_ = rc.Flush()
}

func (s *Server) pruneCaptures(w http.ResponseWriter, r *http.Request) {
	if s.Capture == nil {
		writeError(w, http.StatusServiceUnavailable, "capture store unavailable")
		return
	}
	var req PruneCapturesRequest
	if !readOptionalJSON(w, r, &req) {
		return
	}
	days := s.CaptureRetentionDays
	if req.OlderThanDays != nil {
		days = *req.OlderThanDays
	}
	maxGB := s.CaptureMaxGB
	if req.MaxGB != nil {
		maxGB = *req.MaxGB
	}
	if days < 0 {
		writeError(w, http.StatusBadRequest, "older_than_days must be non-negative")
		return
	}
	if maxGB < 0 || math.IsNaN(maxGB) || math.IsInf(maxGB, 0) || maxGB*(1<<30) >= float64(math.MaxInt64) {
		writeError(w, http.StatusBadRequest, "max_gb must be non-negative")
		return
	}
	var olderThan time.Time
	if days > 0 {
		olderThan = s.Now().AddDate(0, 0, -days)
	}
	var maxBytes int64
	if maxGB > 0 {
		maxBytes = int64(maxGB * (1 << 30))
	}
	res, err := s.Capture.Prune(r.Context(), olderThan, maxBytes)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		s.writeFailure(w, r, err)
		return
	}
	s.Log.Info("admin captures pruned",
		"older_than_days", days, "max_gb", maxGB,
		"captures_deleted", res.CapturesDeleted, "blobs_deleted", res.BlobsDeleted,
		"bytes_before", res.BytesBefore, "bytes_after", res.BytesAfter,
		"via", s.adminVia(r))
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) captureFilter(r *http.Request) (capture.Filter, error) {
	q := r.URL.Query()
	now := s.Now()
	f := capture.Filter{
		Key:       q.Get("key"),
		Model:     q.Get("model"),
		Upstream:  q.Get("upstream"),
		Account:   q.Get("account"),
		Route:     q.Get("route"),
		Format:    q.Get("format"),
		Outcome:   q.Get("outcome"),
		StickyKey: cmp.Or(q.Get("session"), q.Get("sticky_key")),
		RequestID: cmp.Or(q.Get("request_id"), q.Get("request")),
	}
	if v := q.Get("status"); v != "" {
		st, err := strconv.Atoi(v)
		if err != nil || st < 1 {
			return f, errors.New("status: want a positive HTTP status code")
		}
		f.Status = st
	}
	var err error
	relBase := now
	if v := q.Get("to"); v != "" {
		if f.Until, err = time.Parse(time.RFC3339, v); err != nil {
			return f, errors.New("to: want an RFC 3339 time")
		}
		relBase = f.Until
	}
	switch {
	case q.Get("from") != "":
		if f.Since, err = time.Parse(time.RFC3339, q.Get("from")); err != nil {
			return f, errors.New("from: want an RFC 3339 time")
		}
	case q.Get("since") != "":
		if f.Since, err = parseSince(q.Get("since"), now, relBase); err != nil {
			return f, err
		}
	}
	if !f.Since.IsZero() && !f.Until.IsZero() && !f.Until.After(f.Since) {
		return f, errors.New("to must be after from/since")
	}
	return f, nil
}

func parseBoolQuery(v string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "0", "false", "no":
		return false, nil
	case "1", "true", "yes":
		return true, nil
	default:
		return false, fmt.Errorf("want 0, 1, true or false")
	}
}
