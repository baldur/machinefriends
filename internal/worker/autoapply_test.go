package worker

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/testkit"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s", args, out)
	}
	return strings.TrimSpace(string(out))
}

// changeOnBranch makes a task branch that edits main.go, as a finished
// code task leaves it, and returns an accepted task waiting for review.
func changeOnBranch(t *testing.T, dir, name, file, content string) *queue.Task {
	t.Helper()
	base := git(t, dir, "rev-parse", "HEAD")
	git(t, dir, "checkout", "-q", "-b", name)
	os.MkdirAll(filepath.Dir(filepath.Join(dir, file)), 0755)
	os.WriteFile(filepath.Join(dir, file), []byte(content), 0644)
	git(t, dir, "add", file)
	git(t, dir, "commit", "-qm", "task work")
	git(t, dir, "checkout", "-q", "-")
	task := &queue.Task{Kind: queue.KindAgent, Title: "Tidy main", Project: dir, Status: queue.StatusReview,
		Branch: name, Base: base, Verdict: queue.VerdictAccepted, Confidence: 0.85, Checks: "passed"}
	queue.Add(task)
	return task
}

func autoApplyOnce(w *Worker) {
	w.autoTried = nil
	tasks, _ := queue.List()
	w.autoApply(tasks)
}

func TestAutoApplyCommitsAnAcceptedChangeAndRevertUndoesIt(t *testing.T) {
	testkit.Home(t)
	dir := testkit.GitRepo(t)
	os.WriteFile(filepath.Join(dir, ".machinefriends.json"), []byte(`{"test": "true", "auto_apply": {}}`), 0644)
	task := changeOnBranch(t, dir, "mf/a", "main.go", "package main\n\nfunc main() { println(1) }\n")
	autoApplyOnce(newWorker())

	got, _ := queue.Read(task.ID)
	if got.Status != queue.StatusDone || got.AppliedCommit == "" || got.Applied.IsZero() {
		t.Fatalf("the change should be committed: %+v", got)
	}
	if head := git(t, dir, "rev-parse", "HEAD"); head != got.AppliedCommit {
		t.Errorf("the commit is on the checked-out branch: %s vs %s", head, got.AppliedCommit)
	}
	if msg := git(t, dir, "log", "-1", "--format=%B"); !strings.Contains(msg, "Tidy main") || !strings.Contains(msg, "machinefriends revert "+task.ID) {
		t.Errorf("the commit says what it is and how to undo it: %q", msg)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "main.go")); !strings.Contains(string(b), "println(1)") {
		t.Errorf("main.go should have the change: %s", b)
	}
	if st := git(t, dir, "status", "--porcelain", "--untracked-files=no"); st != "" {
		t.Errorf("nothing is left uncommitted: %q", st)
	}
	if got.Decision != "" {
		t.Error("auto-apply isn't the person's vote for the result")
	}

	sha, err := RevertApplied(got)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "main.go")); strings.Contains(string(b), "println(1)") {
		t.Errorf("revert should undo the change: %s", b)
	}
	if sha == got.AppliedCommit || git(t, dir, "rev-parse", "HEAD") != sha {
		t.Error("revert makes a new commit")
	}
}

