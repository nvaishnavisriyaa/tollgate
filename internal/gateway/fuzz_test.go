package gateway

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
)

// The stream scanner passes bytes through unchanged however they are split,
// never panics, and reports at most once.
func FuzzUsageScanner(f *testing.F) {
	f.Add([]byte("data: {\"usage\":{\"total_tokens\":3}}\n\ndata: [DONE]\n\n"), uint8(3))
	f.Add([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\r\n\r\n"), uint8(1))
	f.Add([]byte("data: \"usage\" {\"x_groq\":{\"usage\":{\"total_tokens\":1e309}}}\n"), uint8(7))
	f.Fuzz(func(t *testing.T, stream []byte, size uint8) {
		n := int(size)%64 + 1
		reports := 0
		u := newUsageScanner(io.NopCloser(strings.NewReader(string(stream))), func(v float64, _ bool) {
			reports++
			if v <= 0 || v != v {
				t.Fatalf("reported %v", v)
			}
		}).withEstimate(1)
		var out []byte
		buf := make([]byte, n)
		for {
			k, err := u.Read(buf)
			out = append(out, buf[:k]...)
			if err != nil {
				break
			}
		}
		u.Close()
		u.Close()
		if string(out) != string(stream) {
			t.Fatal("stream altered")
		}
		if reports > 1 {
			t.Fatalf("reported %d times", reports)
		}
	})
}

// Model parsing and usage injection never panic, and an injected body is
// valid JSON that asks for usage while keeping the model.
func FuzzRequestRewrite(f *testing.F) {
	f.Add([]byte(`{"model":"m","stream":true,"messages":[]}`))
	f.Add([]byte(`{"model":"m","stream":true,"stream_options":{"include_usage":false}}`))
	f.Add([]byte(`{"model":7}`))
	f.Add([]byte(`[{"model":"m"}]`))
	f.Fuzz(func(t *testing.T, body []byte) {
		if !json.Valid(body) {
			return
		}
		model, err := requestModel(body)
		out, err2 := requireStreamUsage(body)
		if err != nil || err2 != nil {
			return
		}
		if !json.Valid(out) {
			t.Fatalf("invalid JSON after rewrite: %q", out)
		}
		// Keys are exact, as providers read them (not Go's case-insensitive structs).
		var req map[string]any
		if json.Unmarshal(out, &req) == nil && req["stream"] == true {
			opts, _ := req["stream_options"].(map[string]any)
			if opts["include_usage"] != true {
				t.Fatalf("streaming request without include_usage after rewrite: %q", out)
			}
		}
		if again, err := requestModel(out); err != nil || again != model {
			t.Fatalf("rewrite changed the model: %q -> %q", model, again)
		}
	})
}

// Header parsing never panics; request IDs are always safe header values.
func FuzzHeaders(f *testing.F) {
	f.Add("Bearer k", "abc")
	f.Add("bearer\x00", "x\r\nInjected: 1")
	f.Fuzz(func(t *testing.T, auth, id string) {
		bearerToken(auth)
		got := requestID(id)
		if len(got) == 0 || len(got) > 128 || strings.ContainsFunc(got, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
			t.Fatalf("unsafe request ID %q from %q", got, id)
		}
	})
}
