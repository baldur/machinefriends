package cli

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/testkit"
	"github.com/baldur/machinefriends/internal/ui"
	"github.com/baldur/machinefriends/internal/worker"
)

func TestRoleSettings(t *testing.T) {
	task := &queue.Task{}
	for _, arg := range []string{"execute.temp=0.9", "evaluate.seed=3", "execute.top_k=20", "understand.think=low"} {
		if err := parseRoleSetting(task, arg); err != nil {
			t.Fatalf("%s: %v", arg, err)
		}
	}
	if task.Settings["execute"]["temperature"] != 0.9 || task.Settings["execute"]["top_k"] != 20 || task.Settings["evaluate"]["seed"] != 3 ||
		task.Settings["understand"]["think"] != "low" {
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
	s, err := parseSchema("label=cat|dog|none, people=number")
	if err != nil || s["label"] != "cat|dog|none" || s["people"] != "number" {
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
	ids := func(text string) string {
		var out []string
		for _, id := range []string{"done-new", "done-old", "failed", "queued"} {
			if strings.Contains(text, id) {
				out = append(out, id)
			}
		}
		return strings.Join(out, " ")
	}
	if got := ids(QueueText(tasks, QueueView{All: true, Done: true, Width: 120}, now)); got != "done-new done-old" {
		t.Errorf("--done = %s", got)
	}
	if got := ids(QueueText(tasks, QueueView{Width: 120}, now)); got != "done-new failed queued" {
		t.Errorf("by default, the last day's finished tasks = %s", got)
	}
	week, err := parseSince("7d")
	if err != nil || week != 7*24*time.Hour {
		t.Fatalf("7d = %v %v", week, err)
	}
	if got := ids(QueueText(tasks, QueueView{All: true, Done: true, Since: week, Width: 120}, now)); got != "done-new" {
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
	cfg.Standing = []config.StandingOrder{{Name: "photos", Project: "/x", IntervalMinutes: 30, Enabled: true, Goal: "label every photo"}}
	tasks := []*queue.Task{
		{Group: "standing:photos", Source: "standing:photos", Status: queue.StatusDone, Updated: now.Add(-time.Hour), Result: "submitted 60 photos",
			Backlog:  &queue.Backlog{Remaining: 30000, Done: 10000, Unit: "photos"},
			Attempts: []queue.Attempt{{Model: "command", Started: now.Add(-3 * time.Hour), Ended: now.Add(-2 * time.Hour)}}},
		{Project: "/p/app", Status: queue.StatusDone, Updated: now, Attempts: []queue.Attempt{{Model: "command", Started: now.Add(-time.Hour), Ended: now}}},
	}
	got := ui.StripANSI(standingText(cfg, tasks, now, 160))
	for _, want := range []string{"Standing orders  1", "✓ photos", "every 30 min", "25%  30,000 photos left", "machine 1h in 24 h (50%)", "submitted 60 photos",
		"Other work  1", "app", "1h 50%"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

// The S3 chore of Dec 2026: its ticks went fine for five days while every
// batch they submitted failed (a model Ollama no longer loaded), and the
// status said ✓ 24%. Status, the inbox and the summary must all say so.
func TestAChoreThatGetsNowhereLooksLikeIt(t *testing.T) {
	cfg := testkit.Home(t)
	now := time.Now()
	cfg.Standing = []config.StandingOrder{{Name: "s3", Project: "/x", IntervalMinutes: 60, Enabled: true},
		{Name: "mail", Project: "/y", IntervalMinutes: 30, Enabled: true}}
	var tasks []*queue.Task
	for i := 0; i < 50; i++ { // a tick and its failed batch every couple of hours, for four days
		at := now.Add(-time.Duration(i*2) * time.Hour)
		tasks = append(tasks,
			&queue.Task{ID: fmt.Sprintf("tick-%d", i), Group: "standing:s3", Source: "standing:s3", Status: queue.StatusDone, Created: at, Updated: at,
				Result: "batch did not work (failed); it will be tried again", Next: fmt.Sprintf("b-%d", i),
				Backlog: &queue.Backlog{Remaining: 14713, Done: 4700, Unit: "items"}},
			&queue.Task{ID: fmt.Sprintf("b-%d", i), Source: "standing:s3", Kind: queue.KindData, Status: queue.StatusFailed, Created: at, Updated: at,
				Note: "ollama: Failed to load mmproj model"})
	}
	tasks = append(tasks,
		&queue.Task{Group: "standing:mail", Source: "standing:mail", Status: queue.StatusDone, Created: now.Add(-30 * time.Hour), Updated: now.Add(-30 * time.Hour),
			Backlog: &queue.Backlog{Remaining: 23000, Done: 18000, Unit: "emails"}},
		&queue.Task{Group: "standing:mail", Source: "standing:mail", Status: queue.StatusDone, Created: now.Add(-time.Hour), Updated: now.Add(-time.Hour),
			Backlog: &queue.Backlog{Remaining: 21800, Done: 19200, Unit: "emails"}},
		&queue.Task{Source: "standing:mail", Kind: queue.KindData, Status: queue.StatusDone, Created: now.Add(-time.Hour), Updated: now.Add(-time.Hour)})

	got := ui.StripANSI(standingText(cfg, tasks, now, 220))
	for _, want := range []string{"✗ s3", "24 h: 0 batches done, 13 failed", "no change since", "batches in a row failed; waiting longer", "60 min → 6h"} {
		if !strings.Contains(got, want) {
			t.Errorf("status: missing %q in:\n%s", want, got)
		}
	}

	items := worker.Inbox(tasks, now)
	found := false
	for _, it := range items {
		if it.Kind == worker.InboxFailing && it.Title == "s3 batches" && it.Count == 50 {
			found = true
		}
	}
	if !found {
		t.Errorf("inbox: the failing batches are listed although the ticks went fine: %+v", items)
	}

	sum := worker.DaySummary(cfg, tasks, now, nil)
	note := sum.Notification()
	for _, want := range []string{"s3: nothing done, 13 batches failed", "mail: 1,200 emails done (now 46%)", "machinefriends summary"} {
		if !strings.Contains(note, want) {
			t.Errorf("summary: missing %q in %q", want, note)
		}
	}
	if strings.Index(note, "s3:") > strings.Index(note, "mail:") {
		t.Error("what's wrong comes first")
	}
	text := ui.StripANSI(SummaryText(sum))
	if !strings.Contains(text, "✗ s3: nothing done, 13 batches failed; 14,713 items left") || !strings.Contains(text, "✓ mail") {
		t.Errorf("summary text:\n%s", text)
	}
}

func TestChoresDescribeThemselves(t *testing.T) {
	testkit.Home(t)
	dir := t.TempDir()
	manifest := `{"cloud": "never", "chore": {"name": "photo-labels", "command": ["python3", "chore.py", "tick"],
		"interval_minutes": 45, "priority": -5, "goal": "label every photo"}}`
	os.WriteFile(filepath.Join(dir, ".machinefriends.json"), []byte(manifest), 0644)
	if err := Chore([]string{"add", dir}); err != nil {
		t.Fatal(err)
	}
	if err := Chore([]string{"add", dir}); err == nil {
		t.Error("the same chore twice")
	}
	cfg, _ := config.Load()
	if len(cfg.Standing) != 1 || cfg.Standing[0].Chore == "" || len(cfg.Standing[0].Command) != 0 {
		t.Fatalf("config keeps only the path: %+v", cfg.Standing)
	}
	o := cfg.Orders()[0]
	if o.Name != "photo-labels" || o.Project != cfg.Standing[0].Chore || o.IntervalMinutes != 45 || o.Priority != -5 ||
		o.Goal != "label every photo" || !o.Enabled || strings.Join(o.Command, " ") != "python3 chore.py tick" {
		t.Errorf("the manifest fills in the order: %+v", o)
	}
	cfg.Standing[0].Priority = -1 // the config overrides the manifest
	if cfg.Orders()[0].Priority != -1 {
		t.Error("config wins over the manifest")
	}
	if err := Chore([]string{"off", "photo-labels"}); err != nil {
		t.Fatal(err)
	}
	cfg, _ = config.Load()
	if cfg.Orders()[0].Enabled {
		t.Error("off turns it off")
	}
	os.Remove(filepath.Join(dir, ".machinefriends.json"))
	if o := cfg.Orders()[0]; o.Enabled || !strings.Contains(o.Problem, ".machinefriends.json") {
		t.Errorf("a chore that can't be read is off, with the reason: %+v", o)
	}
	if err := Chore([]string{"add", t.TempDir()}); err == nil || !strings.Contains(err.Error(), "no ") {
		t.Errorf("a folder without a manifest isn't a chore: %v", err)
	}
	if err := Chore([]string{"remove", "photo-labels"}); err != nil {
		t.Fatal(err)
	}
	if cfg, _ = config.Load(); len(cfg.Standing) != 0 {
		t.Error("remove takes it out of the config")
	}
}

func TestLaunchAgentRunsTheInstalledWorker(t *testing.T) {
	p := launchAgent("/opt/tools/bin/machinefriends", "/Users/someone", "/Users/someone/.machinefriends")
	for _, want := range []string{"<string>/opt/tools/bin/machinefriends</string>\n\t\t<string>worker</string>",
		"/opt/tools/bin:/opt/homebrew/bin", "<key>KeepAlive</key>\n\t<true/>", "/Users/someone/.machinefriends/worker.out.log",
		"<string>com.machinefriends.worker</string>"} {
		if !strings.Contains(p, want) {
			t.Errorf("missing %q in\n%s", want, p)
		}
	}
	f := filepath.Join(t.TempDir(), "a.plist")
	os.WriteFile(f, []byte(p), 0644)
	if out, err := exec.Command("plutil", "-lint", f).CombinedOutput(); err != nil {
		t.Errorf("not a valid plist: %s", out)
	}
}
