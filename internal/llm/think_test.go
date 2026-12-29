package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// A spec's thinking setting reaches Ollama: off as false, a level as
// itself (only for a model that thinks), and the model's default as nothing.
func TestThinkSettingReachesOllama(t *testing.T) {
	var mu sync.Mutex
	var sent []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		json.NewDecoder(r.Body).Decode(&req)
		if r.URL.Path == "/api/show" {
			caps := []string{"completion"}
			if m, _ := req["model"].(string); strings.Contains(m, "think") {
				caps = append(caps, "thinking")
			}
			json.NewEncoder(w).Encode(map[string]any{"capabilities": caps})
			return
		}
		mu.Lock()
		sent = append(sent, req)
		mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"message": map[string]string{"role": "assistant", "content": "ok"}, "done": true})
	}))
	defer srv.Close()
	t.Setenv("OLLAMA_HOST", srv.URL)
	for _, c := range []struct {
		model, think string
		want         any // nil: no "think" sent
	}{
		{"a-think-model", "off", false},
		{"a-think-model", "low", "low"},
		{"a-think-model", "on", true},
		{"a-think-model", "", nil},
		{"plain-model", "low", nil}, // asking a model that can't think is an error
	} {
		sent = nil
		if _, _, err := chat(context.Background(), ChatRequest{Model: c.model, Think: c.think,
			Messages: []Message{{Role: "user", Content: "hi"}}}, nil); err != nil {
			t.Fatal(err)
		}
		got, has := sent[0]["think"]
		if c.want == nil && has || c.want != nil && got != c.want {
			t.Errorf("%s think=%q: sent %v (%v), want %v", c.model, c.think, got, has, c.want)
		}
	}
}
