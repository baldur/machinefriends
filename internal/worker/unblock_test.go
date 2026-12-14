package worker

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/baldur/machinefriends/internal/config"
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
	if f, _ := Backoff([]*queue.Task{run(10, queue.StatusDone, 5), run(20, queue.StatusDone, 9)}, nil); f != 1 {
		t.Errorf("progress: no backoff, got %d", f)
	}
	f, why := Backoff([]*queue.Task{run(10, queue.StatusFailed, 5), run(20, queue.StatusFailed, 5), run(30, queue.StatusFailed, 5), run(40, queue.StatusDone, 9)}, nil)
	if f != 8 || why != "3 runs in a row failed" {
		t.Errorf("three failures: %d %q", f, why)
	}
	stuck := []*queue.Task{run(10, queue.StatusDone, 43), run(20, queue.StatusDone, 43), run(30, queue.StatusDone, 50)}
	if f, why := Backoff(stuck, nil); f != 2 || why != "1 runs in a row made no progress" {
		t.Errorf("the same work left as last time: %d %q", f, why)
	}
	said := &queue.Task{Status: queue.StatusDone, NoProgress: true, Created: now}
	if f, _ := Backoff([]*queue.Task{said, run(10, queue.StatusDone, 1)}, nil); f != 2 {
		t.Errorf("a run that reports no progress: %d", f)
	}
	waiting := run(10, queue.StatusDone, 43)
	waiting.Next = "task-1"
	if f, _ := Backoff([]*queue.Task{waiting, run(20, queue.StatusDone, 43)}, nil); f != 1 {
		t.Error("a run waiting for its batch isn't stuck")
	}
	var many []*queue.Task
	for i := 0; i < 10; i++ {
		many = append(many, run(i*10, queue.StatusFailed, 1))
	}
	if got := BackedOff(10, many, nil); got != 320 {
		t.Errorf("10 min doubled at most five times: %v", got)
	}
	if got := BackedOff(30, many, nil); got != 360 {
		t.Errorf("capped at 6 hours: %v", got)
	}
	if got := BackedOff(1440, many, nil); got != 1440 {
		t.Errorf("a daily order isn't made longer than its interval by the cap: %v", got)
	}

	// A chore whose own runs go well while every batch it submits fails.
	waiting2 := run(5, queue.StatusDone, 43)
	waiting2.Next = "b3"
	okRuns := []*queue.Task{waiting2, waiting}
	batch := func(min int, status string) *queue.Task {
		return &queue.Task{Status: status, Created: now.Add(-time.Duration(min) * time.Minute)}
	}
	if f, _ := Backoff(okRuns, []*queue.Task{batch(1, queue.StatusFailed), batch(2, queue.StatusDone)}); f != 1 {
		t.Error("one failed batch may be bad luck")
	}
	failing := []*queue.Task{batch(1, queue.StatusFailed), batch(2, queue.StatusCancelled), batch(3, queue.StatusFailed), batch(4, queue.StatusFailed)}
	if f, why := Backoff(okRuns, failing); f != 8 || why != "3 batches in a row failed" {
		t.Errorf("batches failing in a row back the order off: %d %q", f, why)
	}
}

func TestAChoreWhoseBatchesFailStopsChaining(t *testing.T) {
	cfg := testkit.Home(t)
	cfg.Standing = append(cfg.Standing, config.StandingOrder{Name: "s3", Enabled: true, Command: []string{"true"}, IntervalMinutes: 60, Project: t.TempDir()})
	tick := &queue.Task{Group: "standing:s3", Source: "standing:s3", Kind: queue.KindCommand, Status: queue.StatusDone, Next: "now"}
	queue.Add(tick)
	for i := 0; i < 2; i++ {
		queue.Add(&queue.Task{Source: "standing:s3", Kind: queue.KindData, Status: queue.StatusFailed})
	}
	tasks, _ := queue.List()
	if n := newWorker().enqueueStanding(cfg, tasks); n != 0 {
		t.Error("with its batches failing, the order waits for its (longer) interval instead of chaining")
	}
}

func TestAModelThatKeepsFailingIsBenchedLongerAndReported(t *testing.T) {
	testkit.Home(t)
	now := time.Now()
	e := nextHealth(healthEntry{}, false, "unknown model architecture", now)
	if e.Count != 1 || e.Until.Sub(now) != cooldown {
		t.Errorf("first failure: %+v", e)
	}
	e = nextHealth(e, true, "unknown model architecture", e.Until.Add(time.Minute))
	if e.Count != 2 || e.Until.Sub(e.Since) < 90*time.Minute {
		t.Errorf("failing again right after the cooldown doubles it: %+v", e)
	}
	if fresh := nextHealth(e, true, "x", e.Until.Add(3*time.Hour)); fresh.Count != 1 {
		t.Error("a failure long after the last one starts a new streak")
	}
	for i := 0; i < 20; i++ {
		at := e.Until
		if e = nextHealth(e, true, "x", at); e.Until.Sub(at) > maxCooldown {
			t.Fatalf("benched for at most a day: %v", e.Until.Sub(at))
		}
	}
	if !isUnavailableError(errors.New("llama-server process has terminated: exit status 1: error: Failed to load mmproj model")) {
		t.Error("a model Ollama can't load is unavailable, not a failed attempt")
	}

	markUnavailable("local-vision", "Failed to load")
	if len(BrokenModels(time.Now())) != 0 {
		t.Error("one failure isn't broken")
	}
	h := loadHealth()
	h["local-vision"] = healthEntry{Until: time.Now().Add(time.Hour), Reason: "Failed to load", Since: time.Now().Add(-5 * time.Hour), Count: 4}
	data, _ := json.Marshal(h)
	os.WriteFile(healthPath(), data, 0644)
	broken := BrokenModels(time.Now())
	if len(broken) != 1 || broken[0].Name != "local-vision" {
		t.Fatalf("broken models: %+v", broken)
	}
	items := Inbox(nil, time.Now(), broken...)
	if len(items) != 1 || items[0].Kind != InboxFailing || !strings.Contains(items[0].Detail, "failed 4 times") {
		t.Errorf("a broken model is in the inbox: %+v", items)
	}
}

func TestTheDailySummaryGoesOutOnceADay(t *testing.T) {
	cfg := testkit.Home(t)
	var sent []string
	old := notify
	notify = func(title, msg string) error { sent = append(sent, msg); return nil }
	defer func() { notify = old }()
	now := time.Now()
	at, _ := cfg.SummaryTime(now)
	if summaryDue(cfg, at.Add(-time.Minute)) {
		t.Error("not before its time")
	}
	if !summaryDue(cfg, at.Add(time.Minute)) {
		t.Error("due once its time has passed")
	}
	w := newWorker()
	w.tasks = []*queue.Task{}
	cfg.Worker.SummaryAt = now.Add(-time.Minute).Format("15:04")
	if now.Format("15:04") < cfg.Worker.SummaryAt { // just after midnight
		t.Skip("too close to midnight")
	}
	w.dailySummary(cfg)
	w.dailySummary(cfg)
	if len(sent) != 1 {
		t.Errorf("one notification a day, got %d", len(sent))
	}
	cfg.Worker.SummaryAt = "off"
	if _, on := cfg.SummaryTime(now); on {
		t.Error("off turns it off")
	}
}
