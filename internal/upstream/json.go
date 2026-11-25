package upstream

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
)

// EditJSON lets edit change the top-level fields of a JSON object body and
// rewrites only what changed, keeping every other byte of the client's body.
// edit must not modify a value's bytes in place. New fields go right after
// the opening brace.
func EditJSON(body []byte, edit func(fields map[string]json.RawMessage) error) ([]byte, error) {
	open, members, err := scanObject(body)
	if err != nil {
		return nil, fmt.Errorf("body is not a JSON object: %w", err)
	}
	// As in encoding/json, the last of duplicate keys wins.
	orig := make(map[string]json.RawMessage, len(members))
	last := make(map[string]int, len(members))
	for i, m := range members {
		orig[m.key] = body[m.value:m.end]
		last[m.key] = i
	}
	fields := maps.Clone(orig)
	if err := edit(fields); err != nil {
		return nil, err
	}
	for k, v := range fields {
		if !json.Valid(v) {
			return nil, fmt.Errorf("new value of %q is not JSON", k)
		}
	}

	var kept []member
	for i, m := range members {
		v, ok := fields[m.key]
		if !ok {
			continue
		}
		// Drop earlier duplicates of a key that edit replaced, even when the
		// new bytes happen to match the last duplicate's original bytes.
		if !sameSlice(v, orig[m.key]) && i != last[m.key] {
			continue
		}
		kept = append(kept, m)
	}
	var added []string
	for _, k := range slices.Sorted(maps.Keys(fields)) {
		if _, ok := orig[k]; !ok {
			added = append(added, k)
		}
	}

	var out bytes.Buffer
	out.Grow(len(body) + 64)
	out.Write(body[:open+1])
	for i, k := range added {
		if i > 0 {
			out.WriteByte(',')
		}
		key, _ := json.Marshal(k)
		out.Write(key)
		out.WriteByte(':')
		out.Write(fields[k])
	}
	if len(members) == 0 {
		out.Write(body[open+1:])
		return out.Bytes(), nil
	}
	if len(added) > 0 && len(kept) > 0 {
		out.WriteByte(',')
	}
	out.Write(body[open+1 : members[0].start])
	for i, m := range kept {
		out.Write(body[m.start:m.value])
		if v := fields[m.key]; sameSlice(v, orig[m.key]) {
			out.Write(body[m.value:m.end])
		} else {
			out.Write(v)
		}
		if i < len(kept)-1 {
			out.Write(body[m.end:m.next])
		}
	}
	out.Write(body[members[len(members)-1].end:])
	return out.Bytes(), nil
}

func sameSlice(a, b json.RawMessage) bool {
	return len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0])
}

// member offsets: start is the key's opening quote, value..end the value,
// next the following member or the closing brace.
type member struct {
	key                     string
	start, value, end, next int
}

func scanObject(b []byte) (open int, members []member, err error) {
	if !json.Valid(b) {
		return 0, nil, errors.New("invalid JSON")
	}
	i := skipSpace(b, 0)
	if b[i] != '{' {
		return 0, nil, errors.New("not an object")
	}
	open = i
	i = skipSpace(b, i+1)
	for b[i] != '}' {
		start := i
		end := skipString(b, i)
		var key string
		if err := json.Unmarshal(b[start:end], &key); err != nil {
			return 0, nil, err
		}
		value := skipSpace(b, skipSpace(b, end)+1) // past the colon
		valueEnd := skipValue(b, value)
		i = skipSpace(b, valueEnd)
		if b[i] == ',' {
			i = skipSpace(b, i+1)
		}
		members = append(members, member{key: key, start: start, value: value, end: valueEnd, next: i})
	}
	return open, members, nil
}

func skipSpace(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\n' || b[i] == '\r') {
		i++
	}
	return i
}

func skipString(b []byte, i int) int {
	for i++; i < len(b); i++ {
		switch b[i] {
		case '\\':
			i++
		case '"':
			return i + 1
		}
	}
	return i
}

// skipValue returns the index after the value at b[i]. b must be valid JSON.
func skipValue(b []byte, i int) int {
	switch b[i] {
	case '"':
		return skipString(b, i)
	case '{', '[':
		depth := 0
		for i < len(b) {
			switch b[i] {
			case '"':
				i = skipString(b, i)
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1
				}
			}
			i++
		}
		return i
	}
	for i < len(b) {
		switch b[i] {
		case ',', '}', ']', ' ', '\t', '\r', '\n':
			return i
		}
		i++
	}
	return i
}
