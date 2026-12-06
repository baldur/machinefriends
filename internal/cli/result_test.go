package cli

import (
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

func TestRoleSettings(t *testing.T) {
	task := &queue.Task{}
	for _, arg := range []string{"execute.temp=0.9", "evaluate.seed=3", "execute.top_k=20"} {
		if err := parseRoleSetting(task, arg); err != nil {
			t.Fatalf("%s: %v", arg, err)
		}
	}
	if task.Settings["execute"]["temperature"] != 0.9 || task.Settings["execute"]["top_k"] != 20 || task.Settings["evaluate"]["seed"] != 3 {
		t.Errorf("settings = %v", task.Settings)
	}
	for _, bad := range []string{"temp=0.9", "judge.temp=1", "execute.model=x", "execute.temp=hot"} {
		if err := parseRoleSetting(&queue.Task{}, bad); err == nil {
			t.Errorf("%q should be refused", bad)
		}
	}
}

func TestExitCodesAndEnvelope(t *testing.T) {
	testkit.Home(t)
	cases := []struct {
		task queue.Task
		code int
	}{
		{queue.Task{Status: queue.StatusReview, Verdict: queue.VerdictAccepted, Confidence: 0.85}, ExitAccepted},
		{queue.Task{Status: queue.StatusDone, Verdict: queue.VerdictUncertain}, ExitUncertain},
		{queue.Task{Status: queue.StatusFailed, Verdict: queue.VerdictRejected}, ExitRejected},
		{queue.Task{Status: queue.StatusNeedsInput, Note: "which file?"}, ExitNeedsInput},
		{queue.Task{Status: queue.StatusBlocked}, ExitNotDone},
		{queue.Task{Status: queue.StatusQueued}, -1},
	}
	for _, c := range cases {
		task := c.task
		task.Prompt, task.Project = "x", "/tmp"
		if err := queue.Add(&task); err != nil {
			t.Fatal(err)
		}
		if got := exitCode(&task); got != c.code {
			t.Errorf("%s/%s: exit %d, want %d", task.Status, task.Verdict, got, c.code)
		}
		e := envelope(&task)
		if e.ExitCode != c.code || e.State != task.Status || e.Verdict != task.Verdict {
			t.Errorf("envelope = %+v", e)
		}
		if task.Status == queue.StatusNeedsInput && e.Question != "which file?" {
			t.Errorf("the question should be in the envelope: %+v", e)
		}
		if task.Status == queue.StatusQueued && e.Stage != queue.StageUnderstand {
			t.Errorf("an unsettled task shows its stage: %+v", e)
		}
		if c.code < 0 {
			continue
		}
		var exit ExitError
		err := finishWait(task.ID, true, 0)
		if c.code == 0 && err != nil || c.code > 0 && (!errors.As(err, &exit) || exit.Code != c.code) {
			t.Errorf("%s/%s: wait returned %v, want exit %d", task.Status, task.Verdict, err, c.code)
		}
	}
	if !strings.Contains(QueueHelp, "--wait") || !strings.Contains(QueueHelp, "exit codes") {
		t.Error("the help should document waiting and exit codes")
	}
}

func TestParseSchema(t *testing.T) {
	s, err := parseSchema("label=kayak|canoe|none, people=number")
	if err != nil || s["label"] != "kayak|canoe|none" || s["people"] != "number" {
		t.Errorf("got %v %v", s, err)
	}
	if s, err := parseSchema(`{"label": "a|b"}`); err != nil || s["label"] != "a|b" {
		t.Errorf("json: %v %v", s, err)
	}
	for _, bad := range []string{"", "label", "{nope"} {
		if _, err := parseSchema(bad); err == nil {
			t.Errorf("%q should be refused", bad)
		}
	}
}

func TestCopyInputs(t *testing.T) {
	testkit.Home(t)
	dir := t.TempDir()
	os.MkdirAll(dir+"/photos/sub", 0755)
	os.WriteFile(dir+"/photos/a.jpg", []byte("a"), 0644)
	os.WriteFile(dir+"/photos/sub/b.jpg", []byte("b"), 0644)
	os.WriteFile(dir+"/photos/.DS_Store", []byte("x"), 0644)
	os.WriteFile(dir+"/notes.txt", []byte("n"), 0644)
	task := &queue.Task{ID: queue.NewTaskID()}
	n, err := copyInputs(task, []string{dir + "/photos", dir + "/notes.txt"})
	if err != nil || n != 3 {
		t.Fatalf("copied %d: %v", n, err)
	}
	if got := strings.Join(queue.InputFiles(task.ID), " "); got != "notes.txt photos/a.jpg photos/sub/b.jpg" {
		t.Errorf("inputs = %s", got)
	}
}

func TestCalibration(t *testing.T) {
	testkit.Home(t)
	add := func(verdict string, conf float64, judge, decision string) {
		task := &queue.Task{Prompt: "x", Project: "/tmp", Status: queue.StatusDone, Verdict: verdict, Confidence: conf,
			Reviews: []queue.Review{{Model: judge}}}
		queue.Add(task)
		if decision != "" {
			if err := Mark([]string{task.ID, decision}); err != nil {
				t.Fatal(err)
			}
		}
	}
	add(queue.VerdictAccepted, 0.9, "ergo", "good")
	add(queue.VerdictAccepted, 0.9, "ergo", "bad")
	add(queue.VerdictAccepted, 0.6, "devstral", "good")
	add(queue.VerdictRejected, 0.1, "ergo", "bad")
	add(queue.VerdictAccepted, 0.8, "ergo", "")
	out := calibrationText()
	for _, want := range []string{"4 task(s) with a verdict and your decision; 1 more", "0.85-1.00   50% good (1 of 2)",
		"accepted    67% good (2 of 3)", "ergo              67% (2 of 3)", "devstral         100% (1 of 1)"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if err := Mark([]string{"nope", "good"}); err == nil {
		t.Error("unknown task should fail")
	}
}

func TestQueueFilters(t *testing.T) {
	now := time.Now()
	tasks := []*queue.Task{
		{ID: "done-new", Status: queue.StatusDone, Updated: now.Add(-time.Hour)},
		{ID: "done-old", Status: queue.StatusDone, Updated: now.Add(-10 * 24 * time.Hour)},
		{ID: "failed", Status: queue.StatusFailed, Updated: now},
		{ID: "queued", Status: queue.StatusQueued, Updated: now},
	}
	ids := func(ts []*queue.Task) string {
		var out []string
		for _, t := range ts {
			out = append(out, t.ID)
		}
		return strings.Join(out, " ")
	}
	if got := ids(filterTasks(tasks, true, 0, now)); got != "done-new done-old" {
		t.Errorf("--done = %s", got)
	}
	week, err := parseSince("7d")
	if err != nil || week != 7*24*time.Hour {
		t.Fatalf("7d = %v %v", week, err)
	}
	if got := ids(filterTasks(tasks, true, week, now)); got != "done-new" {
		t.Errorf("--done --since 7d = %s", got)
	}
	for _, bad := range []string{"x", "0d", "-1h"} {
		if _, err := parseSince(bad); err == nil {
			t.Errorf("%q should be refused", bad)
		}
	}
}

func TestApplyHandsDataResultsToTheProject(t *testing.T) {
	testkit.Home(t)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, ".machinefriends.json"),
		[]byte(`{"apply": ["sh", "-c", "cp \"$MF_RESULTS\" applied.jsonl && echo \"$MF_VERDICT $MF_CONFIDENCE\" > verdict.txt"]}`), 0644)
	task := &queue.Task{Kind: queue.KindData, Project: dir, Prompt: "label", Status: queue.StatusDone,
		Verdict: queue.VerdictAccepted, Confidence: 0.82}
	queue.Add(task)
	os.MkdirAll(queue.OutDir(task.ID), 0755)
	os.WriteFile(filepath.Join(queue.OutDir(task.ID), "results.jsonl"), []byte(`{"item":"a.txt","label":"x"}`+"\n"), 0644)
	if err := Apply([]string{task.ID}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "applied.jsonl")); !strings.Contains(string(b), `"label":"x"`) {
		t.Errorf("the apply command should get the results: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "verdict.txt")); string(b) != "accepted 0.82\n" {
		t.Errorf("and the verdict: %q", b)
	}
	got, _ := queue.Read(task.ID)
	if got.Applied.IsZero() || got.Decision != "good" {
		t.Errorf("applying is recorded and counts as good: %+v", got)
	}
	if err := Apply([]string{task.ID}); err == nil || !strings.Contains(err.Error(), "already applied") {
		t.Errorf("applying twice should be refused: %v", err)
	}
	// No apply command: say where the results are.
	other := &queue.Task{Kind: queue.KindData, Project: t.TempDir(), Prompt: "label", Status: queue.StatusDone}
	queue.Add(other)
	if err := Apply([]string{other.ID}); err == nil || !strings.Contains(err.Error(), "no \"apply\" command") {
		t.Errorf("err = %v", err)
	}
}

func TestStandingTextShowsGoalsAndShares(t *testing.T) {
	cfg := testkit.Home(t)
	now := time.Now()
	cfg.Standing = []config.StandingOrder{{Name: "gmail", Project: "/x", IntervalMinutes: 30, Enabled: true, Goal: "sort the whole inbox"}}
	tasks := []*queue.Task{
		{Group: "standing:gmail", Source: "standing:gmail", Status: queue.StatusDone, Updated: now.Add(-time.Hour), Result: "submitted 60 emails",
			Backlog: &queue.Backlog{Remaining: 30000, Done: 10000, Unit: "emails"},
			Attempts: []queue.Attempt{{Model: "command", Started: now.Add(-3 * time.Hour), Ended: now.Add(-2 * time.Hour)}}},
		{Project: "/p/app", Status: queue.StatusDone, Updated: now, Attempts: []queue.Attempt{{Model: "command", Started: now.Add(-time.Hour), Ended: now}}},
	}
	got := standingText(cfg, tasks, now)
	for _, want := range []string{"sort the whole inbox: 30000 emails left (25% done)", "submitted 60 emails", "gmail 1h0m0s (50%)", "app 1h0m0s (50%)"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}
