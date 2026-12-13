package worker

import (
	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/queue"
)

// MaxStrengthFor is the strength of the strongest model this task may run
// on: no cloud models for a local-only task, no image-only models for work
// without images. Escalation stops here; past it, a rejection is final and
// a task that needs more is a dead end, not something to wait for.
func MaxStrengthFor(cfg config.Config, t *queue.Task) int {
	cloudOK := queue.CloudAllowed(t, cfg)
	n := 0
	for _, m := range cfg.Models {
		if m.Cloud() && !cloudOK {
			continue
		}
		if m.VisionOnly && t.Kind != queue.KindData {
			continue
		}
		n = max(n, m.Strength)
	}
	return n
}
