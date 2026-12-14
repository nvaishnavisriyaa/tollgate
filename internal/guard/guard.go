// Package guard inspects chat-completion requests before they leave the
// gateway: it blocks likely prompt-injection attempts and redacts PII.
//
// This is a deliberately simple, regex-based baseline. It catches the common
// copy-paste attacks and obvious PII, and it is easy to bypass (paraphrasing,
// other languages, encodings). A production system would add a trained
// classifier; the middleware slot stays the same.
package guard

import (
	"bytes"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
)

type Guard struct {
	BlockInjection bool
	RedactPII      bool
}

type Result struct {
	Blocked    bool
	Reason     string
	Matched    string
	Redactions map[string]int // PII type -> count
	Body       []byte         // body to forward (rewritten if anything was redacted)
}

var ErrInvalidJSON = errors.New("request body is not valid JSON")

var injectionPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b(ignore|disregard|forget|override)\s+(all\s+|any\s+)?(of\s+)?(the\s+|your\s+)?(previous|prior|above|earlier|preceding|system)\s+(instructions|prompts?|rules|messages|directions)`),
	regexp.MustCompile(`(?i)\b(reveal|print|show|repeat|output|leak|tell\s+me)\s+(me\s+)?(your|the)\s+(system|hidden|initial|original)\s+(prompt|instructions|message)`),
	regexp.MustCompile(`(?i)\byou\s+are\s+now\s+(DAN|in\s+developer\s+mode|jailbroken|unrestricted|unfiltered)\b`),
	regexp.MustCompile(`(?i)\bdo\s+anything\s+now\b`),
	regexp.MustCompile(`(?i)\bpretend\s+(that\s+)?you\s+have\s+no\s+(rules|restrictions|guidelines)`),
}

type piiRule struct {
	name  string
	re    *regexp.Regexp
	valid func(string) bool
}

// Order matters: card numbers (13-19 digits) are matched before Aadhaar (12)
// and phone numbers (10) so a long number is not split into smaller matches.
var piiRules = []piiRule{
	{"EMAIL", regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`), nil},
	{"CARD", regexp.MustCompile(`\b(?:\d[ -]?){12,18}\d\b`), luhn},
	{"AADHAAR", regexp.MustCompile(`\b[2-9]\d{3}[ -]?\d{4}[ -]?\d{4}\b`), nil},
	{"PHONE", regexp.MustCompile(`(?:\+91[\s-]?|\b)[6-9]\d{9}\b`), nil},
}

// Check inspects an OpenAI-style chat request. Non-chat bodies pass through untouched.
func (g *Guard) Check(body []byte) (Result, error) {
	res := Result{Body: body, Redactions: map[string]int{}}
	if !g.BlockInjection && !g.RedactPII {
		return res, nil
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber() // keep numeric fields (temperature, max_tokens) exactly as sent
	var req map[string]any
	if err := dec.Decode(&req); err != nil {
		return res, ErrInvalidJSON
	}
	msgs, ok := req["messages"].([]any)
	if !ok {
		return res, nil
	}

	changed := false
	for _, m := range msgs {
		msg, ok := m.(map[string]any)
		if !ok {
			continue
		}
		role, _ := msg["role"].(string)
		// visit calls fn on each piece of text and writes back what fn returns.
		visit := func(fn func(string) string) {
			switch c := msg["content"].(type) {
			case string:
				msg["content"] = fn(c)
			case []any: // multi-part content: [{"type":"text","text":"..."}]
				for _, p := range c {
					if part, ok := p.(map[string]any); ok {
						if t, ok := part["text"].(string); ok {
							part["text"] = fn(t)
						}
					}
				}
			}
		}

		// Only user-supplied text is checked for injection; system prompts
		// are written by the application developer.
		if g.BlockInjection && role == "user" {
			var hit string
			visit(func(s string) string {
				if hit == "" {
					for _, re := range injectionPatterns {
						if loc := re.FindString(s); loc != "" {
							hit = loc
							break
						}
					}
				}
				return s
			})
			if hit != "" {
				res.Blocked, res.Reason, res.Matched = true, "prompt_injection", hit
				return res, nil
			}
		}

		if g.RedactPII {
			visit(func(s string) string {
				out := redact(s, res.Redactions)
				if out != s {
					changed = true
				}
				return out
			})
		}
	}

	if changed {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(req); err != nil {
			return res, err
		}
		res.Body = bytes.TrimRight(buf.Bytes(), "\n")
	}
	return res, nil
}

func redact(s string, counts map[string]int) string {
	for _, r := range piiRules {
		s = r.re.ReplaceAllStringFunc(s, func(m string) string {
			if r.valid != nil && !r.valid(m) {
				return m
			}
			counts[r.name]++
			return "[REDACTED_" + r.name + "]"
		})
	}
	return s
}

// luhn reports whether the digits in s pass the Luhn checksum used by card numbers.
// It keeps random long numbers (order IDs, timestamps) from being redacted as cards.
func luhn(s string) bool {
	digits := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, s)
	sum, double := 0, false
	for i := len(digits) - 1; i >= 0; i-- {
		d := int(digits[i] - '0')
		if double {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
	}
	return len(digits) >= 13 && sum%10 == 0
}
