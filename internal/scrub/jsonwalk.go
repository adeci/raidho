package scrub

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

const maxJSONDepth = 512

var (
	errInvalidJSON = errors.New("invalid JSON")
	errMaxDepth    = errors.New("JSON nesting depth exceeds limit")
)

type deferredString struct {
	key        string
	start      int
	end        int
	hasEsc     bool
	specialEsc bool
}

type rawSpan struct {
	ruleIdx  uint16
	priority uint8
	rawStart int
	rawEnd   int
	secret   []byte
}

type jsonWalkState struct {
	s            *Scrubber
	b            []byte
	spans        []rawSpan
	unrewritable map[string]struct{}
	unrewHits    int
	unrewCounts  map[string]int
}

// fastValidateAndPrescan validates RFC 8259 JSON syntax (max depth 512) and
// checks whether any rule anchor or JSON escape requiring decode appears.
func (s *Scrubber) fastValidateAndPrescan(b []byte) (bool, error) {
	p := fastParser{s: s, b: b}
	p.skipWS()
	if p.pos >= len(b) {
		return false, errInvalidJSON
	}
	if err := p.parseValue(0); err != nil {
		return false, err
	}
	p.skipWS()
	if p.pos != len(b) {
		return false, errInvalidJSON
	}
	return p.needsWalk, nil
}

type fastParser struct {
	s         *Scrubber
	b         []byte
	pos       int
	needsWalk bool
}

func (p *fastParser) skipWS() {
	b := p.b
	i := p.pos
	for i < len(b) {
		switch b[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			p.pos = i
			return
		}
	}
	p.pos = i
}

func (p *fastParser) parseValue(depth int) error {
	b := p.b
	if p.pos >= len(b) {
		return errInvalidJSON
	}
	switch b[p.pos] {
	case '"':
		return p.parseString()
	case '{':
		if depth >= maxJSONDepth {
			return errMaxDepth
		}
		p.pos++
		p.skipWS()
		if p.pos >= len(b) {
			return errInvalidJSON
		}
		if b[p.pos] == '}' {
			p.pos++
			return nil
		}
		for {
			if p.pos >= len(b) || b[p.pos] != '"' {
				return errInvalidJSON
			}
			if err := p.parseString(); err != nil {
				return err
			}
			p.skipWS()
			if p.pos >= len(b) || b[p.pos] != ':' {
				return errInvalidJSON
			}
			p.pos++
			p.skipWS()
			if err := p.parseValue(depth + 1); err != nil {
				return err
			}
			p.skipWS()
			if p.pos >= len(b) {
				return errInvalidJSON
			}
			if b[p.pos] == '}' {
				p.pos++
				return nil
			}
			if b[p.pos] != ',' {
				return errInvalidJSON
			}
			p.pos++
			p.skipWS()
		}
	case '[':
		if depth >= maxJSONDepth {
			return errMaxDepth
		}
		p.pos++
		p.skipWS()
		if p.pos >= len(b) {
			return errInvalidJSON
		}
		if b[p.pos] == ']' {
			p.pos++
			return nil
		}
		for {
			if err := p.parseValue(depth + 1); err != nil {
				return err
			}
			p.skipWS()
			if p.pos >= len(b) {
				return errInvalidJSON
			}
			if b[p.pos] == ']' {
				p.pos++
				return nil
			}
			if b[p.pos] != ',' {
				return errInvalidJSON
			}
			p.pos++
			p.skipWS()
		}
	case 't':
		if p.pos+4 <= len(b) && b[p.pos+1] == 'r' && b[p.pos+2] == 'u' && b[p.pos+3] == 'e' {
			p.pos += 4
			return nil
		}
		return errInvalidJSON
	case 'f':
		if p.pos+5 <= len(b) && b[p.pos+1] == 'a' && b[p.pos+2] == 'l' && b[p.pos+3] == 's' && b[p.pos+4] == 'e' {
			p.pos += 5
			return nil
		}
		return errInvalidJSON
	case 'n':
		if p.pos+4 <= len(b) && b[p.pos+1] == 'u' && b[p.pos+2] == 'l' && b[p.pos+3] == 'l' {
			p.pos += 4
			return nil
		}
		return errInvalidJSON
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return p.parseNumber()
	default:
		return errInvalidJSON
	}
}

