package testkit

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/llm"
	"github.com/baldur/machinefriends/internal/ui"
)

// Capture records output instead of printing.
type Capture struct {
	mu    sync.Mutex
	out   strings.Builder
	slots map[string]*strings.Builder
	ends  map[string]string
}

func (c *Capture) Print(s string) { c.mu.Lock(); c.out.WriteString(s); c.mu.Unlock() }
func (c *Capture) Route(string)   {}
func (c *Capture) SlotBegin(slot, header, prompt string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.slots == nil {
		c.slots, c.ends = map[string]*strings.Builder{}, map[string]string{}
	}
	if c.slots[slot] == nil {
		c.slots[slot] = &strings.Builder{}
	}
}
func (c *Capture) SlotText(slot, s string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if b := c.slots[slot]; b != nil {
		b.WriteString(s)
	}
}
func (c *Capture) SlotStatus(string, string)    {}
func (c *Capture) SlotStats(string, llm.Stats)  {}
func (c *Capture) SlotEnd(slot, summary string) { c.mu.Lock(); c.ends[slot] = summary; c.mu.Unlock() }
func (c *Capture) String() string               { c.mu.Lock(); defer c.mu.Unlock(); return c.out.String() }
func (c *Capture) Reply(slot string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if b := c.slots[slot]; b != nil {
		return b.String()
	}
	return ""
}

// UseCapture swaps in a captureUI for the duration of a test.
func UseCapture(t *testing.T) *Capture {
	c := &Capture{slots: map[string]*strings.Builder{}, ends: map[string]string{}}
	prev := ui.Current
	ui.Current = c
	t.Cleanup(func() { ui.Current = prev })
	return c
}

// FakeOllama serves scripted assistant messages per model (or an echo of
// the model name; a message with Role "error" is answered with HTTP 400), a fixed /api/show answer, and records chat requests.
type FakeOllama struct {
	mu       sync.Mutex
	replies  map[string][]llm.Message
	Requests []map[string]any
}

func (f *FakeOllama) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req map[string]any
	json.NewDecoder(r.Body).Decode(&req)
	if r.URL.Path == "/api/show" {
		caps := []string{"completion", "tools"}
		if m, _ := req["model"].(string); strings.Contains(m, "think") { // a reasoning model
			caps = append(caps, "thinking")
		}
		json.NewEncoder(w).Encode(map[string]any{
			"capabilities": caps,
			"parameters":   "temperature 0.7\ntop_k 20\nstop \"<|im_end|>\"",
			"details":      map[string]any{"family": "qwen3", "parameter_size": "8B", "quantization_level": "Q4_K_M"},
			"model_info":   map[string]any{"qwen3.context_length": 40960},
		})
		return
	}
	f.mu.Lock()
	f.Requests = append(f.Requests, req)
	model, _ := req["model"].(string)
	reply := llm.Message{Role: "assistant", Content: "reply from " + model}
	if q := f.replies[model]; len(q) > 0 {
		reply, f.replies[model] = q[0], q[1:]
	}
	f.mu.Unlock()
	if reply.Role == "error" { // a scripted refusal, as Ollama sends it
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]any{"error": reply.Content})
		return
	}
	json.NewEncoder(w).Encode(map[string]any{"message": reply, "done": true,
		"prompt_eval_count": 100, "eval_count": 10, "eval_duration": int64(time.Second / 2)})
}

// RequestsFor returns the recorded chat requests for one model.
func (f *FakeOllama) RequestsFor(model string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []map[string]any
	for _, r := range f.Requests {
		if r["model"] == model {
			out = append(out, r)
		}
	}
	return out
}

func StartFake(t *testing.T, model string, replies ...llm.Message) *FakeOllama {
	f := &FakeOllama{replies: map[string][]llm.Message{model: replies}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	t.Setenv("OLLAMA_HOST", srv.URL)
	return f
}

// Home points MF_HOME at a temporary folder with the default config.
func Home(t *testing.T) config.Config {
	t.Helper()
	t.Setenv("MF_HOME", t.TempDir())
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func Spec(name string, strength int, cloud bool) config.ModelSpec {
	m := name
	if cloud {
		m = config.BedrockPrefix + name
	}
	return config.ModelSpec{Name: name, Model: m, Strength: strength, Ctx: 8000}
}

// GitRepo makes a project with one commit.
func GitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"config", "user.email", "t@t"}, {"config", "user.name", "t"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	os.WriteFile(dir+"/go.mod", []byte("module demo\n\ngo 1.21\n"), 0644)
	os.WriteFile(dir+"/main.go", []byte("package main\n\nfunc main() {}\n"), 0644)
	exec.Command("git", "-C", dir, "add", ".").Run()
	if out, err := exec.Command("git", "-C", dir, "commit", "-qm", "init").CombinedOutput(); err != nil {
		t.Fatalf("commit: %s", out)
	}
	return dir
}
