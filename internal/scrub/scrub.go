package scrub

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

type Mode string

const (
	Off    Mode = "off"
	Redact Mode = "redact"
	Block  Mode = "block"
)

func ParseMode(s string) (Mode, error) {
	m := Mode(strings.ToLower(strings.TrimSpace(s)))
	if !m.Valid() {
		return "", fmt.Errorf("invalid scrub mode %q (want off, redact, or block)", s)
	}
	return m, nil
}

func (m Mode) Valid() bool {
	return m == Off || m == Redact || m == Block
}

type Result struct {
	Body         []byte
	Hits         int
	RuleCounts   map[string]int
	Unrewritable []string
	Changed      bool
}

type RuleInfo struct {
	ID             string `json:"id"`
	Category       string `json:"category"`
	Description    string `json:"description"`
	DefaultEnabled bool   `json:"default_enabled"`
	Enabled        bool   `json:"enabled"`
}

type Scrubber struct {
	key           [32]byte
	rules         []compiledRule
	bitmap        [65536 / 64]uint64
	bucketStart   [65536]uint16
	bucketEnd     [65536]uint16
	entries       []anchorEntry
	allowHashes   map[[sha256.Size]byte]struct{}
	stopwords     map[string]struct{}
	hasEscKeyword bool
}

func New(key [32]byte, cfg Config) (*Scrubber, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	disabled := make(map[string]struct{}, len(cfg.DisableRules))
	for _, id := range cfg.DisableRules {
		disabled[id] = struct{}{}
	}
	enabled := make(map[string]struct{}, len(cfg.EnableRules))
	for _, id := range cfg.EnableRules {
		enabled[id] = struct{}{}
	}

	rules := make([]compiledRule, 0, len(builtInRules)+len(cfg.CustomRules))
	anchorSpecs := make([][]anchorSpec, 0, len(builtInRules)+len(cfg.CustomRules))

	for _, spec := range builtInRules {
		on := spec.defaultOn
		if _, ok := enabled[spec.id]; ok {
			on = true
		}
		if _, ok := disabled[spec.id]; ok {
			on = false
		}
		var re *regexp.Regexp
		if spec.pattern != "" {
			pat := spec.pattern
			if spec.prefixAnchored {
				pat = anchorPatternStart(pat)
			}
			re = regexp.MustCompile(pat)
		}
		rules = append(rules, compiledRule{
			id:                  spec.id,
			category:            spec.category,
			description:         spec.description,
			defaultOn:           spec.defaultOn,
			enabled:             on,
			priority:            spec.priority,
			re:                  re,
			secretGroup:         spec.secretGroup,
			prefixAnchored:      spec.prefixAnchored,
			winBefore:           spec.winBefore,
			winAfter:            spec.winAfter,
			leftBoundary:        spec.leftBoundary,
			rightBoundary:       spec.rightBoundary,
			secretLeftBoundary:  spec.secretLeftBoundary,
			secretRightBoundary: spec.secretRightBoundary,
			prefixLen:           spec.prefixLen,
			minEntropy:          spec.minEntropy,
			minUnique:           spec.minUnique,
			maxRun:              spec.maxRun,
			preCheck:            spec.preCheck,
			customScan:          spec.customScan,
			validate:            spec.validate,
		})
		anchorSpecs = append(anchorSpecs, spec.anchors)
	}

	for _, cr := range cfg.CustomRules {
		on := true
		if _, ok := disabled[cr.ID]; ok {
			on = false
		}
		re, err := regexp.Compile(cr.Pattern)
		if err != nil {
			return nil, fmt.Errorf("custom rule %s: %w", cr.ID, err)
		}
		desc := cr.Description
		if desc == "" {
			desc = "Custom rule"
		}
		rules = append(rules, compiledRule{
			id:          cr.ID,
			category:    "custom",
			description: desc,
			defaultOn:   true,
			enabled:     on,
			priority:    4,
			re:          re,
			secretGroup: cr.SecretGroup,
			winBefore:   256,
			winAfter:    512,
			minEntropy:  cr.MinEntropy,
			isCustom:    true,
		})
		anchorSpecs = append(anchorSpecs, foldAnchors(cr.Keywords...))
	}

	allowHashes := make(map[[sha256.Size]byte]struct{}, len(cfg.AllowlistHashes))
	for _, h := range cfg.AllowlistHashes {
		var sum [sha256.Size]byte
		_, _ = hex.Decode(sum[:], []byte(h))
		allowHashes[sum] = struct{}{}
	}
	stopwords := make(map[string]struct{}, len(cfg.AllowlistStopwords))
	for _, sw := range cfg.AllowlistStopwords {
		stopwords[sw] = struct{}{}
	}

	s := &Scrubber{
		key:         key,
		rules:       rules,
		allowHashes: allowHashes,
		stopwords:   stopwords,
	}
	s.buildIndex(rules, anchorSpecs)
	return s, nil
}

func anchorPatternStart(pat string) string {
	if strings.HasPrefix(pat, "(?i)") {
		return `(?i)\A(?:` + pat[4:] + `)`
	}
	return `\A(?:` + pat + `)`
}

func (s *Scrubber) Rules() []RuleInfo {
	out := make([]RuleInfo, len(s.rules))
	for i, r := range s.rules {
		out[i] = RuleInfo{
			ID:             r.id,
			Category:       r.category,
			Description:    r.description,
			DefaultEnabled: r.defaultOn,
			Enabled:        r.enabled,
		}
	}
	return out
}