func (p *fastParser) parseNumber() error {
	b := p.b
	i := p.pos
	n := len(b)
	if b[i] == '-' {
		i++
		if i >= n {
			return errInvalidJSON
		}
	}
	if b[i] == '0' {
		i++
	} else if b[i] >= '1' && b[i] <= '9' {
		i++
		for i < n && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	} else {
		return errInvalidJSON
	}
	if i < n && b[i] == '.' {
		i++
		if i >= n || b[i] < '0' || b[i] > '9' {
			return errInvalidJSON
		}
		for i < n && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	}
	if i < n && (b[i] == 'e' || b[i] == 'E') {
		i++
		if i < n && (b[i] == '+' || b[i] == '-') {
			i++
		}
		if i >= n || b[i] < '0' || b[i] > '9' {
			return errInvalidJSON
		}
		for i < n && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	}
	p.pos = i
	return nil
}

var jsonStrSpecial = func() [256]uint8 {
	var t [256]uint8
	for i := range 0x20 {
		t[i] = 3
	}
	t['"'] = 1
	t['\\'] = 2
	return t
}()

func (p *fastParser) parseString() error {
	b := p.b
	n := len(b)
	i := p.pos + 1
	strStart := i

	if !p.needsWalk {
		bm := &p.s.bitmap
		hasEscKw := p.s.hasEscKeyword
		var prev uint16
		for i < n {
			c := b[i]
			if sp := jsonStrSpecial[c]; sp != 0 {
				if sp == 1 {
					p.pos = i + 1
					return nil
				}
				if sp == 3 {
					return errInvalidJSON
				}
				i++
				if i >= n {
					return errInvalidJSON
				}
				switch b[i] {
				case '"', '\\', 'b', 'f', 'n', 'r', 't':
					i++
					if hasEscKw {
						p.needsWalk = true
						goto finishString
					}
				case '/':
					i++
					p.needsWalk = true
					goto finishString
				case 'u':
					if i+4 >= n || !isHex4(b[i+1], b[i+2], b[i+3], b[i+4]) {
						return errInvalidJSON
					}
					i += 5
					p.needsWalk = true
					goto finishString
				default:
					return errInvalidJSON
				}
				prev = 0
				continue
			}
			k := prev | uint16(c)
			prev = uint16(c) << 8
			if bm[k>>6]&(1<<(k&63)) != 0 {
				if p.s.matchesAnyAnchor(b, strStart, i-1, k) {
					p.needsWalk = true
					i++
					goto finishString
				}
			}
			i++
		}
		return errInvalidJSON
	}

finishString:
	for i < n {
		c := b[i]
		if sp := jsonStrSpecial[c]; sp != 0 {
			if sp == 1 {
				p.pos = i + 1
				return nil
			}
			if sp == 3 {
				return errInvalidJSON
			}
			i++
			if i >= n {
				return errInvalidJSON
			}
			switch b[i] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				i++
			case 'u':
				if i+4 >= n || !isHex4(b[i+1], b[i+2], b[i+3], b[i+4]) {
					return errInvalidJSON
				}
				i += 5
			default:
				return errInvalidJSON
			}
			continue
		}
		i++
	}
	return errInvalidJSON
}

func (s *Scrubber) matchesAnyAnchor(b []byte, minStart, sigPos int, k uint16) bool {
	n := len(b)
	for _, e := range s.bucketEntries(k) {
		litStart := sigPos - int(e.sigOff)
		litEnd := litStart + len(e.lit)
		if litStart < minStart || litEnd > n {
			continue
		}
		if e.fold {
			if !equalFoldASCII(b[litStart:litEnd], e.lit) {
				continue
			}
		} else {
			if string(b[litStart:litEnd]) != e.lit {
				continue
			}
		}
		r := &s.rules[e.ruleIdx]
		if r.preCheck != nil && !r.preCheck(b, litStart) {
			continue
		}
		return true
	}
	return false
}

