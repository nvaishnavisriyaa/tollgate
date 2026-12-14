// Command mockllm is a fake OpenAI-compatible LLM server for demos and load tests.
// It echoes the last user message, so you can see what the gateway forwarded
// (for example, that PII was redacted).
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
)

func main() {
	addr := flag.String("addr", ":9001", "listen address")
	name := flag.String("name", "mock-a", "name returned in responses")
	latency := flag.Duration("latency", 20*time.Millisecond, "time before the first byte")
	tokenDelay := flag.Duration("token-delay", 30*time.Millisecond, "delay between streamed tokens")
	flag.Parse()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"object":"list","data":[{"id":"mock-llm","object":"model"}]}`)
	})
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Stream        bool `json:"stream"`
			StreamOptions struct {
				IncludeUsage bool `json:"include_usage"`
			} `json:"stream_options"`
			ChatTemplateKwargs struct { // NVIDIA build API: reasoning models think first
				EnableThinking bool `json:"enable_thinking"`
			} `json:"chat_template_kwargs"`
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, `{"error":{"message":"bad json"}}`, http.StatusBadRequest)
			return
		}
		lastUser, promptWords := "", 0
		for _, m := range req.Messages {
			s := text(m.Content)
			promptWords += len(strings.Fields(s))
			if m.Role == "user" {
				lastUser = s
			}
		}
		if r := []rune(lastUser); len(r) > 200 { // cut on a rune boundary, not mid-character
			lastUser = string(r[:200]) + "..."
		}
		reply := fmt.Sprintf("Hello from %s. You said: %s", *name, lastUser)
		words := strings.Fields(reply)
		var thinking []string
		if req.ChatTemplateKwargs.EnableThinking {
			thinking = strings.Fields("The user wants a reply. I am a mock, so I will echo their message.")
		}

		time.Sleep(*latency)
		w.Header().Set("X-Mock-Upstream", *name)
		completion := len(words) + len(thinking)
		usage := map[string]int{"prompt_tokens": promptWords, "completion_tokens": completion,
			"total_tokens": promptWords + completion}

		if !req.Stream {
			w.Header().Set("Content-Type", "application/json")
			msg := map[string]string{"role": "assistant", "content": reply}
			if len(thinking) > 0 {
				msg["reasoning_content"] = strings.Join(thinking, " ")
			}
			json.NewEncoder(w).Encode(map[string]any{
				"id": "chatcmpl-mock", "object": "chat.completion", "model": "mock-llm",
				"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": msg}},
				"usage":   usage,
			})
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		flusher := w.(http.Flusher)
		type token struct{ field, text string }
		var tokens []token
		for _, word := range thinking {
			tokens = append(tokens, token{"reasoning_content", word + " "})
		}
		for _, word := range words {
			tokens = append(tokens, token{"content", word + " "})
		}
		for _, tok := range tokens {
			chunk, _ := json.Marshal(map[string]any{
				"id": "chatcmpl-mock", "object": "chat.completion.chunk", "model": "mock-llm",
				"choices": []any{map[string]any{"index": 0, "delta": map[string]string{tok.field: tok.text}}},
			})
			fmt.Fprintf(w, "data: %s\n\n", chunk)
			flusher.Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(*tokenDelay):
			}
		}
		if req.StreamOptions.IncludeUsage { // like OpenAI: a final chunk with usage and no choices
			chunk, _ := json.Marshal(map[string]any{
				"id": "chatcmpl-mock", "object": "chat.completion.chunk", "model": "mock-llm",
				"choices": []any{}, "usage": usage,
			})
			fmt.Fprintf(w, "data: %s\n\n", chunk)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	})

	log.Printf("mockllm %s listening on %s", *name, *addr)
	log.Fatal(http.ListenAndServe(*addr, mux))
}

// text returns the text of a message's content: a string, or the "text"
// fields of multi-part content ([{"type":"text","text":"..."}]).
func text(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, p := range c {
			if m, ok := p.(map[string]any); ok {
				if t, ok := m["text"].(string); ok {
					parts = append(parts, t)
				}
			}
		}
		return strings.Join(parts, " ")
	}
	return ""
}