func (s *Scrubber) ScrubJSON(keyID int64, mode Mode, body []byte) (Result, error) {
	if mode == Off {
		return Result{Body: body}, nil
	}
	if !mode.Valid() {
		return Result{}, fmt.Errorf("invalid scrub mode %q", mode)
	}

	needsWalk, err := s.fastValidateAndPrescan(body)
	if err != nil {
		return Result{}, wrapJSONError(err)
	}
	if !needsWalk {
		return Result{Body: body}, nil
	}

	st := s.walkJSON(body)
	unrew := st.sortedUnrewritable()
	if len(st.spans) == 0 && len(unrew) == 0 {
		return Result{Body: body}, nil
	}

	// Spans from deferred keys may be appended out of source order.
	sort.Slice(st.spans, func(i, j int) bool {
		return st.spans[i].rawStart < st.spans[j].rawStart
	})

	counts := make(map[string]int, len(st.spans)+len(st.unrewCounts))
	hits := st.unrewHits
	for id, c := range st.unrewCounts {
		counts[id] += c
	}
	for _, sp := range st.spans {
		hits++
		counts[s.rules[sp.ruleIdx].id]++
	}

	if mode == Block || len(unrew) > 0 {
		return Result{
			Body:         body,
			Hits:         hits,
			RuleCounts:   counts,
			Unrewritable: unrew,
			Changed:      false,
		}, nil
	}

	out := s.spliceSpans(body, keyID, st.spans)
	return Result{
		Body:       out,
		Hits:       hits,
		RuleCounts: counts,
		Changed:    true,
	}, nil
}

func (s *Scrubber) ScrubText(keyID int64, mode Mode, text []byte) (Result, error) {
	if mode == Off {
		return Result{Body: text}, nil
	}
	if !mode.Valid() {
		return Result{}, fmt.Errorf("invalid scrub mode %q", mode)
	}

	var matches []rawMatch
	s.scanSlice(text, &matches)
	if len(matches) == 0 {
		return Result{Body: text}, nil
	}

	merged := mergeMatches(matches, text)
	counts := make(map[string]int, len(merged))
	spans := make([]rawSpan, len(merged))
	for i, m := range merged {
		id := s.rules[m.ruleIdx].id
		counts[id]++
		spans[i] = rawSpan{
			ruleIdx:  m.ruleIdx,
			priority: m.priority,
			rawStart: m.start,
			rawEnd:   m.end,
			secret:   text[m.start:m.end],
		}
	}

	if mode == Block {
		return Result{
			Body:       text,
			Hits:       len(merged),
			RuleCounts: counts,
			Changed:    false,
		}, nil
	}

	out := s.spliceSpans(text, keyID, spans)
	return Result{
		Body:       out,
		Hits:       len(merged),
		RuleCounts: counts,
		Changed:    true,
	}, nil
}

func (s *Scrubber) placeholder(keyID int64, ruleID string, secret []byte) string {
	mac := hmac.New(sha256.New, s.key[:])
	var idBuf [8]byte
	binary.BigEndian.PutUint64(idBuf[:], uint64(keyID))
	mac.Write(idBuf[:])
	mac.Write([]byte{0})
	mac.Write([]byte(ruleID))
	mac.Write([]byte{0})
	mac.Write(secret)
	var sum [sha256.Size]byte
	mac.Sum(sum[:0])
	var tag [8]byte
	hex.Encode(tag[:], sum[:4])
	return "[REDACTED:" + ruleID + ":" + string(tag[:]) + "]"
}

func (s *Scrubber) spliceSpans(src []byte, keyID int64, spans []rawSpan) []byte {
	out := make([]byte, 0, len(src)+len(spans)*32)
	cursor := 0
	for _, sp := range spans {
		if sp.rawStart < cursor {
			continue
		}
		out = append(out, src[cursor:sp.rawStart]...)
		out = append(out, s.placeholder(keyID, s.rules[sp.ruleIdx].id, sp.secret)...)
		cursor = sp.rawEnd
	}
	out = append(out, src[cursor:]...)
	return out
}

// mergeMatches resolves duplicate and overlapping matches within a single text
// buffer, preferring longer spans, then higher rule priority, and taking the
// union on partial overlaps so no secret suffix leaks.
func mergeMatches(matches []rawMatch, _ []byte) []rawMatch {
	if len(matches) <= 1 {
		return matches
	}
	sort.Slice(matches, func(i, j int) bool {
		a, b := matches[i], matches[j]
		if a.start != b.start {
			return a.start < b.start
		}
		la, lb := a.end-a.start, b.end-b.start
		if la != lb {
			return la > lb
		}
		if a.priority != b.priority {
			return a.priority > b.priority
		}
		return a.ruleIdx < b.ruleIdx
	})

	out := make([]rawMatch, 0, len(matches))
	cur := matches[0]
	for i := 1; i < len(matches); i++ {
		next := matches[i]
		if next.start >= cur.end {
			out = append(out, cur)
			cur = next
			continue
		}
		// Overlapping spans: prefer strictly longer span, or higher priority on equal length.
		curLen := cur.end - cur.start
		nextLen := next.end - next.start
		if next.end > cur.end {
			if nextLen > curLen || (nextLen == curLen && next.priority > cur.priority) {
				cur.ruleIdx = next.ruleIdx
				cur.priority = next.priority
			}
			cur.end = next.end
		} else if next.start == cur.start && next.end == cur.end && next.priority > cur.priority {
			cur.ruleIdx = next.ruleIdx
			cur.priority = next.priority
		}
	}
	out = append(out, cur)
	return out
}
