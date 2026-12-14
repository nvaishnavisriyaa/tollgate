package gateway

import (
	"bytes"
	"encoding/json"
	"io"
)

// usageTokens returns usage.total_tokens from an OpenAI-style JSON object, or
// x_groq.usage.total_tokens (where Groq reports usage in streamed chunks).
func usageTokens(b []byte) float64 {
	type usage struct {
		TotalTokens float64 `json:"total_tokens"`
	}
	var v struct {
		Usage *usage `json:"usage"`
		XGroq *struct {
			Usage *usage `json:"usage"`
		} `json:"x_groq"`
	}
	if json.Unmarshal(b, &v) != nil {
		return 0
	}
	switch {
	case v.Usage != nil:
		return v.Usage.TotalTokens
	case v.XGroq != nil && v.XGroq.Usage != nil:
		return v.XGroq.Usage.TotalTokens
	}
	return 0
}

// usageScanner passes a Server-Sent Events stream through unchanged while
// watching its "data:" lines for a usage object. Providers send usage in the
// final chunk (OpenAI with stream_options.include_usage, Groq always), and
// some send a running total in every chunk, so the last value seen is
// recorded once, when the stream ends.
//
// Memory is bounded: a line longer than maxLine is skipped, not buffered.
type usageScanner struct {
	body     io.ReadCloser
	line     []byte
	skip     bool // current line overflowed maxLine
	last     float64
	reported bool
	report   func(float64)
}

const maxLine = 64 << 10

var usageKey = []byte(`"usage"`)

func newUsageScanner(body io.ReadCloser, report func(float64)) *usageScanner {
	return &usageScanner{body: body, report: report}
}

func (u *usageScanner) Read(p []byte) (int, error) {
	n, err := u.body.Read(p)
	u.scan(p[:n])
	if err == io.EOF {
		u.flush()
	}
	return n, err
}

func (u *usageScanner) Close() error {
	u.flush()
	return u.body.Close()
}

func (u *usageScanner) flush() {
	if !u.reported && u.last > 0 {
		u.report(u.last)
	}
	u.reported = true
}

func (u *usageScanner) scan(b []byte) {
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		chunk := b
		if i >= 0 {
			chunk = b[:i]
		}
		if !u.skip {
			if len(u.line)+len(chunk) > maxLine {
				u.skip, u.line = true, u.line[:0]
			} else {
				u.line = append(u.line, chunk...)
			}
		}
		if i < 0 {
			return
		}
		if !u.skip {
			u.handleLine(bytes.TrimSuffix(u.line, []byte("\r")))
		}
		u.line, u.skip = u.line[:0], false
		b = b[i+1:]
	}
}

func (u *usageScanner) handleLine(l []byte) {
	data, ok := bytes.CutPrefix(l, []byte("data:"))
	if !ok || !bytes.Contains(data, usageKey) {
		return
	}
	if n := usageTokens(bytes.TrimSpace(data)); n > 0 {
		u.last = n
	}
}