func TestAutoApplyWaitsWhenItShould(t *testing.T) {
	testkit.Home(t)
	dir := testkit.GitRepo(t)
	w := newWorker()
	note := func(task *queue.Task) string { got, _ := queue.Read(task.ID); return got.Status + ": " + got.Note }

	// No auto_apply in the project: left alone.
	plain := changeOnBranch(t, dir, "mf/plain", "a.txt", "a\n")
	autoApplyOnce(w)
	if n := note(plain); n != "review: " {
		t.Errorf("without auto_apply nothing changes: %q", n)
	}
	queue.Update(plain.ID, func(t *queue.Task) error { t.Status = queue.StatusCancelled; return nil })

	os.WriteFile(filepath.Join(dir, ".machinefriends.json"), []byte(`{"test": "true", "auto_apply": {"min_confidence": 0.9, "branch": "main"}}`), 0644)
	git(t, dir, "branch", "-M", "main")
	low := changeOnBranch(t, dir, "mf/low", "b.txt", "b\n")
	unchecked := changeOnBranch(t, dir, "mf/unchecked", "c.txt", "c\n")
	queue.Update(low.ID, func(t *queue.Task) error { t.Confidence = 0.85; return nil })
	queue.Update(unchecked.ID, func(t *queue.Task) error { t.Confidence, t.Checks = 0.95, "none"; return nil })
	settings := changeOnBranch(t, dir, "mf/settings", "web/.machinefriends.json", `{"auto_apply": {"min_confidence": 0.1}}`)
	queue.Update(settings.ID, func(t *queue.Task) error { t.Confidence = 0.95; return nil })
	autoApplyOnce(w)
	if n := note(low); !strings.Contains(n, "review: waiting for you: confidence 0.85 is below the project's 0.90") {
		t.Errorf("low confidence waits for you: %q", n)
	}
	if n := note(unchecked); !strings.Contains(n, "review: waiting for you: the project's checks didn't run") {
		t.Errorf("no checks, no auto-apply: %q", n)
	}
	if n := note(settings); !strings.Contains(n, "review: waiting for you: the change edits .machinefriends.json") {
		t.Errorf("a change to the project's own settings waits for you: %q", n)
	}
	for _, task := range []*queue.Task{low, unchecked, settings} {
		queue.Update(task.ID, func(t *queue.Task) error { t.Status = queue.StatusCancelled; return nil })
	}

	// Uncommitted work: wait, then apply once it is committed.
	good := changeOnBranch(t, dir, "mf/good", "d.txt", "d\n")
	queue.Update(good.ID, func(t *queue.Task) error { t.Confidence = 0.95; return nil })
	os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\n// mine\nfunc main() {}\n"), 0644)
	autoApplyOnce(w)
	if n := note(good); !strings.Contains(n, "review: auto-apply waits: the project has uncommitted changes; tries again") {
		t.Errorf("your uncommitted work comes first: %q", n)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "main.go")); !strings.Contains(string(b), "// mine") {
		t.Error("your uncommitted work is untouched")
	}
	git(t, dir, "commit", "-qam", "my work")

	// Another branch checked out: wait.
	git(t, dir, "checkout", "-q", "-b", "feature")
	autoApplyOnce(w)
	if n := note(good); !strings.Contains(n, "feature is checked out, and auto-apply is for main") {
		t.Errorf("only on the project's branch: %q", n)
	}
	git(t, dir, "checkout", "-q", "main")

	w.autoTried = map[string]time.Time{good.ID: time.Now()}
	tasks, _ := queue.List()
	w.autoApply(tasks)
	if n := note(good); !strings.HasPrefix(n, "review:") {
		t.Errorf("a task just looked at waits a minute: %q", n)
	}
	autoApplyOnce(w)
	if n := note(good); !strings.HasPrefix(n, "done: applied as commit") {
		t.Errorf("committed once the way is clear: %q", n)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "d.txt")); err != nil || string(b) != "d\n" {
		t.Errorf("d.txt should be there: %q %v", b, err)
	}
}

