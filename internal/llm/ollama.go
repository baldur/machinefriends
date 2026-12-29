package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/baldur/machinefriends/internal/config"
)

// EstimateTokens is a rough token count (about 3 characters per token).
func EstimateTokens(m Message) int {
	n := len(m.Content)/3 + 4 + 1600*len(m.Images) // an image costs roughly a page of text
	for _, tc := range m.ToolCalls {
		if b, err := json.Marshal(tc.Function.Arguments); err == nil {
			n += len(b) / 3
		}
	}
	return n
}

type Message struct {
	Role      string     `json:"role"`
	Content   string     `json:"content"`
	ToolCalls []ToolCall `json:"tool_calls,omitempty"` // native tool calling (assistant)
	ToolName  string     `json:"tool_name,omitempty"`  // native tool calling (tool result)
	Images    []string   `json:"images,omitempty"`     // base64 images for vision models (Ollama's field name)
	// Thinking is a reasoning model's thinking before its reply, returned
	// with it for logs; it is never sent back to a model.
	Thinking string `json:"thinking,omitempty"`
}

type ToolCall struct {
	Function struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	} `json:"function"`
}

// Stats are the numbers Ollama reports for one model call.
type Stats struct {
	PromptTokens int
	OutputTokens int
	NumCtx       int
	LoadTime     time.Duration // > 0 when the model had to be (re)loaded
	PromptTime   time.Duration // reading the prompt
	EvalTime     time.Duration // generating the reply
	Total        time.Duration
	Cost         float64 // USD, cloud models only
	Cloud        bool
}

func (s Stats) TokPerSec() float64 {
	if s.EvalTime <= 0 {
		return 0
	}
	return float64(s.OutputTokens) / s.EvalTime.Seconds()
}

// Summary is the one-line footer shown under a reply.
func (s Stats) Summary() string {
	parts := []string{fmt.Sprintf("%d in + %d out tok", s.PromptTokens, s.OutputTokens)}
	if tps := s.TokPerSec(); tps > 0 {
		parts = append(parts, fmt.Sprintf("%.0f tok/s", tps))
	}
	if s.Total > 0 {
		parts = append(parts, fmt.Sprintf("%.1fs", s.Total.Seconds()))
	}
	if s.LoadTime > 500*time.Millisecond {
		parts = append(parts, fmt.Sprintf("load %.1fs", s.LoadTime.Seconds()))
	}
	if s.NumCtx > 0 {
		parts = append(parts, fmt.Sprintf("ctx %s/%s", Kilo(s.PromptTokens+s.OutputTokens), Kilo(s.NumCtx)))
	}
	if s.Cloud {
		parts = append(parts, FormatUSD(s.Cost))
	}
	return strings.Join(parts, " · ")
}

// OllamaURL returns the Ollama base URL, honouring OLLAMA_HOST.
func OllamaURL() string {
	host := os.Getenv("OLLAMA_HOST")
	if host == "" {
		return "http://localhost:11434"
	}
	if !strings.Contains(host, "://") {
		host = "http://" + host
	}
	return strings.TrimRight(host, "/")
}

type ChatRequest struct {
	Model    string
	Messages []Message
	Options  map[string]any // temperature, top_p, num_ctx, ...
	Tools    []any          // native tool calling, or nil
	// Think: "" the model's own default, "on", "off" (for a reasoning
	// model: answer without thinking first, which is faster), or a level
	// the model offers, such as "low" or "high".
	Think string
	// OnThinking, when set with streaming, gets the thinking as it arrives.
	OnThinking func(string)
}

// withoutThinking is the messages as sent: earlier thinking isn't.
func withoutThinking(in []Message) []Message {
	for _, m := range in {
		if m.Thinking != "" {
			out := make([]Message, len(in))
			for i, m := range in {
				m.Thinking = ""
				out[i] = m
			}
			return out
		}
	}
	return in
}

