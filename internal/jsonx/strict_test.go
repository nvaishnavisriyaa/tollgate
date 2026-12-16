package jsonx

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestStrict(t *testing.T) {
	ok := []string{
		`{}`, `[]`, `"s"`, `1`, `null`, ` {"a":1} `,
		`{"a":{"a":1},"b":[{"a":1},{"a":2}]}`, // the same key in different objects is fine
		`{"model":"m","Model":"x"}`,           // different keys to a case-sensitive parser
	}
	for _, s := range ok {
		if err := Strict([]byte(s)); err != nil {
			t.Errorf("%s: unexpected %v", s, err)
		}
	}
	bad := []string{
		``, `{`, `{"a":1}{"a":2}`, `{"a":1} x`, `{"a":1,"a":2}`, `{"x":{"b":1,"b":1}}`,
		`[{"a":1,"a":1}]`, `{"a":1,}`, `{a:1}`,
		strings.Repeat("[", MaxDepth+1) + strings.Repeat("]", MaxDepth+1),
	}
	for _, s := range bad {
		if err := Strict([]byte(s)); err == nil {
			t.Errorf("%.40s: expected an error", s)
		}
	}
	deepOK := strings.Repeat("[", MaxDepth) + strings.Repeat("]", MaxDepth)
	if err := Strict([]byte(deepOK)); err != nil {
		t.Errorf("depth %d should be allowed: %v", MaxDepth, err)
	}
}

func TestLooksLikeJSON(t *testing.T) {
	cases := []struct {
		ct, body string
		want     bool
	}{
		{"application/json", "", true},
		{"application/json; charset=utf-8", "x", true},
		{"application/vnd.api+json", "", true},
		{"", ` {"a":1}`, true},
		{"application/x-www-form-urlencoded", `{"a":1}`, true},
		{"", "a=1", false},
		{"multipart/form-data; boundary=x", `{"a":1}`, false},
		{"audio/wav", "RIFF", false},
	}
	for _, c := range cases {
		if got := LooksLikeJSON(c.ct, []byte(c.body)); got != c.want {
			t.Errorf("LooksLikeJSON(%q, %q) = %v", c.ct, c.body, got)
		}
	}
}

// Anything Strict accepts must also be valid to encoding/json, and Strict must never panic.
func FuzzStrict(f *testing.F) {
	for _, s := range []string{`{"a":[1,{"b":null}]}`, `{"a":1,"a":2}`, `[[[[`, `"\u0000"`, `{"model":"m"} `} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		if Strict(b) == nil && !json.Valid(b) {
			t.Fatalf("Strict accepted invalid JSON %q", b)
		}
	})
}