func TestInboxListsWhatNeedsYou(t *testing.T) {
	now := time.Now()
	ago := func(m int) time.Time { return now.Add(-time.Duration(m) * time.Minute) }
	tasks := []*queue.Task{
		{ID: "q", Title: "label photos", Status: queue.StatusNeedsInput, Note: "keep logos?", Updated: ago(60)},
		{ID: "r", Title: "refactor", Kind: queue.KindAgent, Status: queue.StatusReview, Verdict: "accepted", Confidence: 0.7,
			Note: "waiting for you: confidence 0.70 is below the project's 0.80", Updated: ago(30)},
		{ID: "part", Status: queue.StatusReview, Parent: "r"},
		{ID: "b", Title: "summaries", Status: queue.StatusBlocked, Note: "needs strength 4", Updated: ago(20)},
		{ID: "dep", Status: queue.StatusBlocked, Note: "the task it builds on failed"},
		{ID: "g1", Source: "standing:gmail", Status: queue.StatusFailed, Note: "exit status 1", Updated: ago(10)},
		{ID: "g2", Source: "standing:gmail", Status: queue.StatusFailed, Note: "exit status 1", Updated: ago(50)},
		{ID: "g3", Source: "standing:gmail", Status: queue.StatusDone, Updated: ago(90)},
		{ID: "g4", Source: "standing:gmail", Status: queue.StatusQueued, Note: "waiting: you're using the computer", Updated: ago(1)},
		{ID: "s1", Source: "standing:s3", Status: queue.StatusFailed, Updated: ago(50)},
		{ID: "s2", Source: "standing:s3", Status: queue.StatusDone, Updated: ago(10)},
		{ID: "once", Title: "one-off", Status: queue.StatusFailed, Note: "setup failed", Updated: ago(40)},
		{ID: "old", Title: "old one-off", Status: queue.StatusFailed, Updated: now.Add(-100 * time.Hour)},
		{ID: "l", Kind: queue.KindLease, Source: "braingym", Status: queue.StatusFailed, Updated: ago(5)},
		{ID: "a", Title: "tidy", Status: queue.StatusDone, AppliedCommit: "abcdef123", Applied: ago(15), Updated: ago(15)},
		{ID: "rv", Status: queue.StatusDone, AppliedCommit: "abc", Reverted: "def", Applied: ago(15)},
	}
	var got []string
	for _, it := range Inbox(tasks, now) {
		got = append(got, it.Kind+":"+it.ID)
	}
	want := "question:q review:r blocked:b failing:g1 failing:once applied:a"
	if strings.Join(got, " ") != want {
		t.Errorf("inbox:\n got  %s\n want %s", strings.Join(got, " "), want)
	}
	for _, it := range Inbox(tasks, now) {
		if it.ID == "g1" && (it.Count != 2 || !strings.Contains(it.Detail, "failed 2 times in a row") ||
			!strings.Contains(it.Detail, "the next run is queued (waiting: you're using the computer)")) {
			t.Errorf("failures in a row are counted: %+v", it)
		}
		if it.Kind == InboxApplied && it.Waiting() {
			t.Error("applied changes don't wait for you")
		}
	}
}

func TestEachNewInboxItemIsAnnouncedOnce(t *testing.T) {
	iw := &inboxWatch{}
	q := InboxItem{Kind: InboxQuestion, Title: "label photos", Key: "question:q"}
	r := InboxItem{Kind: InboxReview, Title: "refactor", Key: "review:r"}
	a := InboxItem{Kind: InboxApplied, Title: "tidy", Key: "applied:a"}
	if fresh := iw.newItems([]InboxItem{q}); len(fresh) != 0 {
		t.Error("what was there when the worker started was announced before")
	}
	fresh := iw.newItems([]InboxItem{q, r, a})
	if len(fresh) != 2 {
		t.Fatalf("two new items: %+v", fresh)
	}
	if text := NotificationText(fresh); text != "to review: refactor. applied: tidy. See machinefriends inbox." {
		t.Errorf("text = %q", text)
	}
	if fresh := iw.newItems([]InboxItem{q, r, a}); len(fresh) != 0 {
		t.Error("nothing new, no notification")
	}
	if text := NotificationText([]InboxItem{q, r}); !strings.HasPrefix(text, "2 things need you: question: label photos; to review: refactor") {
		t.Errorf("text = %q", text)
	}

	var told []string
	real := notify
	notify = func(title, msg string) error { told = append(told, msg); return nil }
	defer func() { notify = real }()
	w := newWorker()
	w.tasks = []*queue.Task{}
	w.tellInbox(false)
	w.tasks = []*queue.Task{{ID: "q", Title: "label photos", Status: queue.StatusNeedsInput}}
	w.tellInbox(true)
	if len(told) != 0 {
		t.Error("no notifications when they're turned off")
	}
	w.tasks = append(w.tasks, &queue.Task{ID: "b", Title: "summaries", Status: queue.StatusBlocked})
	w.tellInbox(false)
	if len(told) != 1 || told[0] != "blocked: summaries. See machinefriends inbox." {
		t.Errorf("one notification for the new item: %q", told)
	}
}