func (s *Scrubber) hasBitmapHit(raw []byte) bool {
	n := len(raw)
	if n < 2 {
		return false
	}
	bm := &s.bitmap
	for i := 0; i < n-1; i++ {
		k := uint16(raw[i])<<8 | uint16(raw[i+1])
		if bm[k>>6]&(1<<(k&63)) != 0 {
			if s.matchesAnyAnchor(raw, 0, i, k) {
				return true
			}
		}
	}
	return false
}

func isHexByte(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func isHex4(a, b, c, d byte) bool {
	return isHexByte(a) && isHexByte(b) && isHexByte(c) && isHexByte(d)
}

func (s *Scrubber) walkJSON(b []byte) *jsonWalkState {
	st := &jsonWalkState{s: s, b: b}
	pos := skipJSONSpace(b, 0)
	st.walkValue(pos, "", "")
	return st
}

func (st *jsonWalkState) walkValue(pos int, parentKey, parentType string) int {
	b := st.b
	if pos >= len(b) {
		return pos
	}
	switch b[pos] {
	case '{':
		return st.walkObject(pos, parentKey, parentType)
	case '[':
		return st.walkArray(pos, parentKey, parentType)
	case '"':
		start, end, hasEsc, specialEsc, next := scanValidString(b, pos)
		st.scanStringValue(start, end, hasEsc, specialEsc)
		return next
	default:
		return skipValidPrimitive(b, pos)
	}
}

func (st *jsonWalkState) walkArray(pos int, parentKey, parentType string) int {
	b := st.b
	pos = skipJSONSpace(b, pos+1)
	if pos < len(b) && b[pos] == ']' {
		return pos + 1
	}
	for pos < len(b) {
		pos = st.walkValue(pos, parentKey, parentType)
		pos = skipJSONSpace(b, pos)
		if pos >= len(b) {
			return pos
		}
		if b[pos] == ']' {
			return pos + 1
		}
		pos = skipJSONSpace(b, pos+1)
	}
	return pos
}

func (st *jsonWalkState) walkObject(pos int, parentKey, parentType string) int {
	b := st.b
	pos = skipJSONSpace(b, pos+1)
	if pos < len(b) && b[pos] == '}' {
		return pos + 1
	}

	var objType string
	var objMediaType string
	var deferred []deferredString

	for pos < len(b) {
		kStart, kEnd, kHasEsc, kSpecialEsc, afterKey := scanValidString(b, pos)
		st.scanObjectKey(kStart, kEnd, kHasEsc, kSpecialEsc)
		key := decodeKeyForMatch(b[kStart:kEnd], kHasEsc)

		pos = skipJSONSpace(b, afterKey)
		pos = skipJSONSpace(b, pos+1) // past ':'

		switch {
		case key == "type" && pos < len(b) && b[pos] == '"':
			vStart, vEnd, vHasEsc, vSpecialEsc, next := scanValidString(b, pos)
			objType = decodeSimpleString(b[vStart:vEnd], vHasEsc)
			st.scanStringValue(vStart, vEnd, vHasEsc, vSpecialEsc)
			pos = next
		case key == "media_type" && pos < len(b) && b[pos] == '"':
			vStart, vEnd, vHasEsc, vSpecialEsc, next := scanValidString(b, pos)
			objMediaType = decodeMediaType(b[vStart:vEnd], vHasEsc)
			st.scanStringValue(vStart, vEnd, vHasEsc, vSpecialEsc)
			pos = next
		case key == "url" && (parentKey == "image_url" || parentType == "image_url" || parentType == "input_image") && pos < len(b) && b[pos] == '"':
			vStart, vEnd, vHasEsc, vSpecialEsc, next := scanValidString(b, pos)
			if !isNonTextBase64DataURI(b[vStart:vEnd], vHasEsc) {
				st.scanStringValue(vStart, vEnd, vHasEsc, vSpecialEsc)
			}
			pos = next
		case (key == "thinking" || key == "signature" || key == "data" || key == "encrypted_content" || key == "image_url" || key == "file_data") && pos < len(b) && b[pos] == '"':
			vStart, vEnd, vHasEsc, vSpecialEsc, next := scanValidString(b, pos)
			deferred = append(deferred, deferredString{
				key:        key,
				start:      vStart,
				end:        vEnd,
				hasEsc:     vHasEsc,
				specialEsc: vSpecialEsc,
			})
			pos = next
		default:
			pos = st.walkValue(pos, key, objType)
		}

		pos = skipJSONSpace(b, pos)
		if pos >= len(b) {
			break
		}
		if b[pos] == '}' {
			pos++
			break
		}
		pos = skipJSONSpace(b, pos+1) // past ','
	}

	for _, d := range deferred {
		if st.shouldSkipDeferred(objType, objMediaType, d) {
			continue
		}
		st.scanStringValue(d.start, d.end, d.hasEsc, d.specialEsc)
	}
	return pos
}

func (st *jsonWalkState) shouldSkipDeferred(objType, objMediaType string, d deferredString) bool {
	switch objType {
	case "thinking":
		return d.key == "thinking" || d.key == "signature"
	case "redacted_thinking":
		return d.key == "data"
	case "reasoning":
		return d.key == "encrypted_content"
	case "base64":
		return d.key == "data" && !isTextMediaType(objMediaType) && looksLikeBase64(st.b[d.start:d.end], d.hasEsc)
	case "input_image":
		return d.key == "image_url" && isNonTextBase64DataURI(st.b[d.start:d.end], d.hasEsc)
	case "input_file":
		return d.key == "file_data"
	}
	return false
}

func (st *jsonWalkState) scanObjectKey(start, end int, hasEsc, specialEsc bool) {
	raw := st.b[start:end]
	if len(raw) < 2 {
		return
	}
	var matches []rawMatch
	var text []byte
	if !hasEsc {
		text = raw
		st.s.scanSlice(raw, &matches)
	} else {
		if !specialEsc && !st.s.hasEscKeyword && !st.s.hasBitmapHit(raw) {
			return
		}
		decoded, _ := decodeJSONString(raw)
		text = decoded
		st.s.scanSlice(decoded, &matches)
	}
	if len(matches) == 0 {
		return
	}
	merged := mergeMatches(matches, text)
	if st.unrewritable == nil {
		st.unrewritable = make(map[string]struct{}, len(merged))
		st.unrewCounts = make(map[string]int, len(merged))
	}
	for _, m := range merged {
		id := st.s.rules[m.ruleIdx].id
		st.unrewritable[id] = struct{}{}
		st.unrewHits++
		st.unrewCounts[id]++
	}
}

func (st *jsonWalkState) scanStringValue(start, end int, hasEsc, specialEsc bool) {
	raw := st.b[start:end]
	if len(raw) < 2 {
		return
	}
	if !hasEsc {
		var matches []rawMatch
		st.s.scanSlice(raw, &matches)
		if len(matches) == 0 {
			return
		}
		merged := mergeMatches(matches, raw)
		for _, m := range merged {
			st.spans = append(st.spans, rawSpan{
				ruleIdx:  m.ruleIdx,
				priority: m.priority,
				rawStart: start + m.start,
				rawEnd:   start + m.end,
				secret:   raw[m.start:m.end],
			})
		}
		return
	}

	if !specialEsc && !st.s.hasEscKeyword && !st.s.hasBitmapHit(raw) {
		return
	}
	decoded, offsets := decodeJSONString(raw)
	var matches []rawMatch
	st.s.scanSlice(decoded, &matches)
	if len(matches) == 0 {
		return
	}
	merged := mergeMatches(matches, decoded)
	for _, m := range merged {
		st.spans = append(st.spans, rawSpan{
			ruleIdx:  m.ruleIdx,
			priority: m.priority,
			rawStart: start + offsets[m.start],
			rawEnd:   start + offsets[m.end],
			secret:   decoded[m.start:m.end],
		})
	}
}

func decodeKeyForMatch(raw []byte, hasEsc bool) string {
	if !hasEsc {
		switch string(raw) {
		case "type":
			return "type"
		case "media_type":
			return "media_type"
		case "thinking":
			return "thinking"
		case "signature":
			return "signature"
		case "data":
			return "data"
		case "encrypted_content":
			return "encrypted_content"
		case "url":
			return "url"
		case "image_url":
			return "image_url"
		case "file_data":
			return "file_data"
		default:
			return ""
		}
	}
	if len(raw) > 120 {
		return ""
	}
	decoded, _ := decodeJSONString(raw)
	switch string(decoded) {
	case "type":
		return "type"
	case "media_type":
		return "media_type"
	case "thinking":
		return "thinking"
	case "signature":
		return "signature"
	case "data":
		return "data"
	case "encrypted_content":
		return "encrypted_content"
	case "url":
		return "url"
	case "image_url":
		return "image_url"
	case "file_data":
		return "file_data"
	default:
		return ""
	}
}

func decodeMediaType(raw []byte, hasEsc bool) string {
	if len(raw) > 128 {
		return ""
	}
	if !hasEsc {
		return string(raw)
	}
	decoded, _ := decodeJSONString(raw)
	return string(decoded)
}

func isTextMediaType(mt string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(mt)), "text/")
}

