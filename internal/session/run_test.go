package session

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/baldur/machinefriends/internal/agent"
	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/testkit"
)

// The REPL never edits files: a message to an agent slot becomes a queued
// task pinned to the slot's model, and the model isn't called here.
func TestAgentSlotQueuesInsteadOfEditing(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("MF_HOME", t.TempDir())
	c := testkit.UseCapture(t)
	f := testkit.StartFake(t, "fake")
	exec.Command("git", "init", "-q").Run()
	a := agent.NewAgent("fake", 8000)
	a.Mode = "agent"
	sess := NewSession(a)
	if err := sess.Send(context.Background(), "make hi.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("hi.txt"); err == nil {
		t.Error("the REPL must not change files")
	}
	if len(f.Requests) != 0 {
		t.Errorf("the model should not be called from the REPL, got %d calls", len(f.Requests))
	}
	tasks, _ := queue.List()
	if len(tasks) != 1 || tasks[0].Model != "fake" || tasks[0].Prompt != "make hi.txt" {
		t.Fatalf("want one task pinned to the slot's model: %+v", tasks)
	}
	if !strings.Contains(c.Reply("main"), "queued as task "+tasks[0].ID) {
		t.Errorf("the slot should say where its work went: %q", c.Reply("main"))
	}
	if _, err := os.Stat(config.SessionPath); err != nil {
		t.Error("session should be saved")
	}
}
