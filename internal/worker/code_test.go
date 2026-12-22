package worker

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/baldur/machinefriends/internal/llm"
	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/testkit"
	"github.com/baldur/machinefriends/internal/tools"
	"github.com/baldur/machinefriends/internal/ui"
)

func TestACodeTurnWorksInItsOwnWorktree(t *testing.T) {
	testkit.Home(t)
	repo := testkit.GitRepo(t)
	testkit.StartFake(t, "coder",
		llm.Message{Role: "assistant", Content: "I'll add it.\n<write path=\"notes.txt\">\nhello\n</write>"},
		llm.Message{Role: "assistant", Content: "Added notes.txt. Anything else?"})
	wd, _ := os.Getwd()
	prev := ui.Current
	t.Cleanup(func() { os.Chdir(wd); ui.Current = prev; tools.Current = nil })

	cs, err := StartCodeSession(repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := RunCodeTurn(CodeTurnSpec{ID: cs.ID, Slot: "main", Model: "coder", NumCtx: 8000, MaxTurns: 5}, "add notes", &out); err != nil {
		t.Fatal(err)
	}
	var events []CodeEvent
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var e CodeEvent
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("every line is an event: %q", line)
		}
		events = append(events, e)
	}
	last := events[len(events)-1]
	if last.Type != "end" || last.Commit == "" || last.Summary != "" {
		t.Fatalf("it ends with the turn's commit: %+v", last)
	}
	if !strings.Contains(out.String(), "Added notes.txt") || !strings.Contains(out.String(), "[write]") {
		t.Error("what it says and does streams back")
	}
	if _, err := os.Stat(filepath.Join(repo, "notes.txt")); err == nil {
		t.Error("your working copy is untouched")
	}
	if got, _ := tools.RunGit(repo, "show", cs.Branch+":notes.txt"); strings.TrimSpace(got) != "hello" {
		t.Errorf("the change is committed on its branch: %q", got)
	}
	var conv []llm.Message
	data, _ := os.ReadFile(CodeConversationPath(cs.ID))
	if json.Unmarshal(data, &conv) != nil || len(conv) < 4 {
		t.Errorf("the conversation is kept for the next turn: %d messages", len(conv))
	}

	if err := EndCodeSession(cs); err != nil {
		t.Fatal(err)
	}
	if _, err := tools.RunGit(repo, "rev-parse", "--verify", "--quiet", cs.Branch); err == nil {
		t.Error("discarding removes the branch")
	}
	if _, err := os.Stat(queue.TaskDir(cs.ID)); err == nil {
		t.Error("and its files")
	}
}

func TestInitSetsAFolderUpForCodeMode(t *testing.T) {
	testkit.Home(t)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "app.py"), []byte("print('hi')\n"), 0644)
	os.WriteFile(filepath.Join(dir, ".env"), []byte("SECRET=1\n"), 0644)
	if !strings.Contains(NotAProject(dir).Error(), "/init") || !strings.Contains(NotAProject(dir).Error(), "sandbox") {
		t.Error("the message says why (the sandbox, a separate copy) and offers /init")
	}
	did, err := InitProject(dir)
	if err != nil || !strings.Contains(did, "2 files") {
		t.Fatalf("init: %q %v", did, err)
	}
	if files, _ := tools.RunGit(dir, "ls-files"); !strings.Contains(files, "app.py") || strings.Contains(files, ".env") {
		t.Errorf("the first version has the code, not the secrets: %q", files)
	}
	if _, err := StartCodeSession(dir, "main"); err != nil {
		t.Errorf("code mode can start now: %v", err)
	}
	if _, err := InitProject(dir); err == nil {
		t.Error("a git project already")
	}
	home, _ := os.UserHomeDir()
	if _, err := InitProject(home); err == nil {
		t.Error("never the whole home folder")
	}
}