func looksLikeBase64(raw []byte, hasEsc bool) bool {
	if len(raw) == 0 {
		return false
	}
	sample := raw
	if len(sample) > 512 {
		sample = sample[:512]
	}
	if hasEsc {
		sample, _ = decodeJSONString(sample)
	}
	if len(sample) == 0 {
		return false
	}
	for _, c := range sample {
		if isBase64Char(c) || c == '_' || c == '-' || c == '\n' || c == '\r' {
			continue
		}
		return false
	}
	return true
}

func decodeSimpleString(raw []byte, hasEsc bool) string {
	if !hasEsc {
		switch string(raw) {
		case "thinking":
			return "thinking"
		case "redacted_thinking":
			return "redacted_thinking"
		case "reasoning":
			return "reasoning"
		case "base64":
			return "base64"
		case "image_url":
			return "image_url"
		case "input_image":
			return "input_image"
		case "input_file":
			return "input_file"
		default:
			return ""
		}
	}
	if len(raw) > 120 {
		return ""
	}
	decoded, _ := decodeJSONString(raw)
	return string(decoded)
}

func isNonTextBase64DataURI(raw []byte, hasEsc bool) bool {
	var head []byte
	if !hasEsc {
		head = raw
		if len(head) > 128 {
			head = head[:128]
		}
	} else {
		pfx := raw
		if len(pfx) > 256 {
			pfx = pfx[:256]
		}
		head, _ = decodeJSONString(pfx)
	}
	if len(head) < 13 || !equalFoldASCII(head[:5], "data:") {
		return false
	}
	comma := bytes.IndexByte(head, ',')
	if comma < 0 {
		return false
	}
	meta := strings.ToLower(string(head[5:comma]))
	if strings.HasPrefix(meta, "text/") {
		return false
	}
	return strings.HasSuffix(meta, ";base64") || strings.Contains(meta, ";base64;")
}

