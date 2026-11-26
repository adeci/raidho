package cli

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/adeci/raidho/internal/capture"
	"github.com/adeci/raidho/internal/web"
)

const capturesListHelp = `Lists captured request/response metadata newest first (admin-only).

Columns:
  ID        numeric capture id (pass to 'captures show ID')
  TIME      when the attempt started (local time)
  REQUEST   first 8 characters of the request id
  KEY       client key name
  MODEL     model as the client called it
  ACCOUNT   upstream › account alias that served the attempt
  STATUS    HTTP status and outcome (with error code when present)
  DURATION  time until the attempt ended
  REQ       raw request payload size
  RESP      raw response payload size (* marks responses truncated at the cap)
  COST      API-equivalent cost

When more rows match than --limit, the last line gives the --before value
for the next page.`

func captureFilterFlags(fs *flag.FlagSet, o *opts) {
	fs.StringVar(&o.key, "key", "", "only captures made with the client key called `K`")
	fs.StringVar(&o.model, "model", "", "only model `M`, as clients call it")
	fs.StringVar(&o.session, "session", "", "only captures with sticky session id `S`")
	fs.StringVar(&o.request, "request-id", "", "only captures of request `ID`")
	fs.StringVar(&o.outcome, "outcome", "", "only captures with outcome `O` (e.g. completed, failed)")
	fs.StringVar(&o.since, "since", "", sinceHelp)
	fs.StringVar(&o.from, "from", "", "start of window as an RFC 3339 `TIME` (overrides --since)")
	fs.StringVar(&o.to, "to", "", "end of window as an RFC 3339 `TIME` (default now)")
}

func captureFilterQuery(o *opts) url.Values {
	q := url.Values{}
	for k, v := range map[string]string{
		"key":        o.key,
		"model":      o.model,
		"session":    o.session,
		"request_id": o.request,
		"outcome":    o.outcome,
		"since":      o.since,
		"from":       o.from,
		"to":         o.to,
	} {
		if v != "" {
			q.Set(k, v)
		}
	}
	return q
}

func captureListSetup(fs *flag.FlagSet, o *opts) {
	captureFilterFlags(fs, o)
	fs.IntVar(&o.limit, "limit", 50, "print at most `N` rows (1-1000)")
	fs.Int64Var(&o.before, "before", 0, "continue below capture `ID` (from the previous page)")
}

var captureCmds = []*cmd{{
	path:    "captures",
	flags:   "[--key K] [--model M] [--session S] [--request-id ID] [--outcome O] [--since D] [--from T] [--to T] [--limit 50] [--before ID]",
	summary: "captured payloads (admin-only; see subcommands)",
	help:    capturesListHelp,
	admin:   true,
	setup:   captureListSetup,
	run:     runCapturesList,
}, {
	path:    "captures list",
	flags:   "[--key K] [--model M] [--session S] [--request-id ID] [--outcome O] [--since D] [--from T] [--to T] [--limit 50] [--before ID]",
	summary: "list captured attempts, newest first",
	help:    capturesListHelp,
	admin:   true,
	setup:   captureListSetup,
	run:     runCapturesList,
}, {
	path:    "captures show",
	args:    []string{"ID"},
	flags:   "[--raw]",
	summary: "show a captured request and response by capture id or request id",
	help: `Fetches a hydrated capture by numeric capture ID, or every captured attempt
sharing a request ID. Pass --raw to include raw wire response bytes/SSE.`,
	admin: true,
	setup: func(fs *flag.FlagSet, o *opts) {
		fs.BoolVar(&o.raw, "raw", false, "include raw wire response bytes/SSE")
	},
	run: runCapturesShow,
}, {
	path:    "captures export",
	flags:   "[--key K] [--model M] [--session S] [--request-id ID] [--outcome O] [--since D] [--from T] [--to T] [--limit N] [--raw] [--out PATH]",
	summary: "stream hydrated captures as NDJSON",
	help: `Streams hydrated captures matching the filters in ascending ID order as
newline-delimited JSON (NDJSON). Writes to stdout by default, or to PATH
(created 0600) with --out. Pass --raw to include raw wire response bytes/SSE.`,
	admin: true,
	setup: func(fs *flag.FlagSet, o *opts) {
		captureFilterFlags(fs, o)
		fs.IntVar(&o.limit, "limit", 0, "export at most `N` captures (0 for unlimited)")
		fs.BoolVar(&o.raw, "raw", false, "include raw wire response bytes/SSE")
		fs.StringVar(&o.outPath, "out", "", "write NDJSON to file `PATH` instead of stdout")
	},
	run: runCapturesExport,
}, {
	path:    "captures stats",
	summary: "capture counts, deduplicated storage size and drop counter",
	help:    "Prints aggregate capture counts, blob counts, raw/stored bytes, deduplication ratio, live captures.db size, oldest/newest capture timestamps, and dropped captures.",
	admin:   true,
	run:     runCapturesStats,
}, {
	path:    "captures prune",
	flags:   "[--days N] [--max-gb F]",
	summary: "delete expired or oldest captures and reclaim space",
	help: `Runs capture retention and/or size pruning immediately and deletes orphaned
blobs. Omitted flags default to the server's configured --capture-retention-days
and --capture-max-gb; pass 0 to disable that limit for this run.`,
	admin: true,
	setup: func(fs *flag.FlagSet, o *opts) {
		fs.IntVar(&o.days, "days", 0, "delete captures older than `N` days (0 disables age expiry)")
		fs.Float64Var(&o.maxGB, "max-gb", 0, "trim oldest captures until live DB size <= `GIB` GiB (0 disables size cap)")
	},
	run: runCapturesPrune,
}}

