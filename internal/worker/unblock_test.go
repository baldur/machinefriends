package worker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/testkit"
)

func TestStuckTasksAreSettledAfterTheirDeadline(t *testing.T) {
	cfg := testkit.Home(t)
	now := time.Now()
	waits := map[string]time.Duration{} // saving a task stamps it now, so the worker's copies are backdated
	add := func(task *queue.Task, waited time.Duration) *queue.Task {
		queue.Add(task)
		waits[task.ID] = waited
		return task
	}
	// asked twice already, so it may not assume again
	chore := add(&queue.Task{Kind: queue.KindData, Source: "standing:s3", Status: queue.StatusNeedsInput, Note: "keep logos?", Assumptions: []string{"a", "b"}}, 7*time.Hour)
	fresh := add(&queue.Task{Kind: queue.KindData, Source: "standing:s3", Status: queue.StatusNeedsInput, Note: "keep logos?", Assumptions: []string{"a", "b"}}, time.Hour)
	blocked := add(&queue.Task{Kind: queue.KindData, Source: "standing:s3", Status: queue.StatusBlocked, Note: "needs strength 4"}, 8*time.Hour)
	oneOff := add(&queue.Task{Kind: queue.KindData, Status: queue.StatusNeedsInput, Note: "which?"}, time.Minute)
	proj := t.TempDir()
	os.WriteFile(filepath.Join(proj, ".machinefriends.json"), []byte(`{"question_hours": 2}`), 0644)
	code := add(&queue.Task{Kind: queue.KindAgent, Project: proj, Status: queue.StatusNeedsInput, Note: "rename or keep?", Stage: queue.StageUnderstand}, 3*time.Hour)
	patient := add(&queue.Task{Kind: queue.KindAgent, Project: t.TempDir(), Status: queue.StatusNeedsInput, Note: "which API?"}, 30*time.Hour)

	tasks, _ := queue.List()
	for _, task := range tasks {
		task.Updated = now.Add(-waits[task.ID])
	}
	newWorker().unblock(cfg, tasks, now)
	state := func(task *queue.Task) *queue.Task { got, _ := queue.Read(task.ID); return got }

	if got := state(chore); got.Status != queue.StatusCancelled || !strings.HasPrefix(got.Note, "cancelled so s3 can carry on: it waited 7h for an answer") {
		t.Errorf("a chore's question past the deadline is cancelled so the chore moves on: %s %q", got.Status, got.Note)
	}
	if got := state(blocked); got.Status != queue.StatusCancelled || !strings.Contains(got.Note, "was blocked for 8h") {
		t.Errorf("so is a blocked one: %s %q", got.Status, got.Note)
	}
	if got := state(fresh); got.Status != queue.StatusNeedsInput {
		t.Error("before the deadline it waits")
	}
	if got := state(oneOff); got.Status != queue.StatusQueued || len(got.Assumptions) != 1 {
		t.Errorf("a data task still waiting on a question (asked under an older worker) goes ahead at once: %s %v", got.Status, got.Assumptions)
	}
	if got := state(code); got.Status != queue.StatusQueued || len(got.Assumptions) != 1 || got.Assumptions[0] != "rename or keep?" {
		t.Errorf("a code task goes ahead after the project's question_hours: %s %v", got.Status, got.Assumptions)
	}
	if got := state(patient); got.Status != queue.StatusNeedsInput {
		t.Error("without question_hours, a code task waits for the answer")
	}

	items := Inbox(func() []*queue.Task { ts, _ := queue.List(); return ts }(), now)
	decided := 0
	for _, it := range items {
		if it.Kind == InboxDecided {
			decided++
			if it.Waiting() {
				t.Error("decided items don't wait for you")
			}
		}
	}
	if decided != 4 {
		t.Errorf("the two cancelled tasks and the two that went ahead are listed as decided without you: %+v", items)
	}
}

func TestFailingOrStuckOrdersWaitLonger(t *testing.T) {
	now := time.Now()
	run := func(min int, status string, remaining int) *queue.Task {
		return &queue.Task{Status: status, Created: now.Add(-time.Duration(min) * time.Minute), Backlog: &queue.Backlog{Remaining: remaining, Unit: "items"}}
	}
	if f, _ := Backoff([]*queue.Task{run(10, queue.StatusDone, 5), run(20, queue.StatusDone, 9)}); f != 1 {
		t.Errorf("progress: no backoff, got %d", f)
	}
	f, why := Backoff([]*queue.Task{run(10, queue.StatusFailed, 5), run(20, queue.StatusFailed, 5), run(30, queue.StatusFailed, 5), run(40, queue.StatusDone, 9)})
	if f != 8 || why != "3 runs in a row failed" {
		t.Errorf("three failures: %d %q", f, why)
	}
	stuck := []*queue.Task{run(10, queue.StatusDone, 43), run(20, queue.StatusDone, 43), run(30, queue.StatusDone, 50)}
	if f, why := Backoff(stuck); f != 2 || why != "1 runs in a row made no progress" {
		t.Errorf("the same work left as last time: %d %q", f, why)
	}
	said := &queue.Task{Status: queue.StatusDone, NoProgress: true, Created: now}
	if f, _ := Backoff([]*queue.Task{said, run(10, queue.StatusDone, 1)}); f != 2 {
		t.Errorf("a run that reports no progress: %d", f)
	}
	waiting := run(10, queue.StatusDone, 43)
	waiting.Next = "task-1"
	if f, _ := Backoff([]*queue.Task{waiting, run(20, queue.StatusDone, 43)}); f != 1 {
		t.Error("a run waiting for its batch isn't stuck")
	}
	var many []*queue.Task
	for i := 0; i < 10; i++ {
		many = append(many, run(i*10, queue.StatusFailed, 1))
	}
	if got := BackedOff(10, many); got != 320 {
		t.Errorf("10 min doubled at most five times: %v", got)
	}
	if got := BackedOff(30, many); got != 360 {
		t.Errorf("capped at 6 hours: %v", got)
	}
	if got := BackedOff(1440, many); got != 1440 {
		t.Errorf("a daily order isn't made longer than its interval by the cap: %v", got)
	}
}
