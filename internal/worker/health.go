package worker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/queue"
)

// Model health: a model that can't be used right now (no access on the
// cloud account, not installed in Ollama, server down) is put on a cooldown
// so the scheduler tries another one instead of burning a task's attempts.
// A model that fails again soon after its cooldown ends is benched for
// twice as long each time (up to a day), and shows in the inbox: it is
// broken, not having a bad moment (e.g. Ollama updated and no longer
// loads it).

const (
	cooldown    = 30 * time.Minute
	maxCooldown = 24 * time.Hour
)

type healthEntry struct {
	Until  time.Time `json:"until"`
	Reason string    `json:"reason"`
	Since  time.Time `json:"since,omitzero"` // first failure in this streak
	Count  int       `json:"count,omitzero"` // failures in this streak
}

// nextHealth is a model's entry after it failed again at now.
func nextHealth(e healthEntry, ok bool, reason string, now time.Time) healthEntry {
	if !ok || now.Sub(e.Until) > cooldown || e.Since.IsZero() { // a new streak
		return healthEntry{Until: now.Add(cooldown), Reason: reason, Since: now, Count: 1}
	}
	n := e.Count + 1
	wait := min(cooldown<<min(n-1, 10), maxCooldown)
	return healthEntry{Until: now.Add(wait), Reason: reason, Since: e.Since, Count: n}
}

// BrokenModel is a model that keeps failing.
type BrokenModel struct {
	Name   string
	Reason string
	Since  time.Time
	Count  int
	Until  time.Time
}

// BrokenModels lists the models that failed again after a cooldown, most
// recent streaks last. A model that hasn't failed for a while drops out.
func BrokenModels(now time.Time) []BrokenModel {
	var out []BrokenModel
	for name, e := range loadHealth() {
		if e.Count >= 2 && now.Sub(e.Until) < cooldown {
			out = append(out, BrokenModel{name, e.Reason, e.Since, e.Count, e.Until})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Since.Before(out[j].Since) })
	return out
}

func healthPath() string { return filepath.Join(config.Home(), "health.json") }

func loadHealth() map[string]healthEntry {
	h := map[string]healthEntry{}
	if data, err := os.ReadFile(healthPath()); err == nil {
		json.Unmarshal(data, &h)
	}
	return h
}

// markUnavailable puts a model spec on cooldown.
func markUnavailable(spec, reason string) {
	queue.WithLock(func() error {
		h := loadHealth()
		e, ok := h[spec]
		h[spec] = nextHealth(e, ok, reason, time.Now())
		data, _ := json.MarshalIndent(h, "", "  ")
		return config.WriteFileAtomic(healthPath(), data)
	})
}

// unavailable says whether a model spec is cooling down, and why.
func unavailable(spec string, h map[string]healthEntry) (bool, string) {
	e, ok := h[spec]
	if !ok || time.Now().After(e.Until) {
		return false, ""
	}
	return true, e.Reason
}

// isUnavailableError recognises errors that mean "this model can't be used
// now" rather than "this attempt went wrong".
func isUnavailableError(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	for _, k := range []string{"ResourceNotFoundException", "AccessDeniedException", "use case details",
		"model not found", "try pulling it", "connection refused", "no such host",
		"UnrecognizedClientException", "ExpiredToken", "is not supported",
		// Ollama can't load the model (e.g. an update dropped its architecture)
		"Failed to load", "unknown model architecture", "error loading model", "llama-server process has terminated"} {
		if strings.Contains(s, k) {
			return true
		}
	}
	return false
}