// chat sends one request to Ollama and returns the assistant message. If
// onToken is non-nil the reply is streamed and each text chunk is passed to
// it. Cancelling ctx aborts the request.
func chat(ctx context.Context, req ChatRequest, onToken func(string)) (Message, Stats, error) {
	body := map[string]any{
		"model":    req.Model,
		"messages": withoutThinking(req.Messages),
		"stream":   onToken != nil,
		"options":  req.Options,
	}
	if len(req.Tools) > 0 {
		body["tools"] = req.Tools
	}
	switch req.Think {
	case "off":
		body["think"] = false // harmless for a model that doesn't think
	case "on":
		if info, err := FetchModelInfo(ctx, req.Model); err == nil && info.Thinking {
			body["think"] = true // asking one that can't is an error
		}
	case "", "hide":
	default: // a level, e.g. "low"
		if info, err := FetchModelInfo(ctx, req.Model); err == nil && info.Thinking {
			body["think"] = req.Think
		}
	}
	jsonData, err := json.Marshal(body)
	if err != nil {
		return Message{}, Stats{}, err
	}

	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute) // big local models can be slow
	defer cancel()
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, OllamaURL()+"/api/chat", bytes.NewReader(jsonData))
	if err != nil {
		return Message{}, Stats{}, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(hreq)
	if err != nil {
		if ctx.Err() != nil {
			return Message{}, Stats{}, ctx.Err()
		}
		config.LogEvent(map[string]any{"type": "error", "error": err.Error()})
		return Message{}, Stats{}, fmt.Errorf("ollama: %w", err)
	}
	defer resp.Body.Close()

	type chunk struct {
		Message            Message `json:"message"`
		Done               bool    `json:"done"`
		Error              string  `json:"error"`
		PromptEvalCount    int     `json:"prompt_eval_count"`
		EvalCount          int     `json:"eval_count"`
		LoadDuration       int64   `json:"load_duration"`
		PromptEvalDuration int64   `json:"prompt_eval_duration"`
		EvalDuration       int64   `json:"eval_duration"`
		TotalDuration      int64   `json:"total_duration"`
	}

	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		var c chunk
		if json.Unmarshal(raw, &c) == nil && c.Error != "" {
			return Message{}, Stats{}, fmt.Errorf("ollama: %s", c.Error)
		}
		return Message{}, Stats{}, fmt.Errorf("ollama: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	reply := Message{Role: "assistant"}
	var full, thinking strings.Builder
	var stats Stats
	if n, ok := req.Options["num_ctx"].(int); ok {
		stats.NumCtx = n
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var c chunk
		if err := json.Unmarshal(line, &c); err != nil {
			continue
		}
		if c.Error != "" {
			return Message{}, stats, fmt.Errorf("ollama: %s", c.Error)
		}
		if c.Message.Thinking != "" {
			thinking.WriteString(c.Message.Thinking)
			if onToken != nil && req.OnThinking != nil {
				req.OnThinking(c.Message.Thinking)
			}
		}
		if c.Message.Content != "" {
			full.WriteString(c.Message.Content)
			if onToken != nil {
				onToken(c.Message.Content)
			}
		}
		reply.ToolCalls = append(reply.ToolCalls, c.Message.ToolCalls...)
		if c.Done {
			stats.PromptTokens, stats.OutputTokens = c.PromptEvalCount, c.EvalCount
			stats.LoadTime = time.Duration(c.LoadDuration)
			stats.PromptTime = time.Duration(c.PromptEvalDuration)
			stats.EvalTime = time.Duration(c.EvalDuration)
			stats.Total = time.Duration(c.TotalDuration)
			break
		}
	}
	if err := scanner.Err(); err != nil {
		if ctx.Err() != nil {
			return Message{}, stats, ctx.Err()
		}
		return Message{}, stats, fmt.Errorf("ollama: reading response: %w", err)
	}
	reply.Content = full.String()
	reply.Thinking = thinking.String()
	recordTokens(req.Model, stats)
	return reply, stats, nil
}

// --- model information ---

// ModelInfo is what Ollama knows about a model: its built-in parameter
// defaults (from the Modelfile) and its limits.
type ModelInfo struct {
	Params        map[string]string
	ContextLength int // the most the model supports
	Family        string
	Size          string // e.g. "30.5B"
	Quant         string // e.g. "Q4_K_M"
	Thinking      bool   // a reasoning model: it can think before answering
}

var modelInfoCache sync.Map // model name -> ModelInfo

// ModelInfoFetched is called after new model info arrives, so the TUI can
// redraw headers with the model's defaults.
var ModelInfoFetched = func() {}

func getJSON(ctx context.Context, method, path string, body any, out any) error {
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, OllamaURL()+path, r)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// FetchModelInfo asks Ollama about a model and caches the answer.
func FetchModelInfo(ctx context.Context, model string) (ModelInfo, error) {
	if v, ok := modelInfoCache.Load(model); ok {
		return v.(ModelInfo), nil
	}
	if config.IsBedrock(model) {
		// Bedrock has no Modelfile defaults; show what the budget uses.
		cfg, _ := config.Load()
		p := cfg.Price(strings.TrimPrefix(model, config.BedrockPrefix))
		info := ModelInfo{Family: "bedrock", Quant: fmt.Sprintf("$%.2f/$%.2f per M", p.InputPerM, p.OutputPerM), Params: map[string]string{}}
		modelInfoCache.Store(model, info)
		ModelInfoFetched()
		return info, nil
	}
	var resp struct {
		Parameters string `json:"parameters"`
		Details    struct {
			Family            string `json:"family"`
			ParameterSize     string `json:"parameter_size"`
			QuantizationLevel string `json:"quantization_level"`
		} `json:"details"`
		ModelInfo    map[string]any `json:"model_info"`
		Capabilities []string       `json:"capabilities"`
	}
	if err := getJSON(ctx, http.MethodPost, "/api/show", map[string]any{"model": model}, &resp); err != nil {
		return ModelInfo{}, err
	}
	info := ModelInfo{
		Params: parseModelfileParams(resp.Parameters),
		Family: resp.Details.Family,
		Size:   resp.Details.ParameterSize,
		Quant:  resp.Details.QuantizationLevel,
	}
	for _, c := range resp.Capabilities {
		info.Thinking = info.Thinking || c == "thinking"
	}
	for k, v := range resp.ModelInfo {
		if strings.HasSuffix(k, ".context_length") {
			if f, ok := v.(float64); ok {
				info.ContextLength = int(f)
			}
		}
	}
	modelInfoCache.Store(model, info)
	ModelInfoFetched()
	return info, nil
}

// CachedModelInfo returns model info if it has been fetched already.
func CachedModelInfo(model string) (ModelInfo, bool) {
	v, ok := modelInfoCache.Load(model)
	if !ok {
		return ModelInfo{}, false
	}
	return v.(ModelInfo), true
}

// parseModelfileParams parses Ollama's "parameters" text ("top_k  20\n...").
// Repeated keys such as stop are joined with spaces.
func parseModelfileParams(s string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(s, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		k, v := fields[0], strings.Join(fields[1:], " ")
		if prev, ok := out[k]; ok {
			v = prev + " " + v
		}
		out[k] = v
	}
	return out
}

type installedModel struct {
	Name    string
	Size    int64
	Params  string
	Quant   string
	Loaded  bool
	VRAM    int64
	LoadCtx int
}

// ListModels returns the installed models and which of them are loaded.
func ListModels(ctx context.Context) ([]installedModel, error) {
	var tags struct {
		Models []struct {
			Name    string `json:"name"`
			Size    int64  `json:"size"`
			Details struct {
				ParameterSize     string `json:"parameter_size"`
				QuantizationLevel string `json:"quantization_level"`
			} `json:"details"`
		} `json:"models"`
	}
	if err := getJSON(ctx, http.MethodGet, "/api/tags", nil, &tags); err != nil {
		return nil, err
	}
	var ps struct {
		Models []struct {
			Name          string `json:"name"`
			SizeVRAM      int64  `json:"size_vram"`
			ContextLength int    `json:"context_length"`
		} `json:"models"`
	}
	getJSON(ctx, http.MethodGet, "/api/ps", nil, &ps)
	loaded := map[string]int{}
	for i, m := range ps.Models {
		loaded[m.Name] = i
	}
	var out []installedModel
	for _, m := range tags.Models {
		im := installedModel{Name: m.Name, Size: m.Size, Params: m.Details.ParameterSize, Quant: m.Details.QuantizationLevel}
		if i, ok := loaded[m.Name]; ok {
			im.Loaded, im.VRAM, im.LoadCtx = true, ps.Models[i].SizeVRAM, ps.Models[i].ContextLength
		}
		out = append(out, im)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}
