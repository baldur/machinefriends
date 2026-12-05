package worker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/queue"
)

// Model health: a model that can't be used right now (no access on the
// cloud account, not installed in Ollama, server down) is put on a cooldown
// so the scheduler tries another one instead of burning a task's attempts.

const cooldown = 30 * time.Minute

type healthEntry struct {
	Until  time.Time `json:"until"`
	Reason string    `json:"reason"`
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
		h[spec] = healthEntry{Until: time.Now().Add(cooldown), Reason: reason}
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
		"UnrecognizedClientException", "ExpiredToken", "is not supported"} {
		if strings.Contains(s, k) {
			return true
		}
	}
	return false
}