func runCapturesList(c *call) error {
	q := captureFilterQuery(c.o)
	q.Set("limit", strconv.Itoa(c.o.limit))
	if c.o.before > 0 {
		q.Set("before", strconv.FormatInt(c.o.before, 10))
	}
	var res web.CapturesResponse
	raw, err := c.api.call(c.ctx, "GET", "/api/admin/captures?"+q.Encode(), nil, &res)
	if err != nil || c.o.json {
		c.maybeJSON(raw, err)
		return err
	}
	t := (&table{}).nums("ID").text("TIME", "REQUEST", "KEY", "MODEL", "ACCOUNT", "STATUS").
		nums("DURATION", "REQ", "RESP", "COST")
	for _, s := range res.Captures {
		respBytes := humanBytes(s.RespRawBytes)
		if s.RespTruncated {
			respBytes += "*"
		}
		t.add(
			strconv.FormatInt(s.ID, 10),
			s.TS.Local().Format("01-02 15:04:05"),
			short(s.RequestID),
			cmp.Or(s.KeyName, "-"),
			cmp.Or(s.Model, "-"),
			servedBy(s.Upstream, s.Account),
			statusText(s.Status, s.Outcome, s.ErrorCode),
			millis(s.DurationMS),
			humanBytes(s.ReqRawBytes),
			respBytes,
			dollars(float64(s.CostMicros)/1e6),
		)
	}
	t.write(c.out)
	if res.NextBefore > 0 {
		fmt.Fprintf(c.out, "\nmore: --before %d\n", res.NextBefore)
	}
	return nil
}

func runCapturesShow(c *call) error {
	path := "/api/admin/captures/" + url.PathEscape(c.args[0])
	if c.o.raw {
		path += "?raw=1"
	}
	var res struct {
		Capture   *capture.Record  `json:"capture"`
		RequestID string           `json:"request_id"`
		Captures  []capture.Record `json:"captures"`
	}
	raw, err := c.api.call(c.ctx, "GET", path, nil, &res)
	if err != nil || c.o.json {
		c.maybeJSON(raw, err)
		return err
	}
	if res.Capture != nil {
		writeCaptureRecord(c.out, *res.Capture, 1, 1)
		return nil
	}
	for i, rec := range res.Captures {
		if i > 0 {
			fmt.Fprintln(c.out)
		}
		writeCaptureRecord(c.out, rec, i+1, len(res.Captures))
	}
	return nil
}

