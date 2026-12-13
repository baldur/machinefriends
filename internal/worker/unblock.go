package worker

import (
	"fmt"
	"strings"
	"time"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/queue"
)

// Nothing should wait for the person longer than it has to. Past a
// deadline, the worker settles tasks that are waiting on an answer or stuck:
//
//   - a task that may assume (a data task, chore work) and is still waiting
//     on a question goes ahead with a cautious assumption at once; a code
//     task whose project sets "question_hours", once it has waited that long;
//   - a task queued by a standing order (a chore) that has waited for an
//     answer, or been blocked, longer than worker.unblock_hours (6 by
//     default) is cancelled, so the order carries on: its next tick sees
//     the batch cancelled and moves on.
//
// One-off tasks without a deadline keep waiting, in the inbox.

// UnblockedPrefix starts the note of a task cancelled so its source could
// carry on.
const UnblockedPrefix = "cancelled so "

func (w *Worker) unblock(cfg config.Config, tasks []*queue.Task, now time.Time) {
	after := cfg.UnblockAfter()
	for _, t := range tasks {
		if t.Status != queue.StatusNeedsInput && t.Status != queue.StatusBlocked {
			continue
		}
		waited := now.Sub(t.Updated)
		if t.Status == queue.StatusNeedsInput && len(t.Assumptions) < 2 {
			// A task that may assume shouldn't be waiting at all (it asked
			// before it could assume, e.g. under an older worker): at once.
			// A code task: once the project's question_hours have passed.
			h := queue.LoadProjectConfig(t.Project).QuestionHours
			if t.MayAssume() || t.Kind == queue.KindAgent && h > 0 && waited >= time.Duration(h*float64(time.Hour)) {
				queue.Update(t.ID, func(t *queue.Task) error {
					if t.Status != queue.StatusNeedsInput {
						return ErrSkip
					}
					assume(t, t.Note)
					if t.Contract != nil && t.CurrentStage() == queue.StageConfirm {
						t.Stage = queue.StageExecute // the models disagreed: go with the contract as written
					}
					return nil
				})
				w.logf("task %s went ahead without an answer after %s", t.ID, dur(waited))
				continue
			}
		}
		if after > 0 && strings.HasPrefix(t.Source, "standing:") && waited >= after {
			why := "waited " + dur(waited) + " for an answer"
			if t.Status == queue.StatusBlocked {
				why = "was blocked for " + dur(waited)
			}
			note := fmt.Sprintf("%s%s can carry on: it %s (%s)", UnblockedPrefix, strings.TrimPrefix(t.Source, "standing:"), why, t.Note)
			queue.Update(t.ID, func(t *queue.Task) error {
				if t.Status != queue.StatusNeedsInput && t.Status != queue.StatusBlocked {
					return ErrSkip
				}
				t.Status, t.Note = queue.StatusCancelled, note
				return nil
			})
			RemoveWorktree(t)
			w.logf("task %s %s", t.ID, note)
		}
	}
}

// dur is a short duration: "45m", "6h", "3d".
func dur(d time.Duration) string {
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}
