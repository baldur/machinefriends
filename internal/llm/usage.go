package llm

import (
	"bufio"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/baldur/machinefriends/internal/config"
)

// TokenRecord is one local model call: how much it read and wrote and how
// long that took. With the size of the model's weights it gives an estimate
// of memory traffic: generating a token reads (roughly) every weight once.
type TokenRecord struct {
	At           time.Time `json:"at"`
	Model        string    `json:"model"`
	PromptTokens int       `json:"prompt_tokens"`
	OutputTokens int       `json:"output_tokens"`
	PromptMS     int64     `json:"prompt_ms"`
	EvalMS       int64     `json:"eval_ms"`
	LoadMS       int64     `json:"load_ms,omitempty"`
	WeightsBytes int64     `json:"weights_bytes,omitempty"`
}

// MetricsDir holds the worker's machine samples and the token log, one
// file per day.
func MetricsDir() string { return filepath.Join(config.Home(), "metrics") }

func dayFile(prefix string, t time.Time) string {
	return filepath.Join(MetricsDir(), prefix+t.Format("2006-01-02")+".jsonl")
}

// AppendJSONL adds one JSON line to a daily file; small appends from
// several processes don't interleave.
func AppendJSONL(prefix string, t time.Time, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		return
	}
	os.MkdirAll(MetricsDir(), 0755)
	f, err := os.OpenFile(dayFile(prefix, t), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return
	}
	defer f.Close()
	f.Write(append(data, '\n'))
}

// ReadJSONL calls fn for each line of the daily files covering from..to.
func ReadJSONL(prefix string, from, to time.Time, fn func([]byte)) {
	for d := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, from.Location()); !d.After(to); d = d.AddDate(0, 0, 1) {
		f, err := os.Open(dayFile(prefix, d))
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			fn(sc.Bytes())
		}
		f.Close()
	}
}

func recordTokens(model string, s Stats) {
	if s.Cloud || (s.OutputTokens == 0 && s.PromptTokens == 0) {
		return
	}
	AppendJSONL("tokens-", time.Now(), TokenRecord{
		At: time.Now(), Model: model, PromptTokens: s.PromptTokens, OutputTokens: s.OutputTokens,
		PromptMS: s.PromptTime.Milliseconds(), EvalMS: s.EvalTime.Milliseconds(), LoadMS: s.LoadTime.Milliseconds(),
	})
}

// ReadTokens returns the local model calls between from and to.
func ReadTokens(from, to time.Time) []TokenRecord {
	var out []TokenRecord
	ReadJSONL("tokens-", from, to, func(line []byte) {
		var r TokenRecord
		if json.Unmarshal(line, &r) == nil && !r.At.Before(from) && !r.At.After(to) {
			out = append(out, r)
		}
	})
	return out
}

// WeightSizes is the size of each installed model's weights, from Ollama's
// model list; generating a token reads roughly all of them once.
func WeightSizes() map[string]int64 {
	out := map[string]int64{}
	client := http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(OllamaURL() + "/api/tags")
	if err != nil {
		return out
	}
	defer resp.Body.Close()
	var tags struct {
		Models []struct {
			Name string `json:"name"`
			Size int64  `json:"size"`
		} `json:"models"`
	}
	if json.NewDecoder(resp.Body).Decode(&tags) == nil {
		for _, m := range tags.Models {
			out[m.Name] = m.Size
			if name, ok := strings.CutSuffix(m.Name, ":latest"); ok {
				out[name] = m.Size
			}
		}
	}
	return out
}
