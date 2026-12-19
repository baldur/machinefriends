package cli

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/testkit"
	"github.com/baldur/machinefriends/internal/ui"
	"github.com/baldur/machinefriends/internal/worker"
)

func TestInboxText(t *testing.T) {
	if s := InboxText(nil); !strings.Contains(s, "nothing needs you") {
		t.Errorf("empty inbox: %q", s)
	}
	now := time.Now()
	items := worker.Inbox([]*queue.Task{
		{ID: "q1", Title: "label photos", Status: queue.StatusNeedsInput, Note: "keep the logos?", Updated: now},
		{ID: "a1", Title: "tidy", Status: queue.StatusDone, AppliedCommit: "abcdef1234", Applied: now, Project: "/p"},
	}, now)
	s := ui.StripANSI(inboxText(items, 120))
	for _, want := range []string{"Questions  1", "? label photos", "· q1", "keep the logos?", `→ machinefriends answer q1 "..."`,
		"Applied for you  1 · last 7 days", "✓ tidy", "· a1", "machinefriends revert a1"} {
		if !strings.Contains(s, want) {
			t.Errorf("inbox should show %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "nothing needs you") {
		t.Error("a question needs you")
	}
}

func TestRevertUndoesAnAutoAppliedChange(t *testing.T) {
	testkit.Home(t)
	testkit.UseCapture(t)
	dir := testkit.GitRepo(t)
	os.WriteFile(dir+"/main.go", []byte("package main\n\nfunc main() { println(2) }\n"), 0644)
	exec.Command("git", "-C", dir, "commit", "-qam", "applied by MachineFriends").Run()
	sha, _ := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	task := &queue.Task{Kind: queue.KindAgent, Project: dir, Status: queue.StatusDone, AppliedCommit: strings.TrimSpace(string(sha)), Applied: time.Now()}
	queue.Add(task)
	if err := Revert([]string{task.ID}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dir + "/main.go"); strings.Contains(string(b), "println(2)") {
		t.Errorf("the change should be undone: %s", b)
	}
	got, _ := queue.Read(task.ID)
	if got.Reverted == "" || got.Decision != "bad" {
		t.Errorf("revert is recorded and counts against the result: %+v", got)
	}
	if err := Revert([]string{task.ID}); err == nil || !strings.Contains(err.Error(), "already reverted") {
		t.Errorf("reverting twice is refused: %v", err)
	}
	plain := &queue.Task{Kind: queue.KindAgent, Project: dir, Status: queue.StatusDone}
	queue.Add(plain)
	if err := Revert([]string{plain.ID}); err == nil || !strings.Contains(err.Error(), "wasn't applied by MachineFriends") {
		t.Errorf("only auto-applied changes: %v", err)
	}
}

// A task escalated past every model it may use (local-only, the cloud
// stronger) is retried on the strongest it may use instead of staying
// blocked; asking for a stronger one says there is none.
func TestRetryComesBackToTheStrongestModelTheTaskMayUse(t *testing.T) {
	cfg := testkit.Home(t)
	testkit.UseCapture(t)
	cfg.Models = []config.ModelSpec{testkit.Spec("big", 3, false), testkit.Spec("cloud", 4, true)}
	config.Save(cfg)
	task := &queue.Task{Kind: queue.KindData, Prompt: "summarise", Project: t.TempDir(), Cloud: "never", Status: queue.StatusBlocked,
		MinStrength: 4, Assessed: true, Attempts: []queue.Attempt{{Role: queue.StageExecute, Model: "big", Outcome: "executed"}}}
	queue.Add(task)
	if err := Retry([]string{task.ID, "--stronger"}); err == nil || !strings.Contains(err.Error(), "no stronger model") {
		t.Errorf("--stronger: there is none it may use: %v", err)
	}
	if err := Retry([]string{task.ID}); err != nil {
		t.Fatal(err)
	}
	got, _ := queue.Read(task.ID)
	if got.Status != queue.StatusQueued || got.MinStrength != 3 {
		t.Errorf("queued again for the strongest local model: %s needs %d", got.Status, got.MinStrength)
	}
}

// A task that went ahead without asking can be answered afterwards: it runs
// again from the start with the answer.
func TestAnsweringAQuestionItWentAheadWithout(t *testing.T) {
	testkit.Home(t)
	testkit.UseCapture(t)
	task := &queue.Task{Kind: queue.KindData, Prompt: "label photos", Status: queue.StatusDone, Verdict: queue.VerdictAccepted,
		Assumptions: []string{"keep the logos?"}, Result: "24 items"}
	queue.Add(task)
	os.MkdirAll(queue.OutDir(task.ID), 0755)
	os.WriteFile(queue.OutDir(task.ID)+"/results.jsonl", []byte(`{"item":"a.jpg"}`+"\n"), 0644)
	if err := Answer([]string{task.ID, "logos are junk"}); err != nil {
		t.Fatal(err)
	}
	got, _ := queue.Read(task.ID)
	if got.Status != queue.StatusQueued || len(got.Assumptions) != 0 || got.Verdict != "" ||
		!strings.Contains(got.Prompt, "Question: keep the logos?\nAnswer: logos are junk") {
		t.Errorf("queued again with the answer: %+v", got)
	}
	if _, err := os.Stat(queue.OutDir(task.ID) + "/results.jsonl"); err == nil {
		t.Error("the earlier results are cleared, so every item is done again")
	}
	plain := &queue.Task{Kind: queue.KindData, Prompt: "x", Status: queue.StatusDone}
	queue.Add(plain)
	if err := Answer([]string{plain.ID, "y"}); err == nil {
		t.Error("a task with no question can't be answered")
	}
}