func writeCaptureRecord(w io.Writer, rec capture.Record, idx, total int) {
	if total > 1 {
		fmt.Fprintf(w, "capture #%d (attempt %d/%d, request %s)\n", rec.ID, idx, total, rec.RequestID)
	} else {
		fmt.Fprintf(w, "capture #%d (request %s)\n", rec.ID, rec.RequestID)
	}
	fmt.Fprintf(w, "  time:     %s\n", rec.TS.Local().Format("2006-01-02 15:04:05"))
	fmt.Fprintf(w, "  key:      %s\n", cmp.Or(rec.KeyName, "-"))
	fmt.Fprintf(w, "  model:    %s (%s / %s)\n", cmp.Or(rec.Model, "-"), cmp.Or(rec.Route, "-"), servedBy(rec.Upstream, rec.Account))
	if rec.StickyKey != "" {
		fmt.Fprintf(w, "  session:  %s\n", rec.StickyKey)
	}
	timing := "duration " + millis(rec.DurationMS)
	if rec.TTFTMS > 0 {
		timing = "ttft " + millis(rec.TTFTMS) + ", " + timing
	}
	fmt.Fprintf(w, "  status:   %s (%s)\n", statusText(rec.Status, rec.Outcome, rec.ErrorCode), timing)
	fmt.Fprintf(w, "  tokens:   %s in · %s cache_r · %s cache_w · %s out · %s\n",
		count(rec.InTok), count(rec.CacheReadTok), count(rec.CacheWriteTok), count(rec.OutTok),
		dollars(float64(rec.CostMicros)/1e6))
	trunc := ""
	if rec.RespTruncated {
		trunc = " (truncated)"
	}
	fmt.Fprintf(w, "  bytes:    req %s · resp %s%s\n", humanBytes(rec.ReqRawBytes), humanBytes(rec.RespRawBytes), trunc)
	if rec.ScrubHits > 0 {
		parts := make([]string, 0, len(rec.ScrubRules))
		for _, rule := range slices.Sorted(maps.Keys(rec.ScrubRules)) {
			parts = append(parts, fmt.Sprintf("%s=%d", rule, rec.ScrubRules[rule]))
		}
		if len(parts) > 0 {
			fmt.Fprintf(w, "  scrub:    %d hit(s) (%s)\n", rec.ScrubHits, strings.Join(parts, ", "))
		} else {
			fmt.Fprintf(w, "  scrub:    %d hit(s)\n", rec.ScrubHits)
		}
	}
	if len(rec.Request) > 0 {
		fmt.Fprintln(w, "\nrequest:")
		writePrettyJSON(w, rec.Request)
	}
	if len(rec.Response) > 0 {
		fmt.Fprintln(w, "\nresponse:")
		writePrettyJSON(w, rec.Response)
	}
	if rec.RawResponse != "" {
		fmt.Fprintln(w, "\nraw_response:")
		fmt.Fprint(w, rec.RawResponse)
		if !strings.HasSuffix(rec.RawResponse, "\n") {
			fmt.Fprintln(w)
		}
	}
}

func writePrettyJSON(w io.Writer, raw json.RawMessage) {
	var buf bytes.Buffer
	if err := json.Indent(&buf, raw, "", "  "); err != nil {
		w.Write(raw)
		if len(raw) == 0 || raw[len(raw)-1] != '\n' {
			fmt.Fprintln(w)
		}
		return
	}
	buf.WriteByte('\n')
	w.Write(buf.Bytes())
}