func skipJSONSpace(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\n' || b[i] == '\r') {
		i++
	}
	return i
}

// scanValidString scans a validated JSON string starting at opening quote pos.
func scanValidString(b []byte, pos int) (start, end int, hasEsc, specialEsc bool, next int) {
	i := pos + 1
	start = i
	n := len(b)
	for i < n {
		c := b[i]
		if c == '"' {
			return start, i, hasEsc, specialEsc, i + 1
		}
		if c == '\\' {
			hasEsc = true
			if i+1 < n && (b[i+1] == 'u' || b[i+1] == '/') {
				specialEsc = true
			}
			i += 2
			continue
		}
		i++
	}
	return start, i, hasEsc, specialEsc, i
}

func skipValidPrimitive(b []byte, i int) int {
	for i < len(b) {
		switch b[i] {
		case ',', '}', ']', ' ', '\t', '\r', '\n':
			return i
		}
		i++
	}
	return i
}

// decodeJSONString decodes raw JSON string contents (without surrounding quotes)
// and builds offsets[decodedIdx] -> rawIdx, with sentinel offsets[len(decoded)] = len(raw).
func decodeJSONString(raw []byte) ([]byte, []int) {
	decoded := make([]byte, 0, len(raw))
	offsets := make([]int, 0, len(raw)+1)
	var utf8Buf [4]byte

	i := 0
	n := len(raw)
	for i < n {
		c := raw[i]
		if c != '\\' {
			decoded = append(decoded, c)
			offsets = append(offsets, i)
			i++
			continue
		}
		if i+1 >= n {
			decoded = append(decoded, c)
			offsets = append(offsets, i)
			i++
			continue
		}
		switch raw[i+1] {
		case '"':
			decoded = append(decoded, '"')
			offsets = append(offsets, i)
			i += 2
		case '\\':
			decoded = append(decoded, '\\')
			offsets = append(offsets, i)
			i += 2
		case '/':
			decoded = append(decoded, '/')
			offsets = append(offsets, i)
			i += 2
		case 'b':
			decoded = append(decoded, '\b')
			offsets = append(offsets, i)
			i += 2
		case 'f':
			decoded = append(decoded, '\f')
			offsets = append(offsets, i)
			i += 2
		case 'n':
			decoded = append(decoded, '\n')
			offsets = append(offsets, i)
			i += 2
		case 'r':
			decoded = append(decoded, '\r')
			offsets = append(offsets, i)
			i += 2
		case 't':
			decoded = append(decoded, '\t')
			offsets = append(offsets, i)
			i += 2
		case 'u':
			if i+6 <= n {
				r1, ok1 := parseHex4(raw[i+2 : i+6])
				if ok1 {
					rawStart := i
					var r rune
					if utf16.IsSurrogate(r1) {
						if r1 >= 0xD800 && r1 <= 0xDBFF && i+12 <= n && raw[i+6] == '\\' && raw[i+7] == 'u' {
							if r2, ok2 := parseHex4(raw[i+8 : i+12]); ok2 && r2 >= 0xDC00 && r2 <= 0xDFFF {
								r = utf16.DecodeRune(r1, r2)
								i += 12
							} else {
								r = utf8.RuneError
								i += 6
							}
						} else {
							r = utf8.RuneError
							i += 6
						}
					} else {
						r = r1
						i += 6
					}
					k := utf8.EncodeRune(utf8Buf[:], r)
					decoded = append(decoded, utf8Buf[:k]...)
					for range k {
						offsets = append(offsets, rawStart)
					}
					continue
				}
			}
			decoded = append(decoded, raw[i])
			offsets = append(offsets, i)
			i++
		default:
			decoded = append(decoded, raw[i+1])
			offsets = append(offsets, i)
			i += 2
		}
	}
	offsets = append(offsets, n)
	return decoded, offsets
}

func parseHex4(b []byte) (rune, bool) {
	if len(b) < 4 {
		return 0, false
	}
	var v rune
	for i := range 4 {
		c := b[i]
		v <<= 4
		switch {
		case c >= '0' && c <= '9':
			v |= rune(c - '0')
		case c >= 'a' && c <= 'f':
			v |= rune(c - 'a' + 10)
		case c >= 'A' && c <= 'F':
			v |= rune(c - 'A' + 10)
		default:
			return 0, false
		}
	}
	return v, true
}

func (st *jsonWalkState) sortedUnrewritable() []string {
	if len(st.unrewritable) == 0 {
		return nil
	}
	out := make([]string, 0, len(st.unrewritable))
	for id := range st.unrewritable {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

func wrapJSONError(err error) error {
	return fmt.Errorf("scrub json: %w", err)
}
