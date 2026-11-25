package upstream

import (
	"encoding/json"
	"testing"
)

func TestEditJSON(t *testing.T) {
	setStore := func(f map[string]json.RawMessage) error {
		f["store"] = json.RawMessage("false")
		return nil
	}
	tests := []struct {
		name string
		body string
		edit func(map[string]json.RawMessage) error
		want string
	}{
		{
			name: "existing key replaced in place",
			body: `{"model": "a",  "store" :true , "input":[1, 2]}`,
			edit: setStore,
			want: `{"model": "a",  "store" :false , "input":[1, 2]}`,
		},
		{
			name: "absent key inserted after the brace",
			body: "{\n  \"model\": \"a\",\n  \"input\": \"<b>&\"\n}",
			edit: setStore,
			want: "{\"store\":false,\n  \"model\": \"a\",\n  \"input\": \"<b>&\"\n}",
		},
		{
			name: "nested key of the same name untouched",
			body: `{"metadata":{"store":true},"tools":[{"store":1}]}`,
			edit: setStore,
			want: `{"store":false,"metadata":{"store":true},"tools":[{"store":1}]}`,
		},
		{
			name: "empty object",
			body: ` { } `,
			edit: setStore,
			want: ` {"store":false } `,
		},
		{
			name: "unchanged body is identical",
			body: "{ \"a\" : 1.50 ,\"b\":\"x\\\"y\" }",
			edit: func(map[string]json.RawMessage) error { return nil },
			want: "{ \"a\" : 1.50 ,\"b\":\"x\\\"y\" }",
		},
		{
			name: "deleted middle field takes its comma",
			body: `{"a":1, "b":2, "c":3}`,
			edit: func(f map[string]json.RawMessage) error { delete(f, "b"); return nil },
			want: `{"a":1, "c":3}`,
		},
		{
			name: "deleted last field takes the comma before it",
			body: `{"a":1, "b":{"x":[]} }`,
			edit: func(f map[string]json.RawMessage) error { delete(f, "b"); return nil },
			want: `{"a":1 }`,
		},
		{
			name: "duplicate keys keep their bytes when unchanged",
			body: `{"a":1,"a":2,"b":3}`,
			edit: func(f map[string]json.RawMessage) error { f["b"] = json.RawMessage(`4`); return nil },
			want: `{"a":1,"a":2,"b":4}`,
		},
		{
			name: "duplicate key replaced even when matching last value",
			body: `{"store":true,"store":false}`,
			edit: setStore,
			want: `{"store":false}`,
		},
		{
			name: "duplicate key replaced with new value collapses earlier copies",
			body: `{"a":1, "store":true, "b":2, "store":true}`,
			edit: setStore,
			want: `{"a":1, "b":2, "store":false}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := EditJSON([]byte(tt.body), tt.edit)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tt.want {
				t.Errorf("got  %s\nwant %s", got, tt.want)
			}
			if !json.Valid(got) {
				t.Errorf("result is not valid JSON: %s", got)
			}
		})
	}
}

func TestEditJSONRejects(t *testing.T) {
	for _, body := range []string{`[1]`, `"x"`, `{"a":`, ``} {
		if _, err := EditJSON([]byte(body), func(map[string]json.RawMessage) error { return nil }); err == nil {
			t.Errorf("EditJSON(%q) succeeded", body)
		}
	}
	_, err := EditJSON([]byte(`{}`), func(f map[string]json.RawMessage) error {
		f["a"] = json.RawMessage(`{bad`)
		return nil
	})
	if err == nil {
		t.Error("an invalid new value was accepted")
	}
}
