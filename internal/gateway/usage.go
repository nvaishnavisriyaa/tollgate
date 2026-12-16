package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
)

// usageTokens returns usage.total_tokens from an OpenAI-style JSON object, or
// x_groq.usage.total_tokens (where Groq reports usage in streamed chunks).
// Missing, negative or non-finite values count as 0.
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
	n := 0.0
	switch {
	case v.Usage != nil:
		n = v.Usage.TotalTokens
	case v.XGroq != nil && v.XGroq.Usage != nil:
		n = v.XGroq.Usage.TotalTokens
	}
	if n <= 0 || math.IsInf(n, 0) || math.IsNaN(n) {
		return 0
	}
	return n
}

// estimateTokens is the fallback when a provider reports no usage: about four
// characters per token, rounded up, so the estimate errs towards charging more.
func estimateTokens(chars int) float64 { return math.Ceil(float64(chars) / 4) }

// streamText returns how many characters of generated text a streamed chunk
// carries (answer and reasoning), for estimating usage.
func streamText(data []byte) int {
	var v struct {
		Choices []struct {
			Text  string `json:"text"`
			Delta struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
				Reasoning        string `json:"reasoning"`
			} `json:"delta"`
		} `json:"choices"`
	}
	if json.Unmarshal(data, &v) != nil {
		return 0
	}
	n := 0
	for _, c := range v.Choices {
		n += len(c.Text) + len(c.Delta.Content) + len(c.Delta.ReasoningContent) + len(c.Delta.Reasoning)
	}
	return n
}

// usageScanner passes a Server-Sent Events stream through unchanged while
// watching its "data:" lines for a usage object. Providers send usage in the
// final chunk (OpenAI with stream_options.include_usage, Groq always), and
// some send a running total in every chunk, so the last value seen is
// recorded once, when the stream ends. If no usage arrives, it reports an
// estimate from the generated text instead (when estimate is set).
//
// Memory is bounded: a line longer than maxLine is skipped, not buffered.
// The callback runs at most once, however Read and Close are called.
type usageScanner struct {
	body     io.ReadCloser
	line     []byte
	skip     bool // current line overflowed maxLine
	last     float64
	chars    int     // generated characters seen, for the estimate
	prompt   float64 // estimated prompt tokens, added to the estimate
	estimate bool
	reported bool
	report   func(n float64, estimated bool)
}

const maxLine = 64 << 10

var usageKey = []byte(`"usage"`)

func newUsageScanner(body io.ReadCloser, report func(float64, bool)) *usageScanner {
	return &usageScanner{body: body, report: report}
}

// withEstimate makes the scanner report an estimate when the stream carries no usage.
func (u *usageScanner) withEstimate(promptTokens float64) *usageScanner {
	u.estimate, u.prompt = true, promptTokens
	return u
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
	if u.reported {
		return
	}
	u.reported = true
	switch {
	case u.last > 0:
		u.report(u.last, false)
	case u.estimate && u.chars > 0:
		u.report(u.prompt+estimateTokens(u.chars), true)
	}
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
	if !ok {
		return
	}
	data = bytes.TrimSpace(data)
	if bytes.Contains(data, usageKey) {
		if n := usageTokens(data); n > 0 {
			u.last = n
		}
	}
	if u.estimate {
		u.chars += streamText(data)
	}
}
