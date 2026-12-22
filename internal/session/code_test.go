package session

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/baldur/machinefriends/internal/agent"
	"github.com/baldur/machinefriends/internal/llm"
	"github.com/baldur/machinefriends/internal/testkit"
	"github.com/baldur/machinefriends/internal/tools"
	"github.com/baldur/machinefriends/internal/ui"
	"github.com/baldur/machinefriends/internal/worker"
)

// inProcess runs code turns in this process instead of a child (the test
// binary isn't machinefriends), putting the folder and UI back after.
func inProcess(t *testing.T) {
	orig := runCodeTurn
	runCodeTurn = func(ctx context.Context, spec worker.CodeTurnSpec, msg string, onEvent func(worker.CodeEvent)) error {
		wd, _ := os.Getwd()
		prev := ui.Current
		var out bytes.Buffer
		err := worker.RunCodeTurn(spec, msg, &out)
		os.Chdir(wd)
		ui.Current, tools.Current = prev, nil
		for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
			var e worker.CodeEvent
			if json.Unmarshal([]byte(line), &e) == nil {
				onEvent(e)
			}
		}
		return err
	}
	t.Cleanup(func() { runCodeTurn = orig })
}

func TestCodingWithASlotThenApplyingOrUndoing(t *testing.T) {
	testkit.Home(t)
	repo := testkit.GitRepo(t)
	t.Chdir(repo)
	c := testkit.UseCapture(t)
	testkit.StartFake(t, "coder",
		llm.Message{Role: "assistant", Content: "<write path=\"a.txt\">\none\n</write>"},
		llm.Message{Role: "assistant", Content: "Wrote a.txt."},
		llm.Message{Role: "assistant", Content: "<write path=\"b.txt\">\ntwo\n</write>"},
		llm.Message{Role: "assistant", Content: "Wrote b.txt."})
	inProcess(t)
	a := agent.NewAgent("coder", 8000)
	a.Mode = "code"
	s := NewSession(a)

	if err := s.Send(context.Background(), "write a"); err != nil {
		t.Fatal(err)
	}
	if a.Code == "" || !strings.Contains(c.Reply("main"), "its own worktree") {
		t.Fatalf("the first message starts a session in a worktree:\n%s", c.String())
	}
	if !strings.Contains(c.Reply("main"), "Wrote a.txt") || len(s.Replies("main")) == 0 {
		t.Error("its reply shows and can be copied")
	}
	s.Send(context.Background(), "write b")
	if _, err := os.Stat(filepath.Join(repo, "a.txt")); err == nil {
		t.Fatal("nothing reaches your files before /apply")
	}

	if err := CodeUndo(a); err != nil {
		t.Fatal(err)
	}
	if err := CodeChanges(a); err != nil || !strings.Contains(c.String(), "a.txt") || strings.Contains(c.String(), "b.txt |") {
		t.Errorf("after /undo only a.txt is left to apply:\n%s", c.String())
	}
	if err := CodeApply(a); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "a.txt")); string(got) != "one\n" {
		t.Errorf("/apply copies it into your working tree: %q", got)
	}
	if _, err := os.Stat(filepath.Join(repo, "b.txt")); err == nil {
		t.Error("the undone change isn't applied")
	}
	if log, _ := tools.RunGit(repo, "log", "--oneline", "HEAD"); strings.Count(log, "\n") != 1 {
		t.Error("/apply doesn't commit in your branch")
	}
	if err := CodeUndo(a); err == nil {
		t.Error("an applied change can't be undone there")
	}
	if err := CodeDiscard(a); err != nil || a.Code != "" {
		t.Errorf("discard: %v", err)
	}
}

func TestCopyingACodeSlotsReplyLeavesOutItsToolCalls(t *testing.T) {
	a := agent.NewAgent("coder", 8000)
	a.Mode = "code"
	a.Messages = append(a.Messages, llm.Message{Role: "user", Content: "do it"},
		llm.Message{Role: "assistant", Content: "Writing it now.\n<write path=\"a.txt\">\nx\n</write>"},
		llm.Message{Role: "user", Content: "TOOL RESULTS:\n[write a.txt] ok"},
		llm.Message{Role: "assistant", Content: "<read path=\"a.txt\"/>"})
	s := NewSession(a)
	if r := s.Replies("main"); len(r) != 1 || r[0] != "Writing it now." {
		t.Errorf("only what it said: %q", r)
	}
}
