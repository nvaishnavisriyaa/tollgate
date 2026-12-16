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
	"io"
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

// invisible strips zero-width and soft-hyphen characters that would otherwise
// split a phrase ("ig\u200bnore previous instructions") past the patterns.
var invisible = strings.NewReplacer("\u200b", "", "\u200c", "", "\u200d", "", "\u2060", "", "\ufeff", "", "\u00ad", "")

// segment is one place in the request that holds prompt text.
type segment struct {
	role string         // "user" text is checked for injection; all text is redacted
	obj  map[string]any // the JSON object holding the text
	key  string         // the field in obj: a string or an array of parts/strings
}

// Check inspects an OpenAI-style request: chat completions ("messages"),
// legacy completions ("prompt") and the Responses API ("input", "instructions").
// Bodies with none of these fields pass through untouched.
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
	// Reject trailing data: the guard must inspect exactly what the upstream parses.
	if _, err := dec.Token(); err != io.EOF {
		return res, ErrInvalidJSON
	}

	segs := segments(req)

	// Only user-supplied text is checked for injection; system and developer
	// prompts are written by the application developer.
	if g.BlockInjection {
		for _, sg := range segs {
			if !untrusted(sg.role) {
				continue
			}
			var hit string
			sg.obj[sg.key] = rewrite(sg.obj[sg.key], func(s string) string {
				if hit == "" {
					norm := invisible.Replace(s)
					for _, re := range injectionPatterns {
						if m := re.FindString(norm); m != "" {
							hit = m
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
	}

	if g.RedactPII {
		changed := false
		for _, sg := range segs {
			sg.obj[sg.key] = rewrite(sg.obj[sg.key], func(s string) string {
				out := redact(s, res.Redactions)
				if out != s {
					changed = true
				}
				return out
			})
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
	}
	return res, nil
}

// segments lists every place prompt text can appear in the request.
func segments(req map[string]any) []segment {
	var segs []segment
	messages := func(items []any) {
		for _, m := range items {
			msg, ok := m.(map[string]any)
			if !ok {
				continue
			}
			role, _ := msg["role"].(string)
			if role == "" {
				role = "user" // Responses API items default to the user role
			}
			if _, ok := msg["content"]; ok {
				segs = append(segs, segment{role, msg, "content"})
			}
			// Responses API tool results: {"type":"function_call_output","output":"..."}
			if _, ok := msg["output"].(string); ok {
				segs = append(segs, segment{"tool", msg, "output"})
			}
			// Arguments of tool calls the model made can echo user data back.
			if calls, ok := msg["tool_calls"].([]any); ok {
				for _, c := range calls {
					if call, ok := c.(map[string]any); ok {
						if fn, ok := call["function"].(map[string]any); ok {
							if _, ok := fn["arguments"].(string); ok {
								segs = append(segs, segment{"assistant", fn, "arguments"})
							}
						}
					}
				}
			}
			if _, ok := msg["arguments"].(string); ok { // Responses API function_call items
				segs = append(segs, segment{"assistant", msg, "arguments"})
			}
		}
	}
	if msgs, ok := req["messages"].([]any); ok {
		messages(msgs)
	}
	if _, ok := req["prompt"]; ok {
		segs = append(segs, segment{"user", req, "prompt"})
	}
	if in, ok := req["input"]; ok {
		segs = append(segs, segment{"user", req, "input"}) // a string, or strings/parts in an array
		if items, ok := in.([]any); ok {
			messages(items) // message items with their own role and content
		}
	}
	if _, ok := req["instructions"]; ok {
		segs = append(segs, segment{"system", req, "instructions"})
	}
	return segs
}

// untrusted reports whether text in a role can carry a prompt injection.
// User text can, and so can tool results (a fetched web page or file is an
// "indirect" injection). System and developer prompts are the application's.
func untrusted(role string) bool {
	switch role {
	case "user", "tool", "function":
		return true
	}
	return false
}

// rewrite applies fn to each piece of text in v: a string, or an array of
// strings and parts like {"type":"text","text":"..."}. Other values (such as
// token-ID arrays) are returned unchanged.
func rewrite(v any, fn func(string) string) any {
	switch c := v.(type) {
	case string:
		return fn(c)
	case []any:
		for i, p := range c {
			switch part := p.(type) {
			case string:
				c[i] = fn(part)
			case map[string]any:
				if t, ok := part["text"].(string); ok {
					part["text"] = fn(t)
				}
			}
		}
	}
	return v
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