func runCapturesExport(c *call) error {
	q := captureFilterQuery(c.o)
	if c.o.limit > 0 {
		q.Set("limit", strconv.Itoa(c.o.limit))
	}
	if c.o.raw {
		q.Set("raw", "1")
	}
	path := "/api/admin/captures/export"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	rc, err := c.api.openStream(c.ctx, path, "application/x-ndjson")
	if err != nil {
		return err
	}
	defer rc.Close()

	if c.o.outPath == "" {
		if _, err := copyAndVerifyNDJSON(c.ctx, c.out, rc); err != nil {
			if c.ctx.Err() != nil {
				return c.ctx.Err()
			}
			return fmt.Errorf("export captures: %w", err)
		}
		return nil
	}

	dir := filepath.Dir(c.o.outPath)
	base := filepath.Base(c.o.outPath)
	tmp, err := os.CreateTemp(dir, "."+base+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	keepTmp := false
	defer func() {
		if !keepTmp {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp file %s: %w", tmpPath, err)
	}
	n, copyErr := copyAndVerifyNDJSON(c.ctx, tmp, rc)
	if copyErr != nil {
		_ = tmp.Close()
		if c.ctx.Err() != nil {
			return c.ctx.Err()
		}
		return fmt.Errorf("export captures: %w", copyErr)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync %s: %w", tmpPath, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, c.o.outPath); err != nil {
		return fmt.Errorf("rename %s to %s: %w", tmpPath, c.o.outPath, err)
	}
	keepTmp = true
	fmt.Fprintf(c.errw, "exported %s to %s\n", humanBytes(n), c.o.outPath)
	return nil
}

// copyAndVerifyNDJSON streams NDJSON lines from src to dst without a fixed line
// size cap, rejecting terminal server error lines ({"error":"..."}) and
// mid-record truncation so failed exports never succeed silently.
func copyAndVerifyNDJSON(ctx context.Context, dst io.Writer, src io.Reader) (int64, error) {
	br := bufio.NewReaderSize(src, 64<<10)
	var total int64
	for {
		line, readErr := br.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				if msg, ok := ndjsonErrorLine(trimmed); ok {
					return total, fmt.Errorf("server reported: %s", msg)
				}
				if readErr == io.EOF && !bytes.HasSuffix(line, []byte("\n")) && !json.Valid(trimmed) {
					return total, errors.New("truncated export stream")
				}
			}
			n, werr := dst.Write(line)
			total += int64(n)
			if werr != nil {
				return total, werr
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return total, nil
			}
			if ctx.Err() != nil {
				return total, ctx.Err()
			}
			return total, readErr
		}
	}
}

func ndjsonErrorLine(trimmed []byte) (string, bool) {
	if len(trimmed) > 64<<10 || len(trimmed) < 2 || trimmed[0] != '{' || !bytes.Contains(trimmed, []byte(`"error"`)) {
		return "", false
	}
	var env struct {
		ID    int64  `json:"id"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(trimmed, &env); err == nil && env.ID == 0 && env.Error != "" {
		return env.Error, true
	}
	return "", false
}

func runCapturesStats(c *call) error {
	var st capture.Stats
	raw, err := c.api.call(c.ctx, "GET", "/api/admin/captures/stats", nil, &st)
	if err != nil || c.o.json {
		c.maybeJSON(raw, err)
		return err
	}
	ratio := ""
	if st.RawBytes > 0 && st.StoredBytes > 0 {
		r := float64(st.RawBytes) / float64(st.StoredBytes)
		ratio = fmt.Sprintf(" (%.1f× dedup)", r)
	}
	fmt.Fprintf(c.out, "captures:  %s (%s blobs)\n", count(st.Captures), count(st.Blobs))
	fmt.Fprintf(c.out, "payload:   %s raw · %s stored%s\n", humanBytes(st.RawBytes), humanBytes(st.StoredBytes), ratio)
	fmt.Fprintf(c.out, "db size:   %s\n", humanBytes(st.DBBytes))
	fmt.Fprintf(c.out, "range:     %s to %s\n", stamp(st.OldestAt), stamp(st.NewestAt))
	fmt.Fprintf(c.out, "dropped:   %s\n", count(st.Dropped))
	return nil
}

func runCapturesPrune(c *call) error {
	var req web.PruneCapturesRequest
	if c.flagSet("days") {
		if c.o.days < 0 {
			return usageError("--days must be non-negative")
		}
		req.OlderThanDays = new(c.o.days)
	}
	if c.flagSet("max-gb") {
		if c.o.maxGB < 0 {
			return usageError("--max-gb must be non-negative")
		}
		req.MaxGB = new(c.o.maxGB)
	}
	var res capture.PruneResult
	raw, err := c.api.callLong(c.ctx, "POST", "/api/admin/captures/prune", req, &res)
	if err != nil || c.o.json {
		c.maybeJSON(raw, err)
		return err
	}
	fmt.Fprintf(c.out, "pruned %s capture(s), %s blob(s) (db %s -> %s)\n",
		count(res.CapturesDeleted), count(res.BlobsDeleted),
		humanBytes(res.BytesBefore), humanBytes(res.BytesAfter))
	return nil
}
