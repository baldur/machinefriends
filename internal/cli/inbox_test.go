package cli

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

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
	for _, want := range []string{"Questions  1", "? q1 ", "label photos", "keep the logos?", `→ machinefriends answer q1 "..."`,
		"Applied for you  1 · last 7 days", "✓ a1 ", "machinefriends revert a1"} {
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
