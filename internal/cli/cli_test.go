package cli

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/llm"
	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/testkit"
	"github.com/baldur/machinefriends/internal/tools"
	"github.com/baldur/machinefriends/internal/worker"
)

func TestRunTaskToReviewBranch(t *testing.T) {
	repo := testkit.GitRepo(t)
	got, _ := runQueued(t, &queue.Task{Prompt: "add hello.txt", Project: repo}, "fakemodel",
		llm.Message{Role: "assistant", Content: `{"decision":"accept","confidence":0.9,"reason":"easy","contract":{"goal":"add hello.txt","success":["hello.txt contains hi"]}}`},
		llm.Message{Role: "assistant", Content: `{"agree": true, "reason": "matches"}`},
		llm.Message{Role: "assistant", Content: "<write path=\"hello.txt\">\nhi\n</write>\n<done>\nadded hello.txt\n</done>"},
		llm.Message{Role: "assistant", Content: `{"verdict":"accept","criteria":[{"criterion":"hello.txt contains hi","met":true}],"summary":"adds hello.txt"}`},
	)
	if got.Status != queue.StatusReview || got.Result != "added hello.txt" || got.Branch == "" || got.Verdict != queue.VerdictAccepted {
		t.Fatalf("task = %+v", got)
	}
	if out, _ := tools.RunGit(repo, "show", got.Branch+":hello.txt"); out != "hi\n" {
		t.Errorf("branch content = %q", out)
	}
	if _, err := os.Stat(repo + "/hello.txt"); err == nil {
		t.Error("the person's checkout must not change")
	}
	if wt, _ := tools.RunGit(repo, "worktree", "list"); strings.Count(wt, "\n") != 1 {
		t.Errorf("the task worktree should be removed:\n%s", wt)
	}
	var roles []string
	for _, a := range got.Attempts {
		roles = append(roles, a.Role+":"+a.Outcome)
	}
	if strings.Join(roles, " ") != "understand:understood confirm:confirmed execute:executed evaluate:accepted" || got.Attempts[2].InTok == 0 {
		t.Errorf("attempts = %v", roles)
	}
	if !strings.Contains(describeTask(got), "verdict: accepted") || envelope(got).ExitCode != ExitAccepted {
		t.Error("show and the JSON envelope should carry the verdict")
	}

	// Applying puts the change in the working tree, uncommitted.
	if err := Apply([]string{got.ID}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(repo + "/hello.txt"); string(b) != "hi\n" {
		t.Errorf("apply: hello.txt = %q", b)
	}
}

func TestCancelIsNotOverwritten(t *testing.T) {
	testkit.Home(t)
	task := &queue.Task{Prompt: "x", Project: "/tmp"}
	queue.Add(task)
	stale, _ := queue.Read(task.ID) // the worker read it as queued
	cancelTask(stale)
	w := &worker.Worker{Running: map[string]*worker.RunningTask{}, Used: map[string]bool{}}
	w.SetNote(stale, queue.StatusQueued, "waiting: machine busy")
	if err := w.Start(stale, testkit.Spec("small", 2, false)); !errors.Is(err, worker.ErrSkip) {
		t.Errorf("a cancelled task must not start: %v", err)
	}
	got, _ := queue.Read(task.ID)
	if got.Status != queue.StatusCancelled {
		t.Errorf("status = %s; a stale round must not undo a cancel", got.Status)
	}
	if err := worker.RunTask(task.ID, "small"); err == nil {
		t.Error("run-task must refuse a cancelled task")
	}
}

func TestRetryKeepsTheReviewedCommit(t *testing.T) {
	repo := testkit.GitRepo(t)
	got, _ := runQueued(t, &queue.Task{Prompt: "add a", Project: repo, Assessed: true}, "fakemodel",
		llm.Message{Role: "assistant", Content: "<write path=\"a.txt\">\na\n</write>\n<done>\nadded\n</done>"},
		llm.Message{Role: "assistant", Content: `{"verdict":"accept","summary":"ok"}`},
		// the retry gets stuck: the same reply three times
		llm.Message{Role: "assistant", Content: "<list path=\".\"/>"},
		llm.Message{Role: "assistant", Content: "<list path=\".\"/>"},
		llm.Message{Role: "assistant", Content: "<list path=\".\"/>"},
	)
	if got.Status != queue.StatusReview {
		t.Fatalf("first run: %s", got.Status)
	}
	retryTask(got, false)
	if err := worker.RunTask(got.ID, "fake"); err != nil {
		t.Fatal(err)
	}
	if out, _ := tools.RunGit(repo, "show", got.Branch+":a.txt"); out != "a\n" {
		t.Errorf("a failed re-run must not erase the reviewed commit: %q", out)
	}
}

func TestDiscardRemovesWorktreeAndBranch(t *testing.T) {
	repo := testkit.GitRepo(t)
	got, _ := runQueued(t, &queue.Task{Prompt: "add a", Project: repo, Assessed: true}, "fakemodel",
		llm.Message{Role: "assistant", Content: "<write path=\"a.txt\">\na\n</write>\n<done>\nadded\n</done>"})
	// simulate a worktree left behind by a failed attempt
	worker.PrepareWorktree(got)
	if err := Discard([]string{got.ID}); err != nil {
		t.Fatal(err)
	}
	if out, _ := tools.RunGit(repo, "branch", "--list", got.Branch); strings.TrimSpace(out) != "" {
		t.Errorf("branch %s should be gone", got.Branch)
	}
}

// runQueued adds a task and runs its stages in-process with a fake Ollama
// until it stops moving forward by itself.
func runQueued(t *testing.T, task *queue.Task, model string, replies ...llm.Message) (*queue.Task, *testkit.FakeOllama) {
	t.Helper()
	cfg := testkit.Home(t)
	cfg.Models = []config.ModelSpec{{Name: "fake", Model: model, Strength: 2, Ctx: 8000}, {Name: "fake-big", Model: model + "-big", Strength: 4, Ctx: 8000}}
	config.Save(cfg)
	f := testkit.StartFake(t, model, replies...)
	testkit.UseCapture(t)
	wd, _ := os.Getwd()
	t.Cleanup(func() { os.Chdir(wd) })
	if err := queue.Add(task); err != nil {
		t.Fatal(err)
	}
	advancing := map[string]bool{"understood": true, "confirmed": true, "executed": true, "revise": true}
	for i := 0; i < 12; i++ {
		if err := worker.RunTask(task.ID, "fake"); err != nil {
			t.Fatal(err)
		}
		cur, _ := queue.Read(task.ID)
		if a := cur.LastAttempt(); cur.Status != queue.StatusQueued || a == nil || !advancing[a.Outcome] {
			break
		}
	}
	got, err := queue.Read(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	return got, f
}

func TestListingsShowWhenTasksWereMade(t *testing.T) {
	made := time.Date(time.Now().Year(), 3, 4, 9, 5, 0, 0, time.Local)
	line := TaskLine(&queue.Task{ID: "x", Status: queue.StatusQueued, Title: "sort photos", Created: made, Updated: made})
	if !strings.Contains(line, "Mar  4 09:05") {
		t.Errorf("a task line has its date: %q", line)
	}
	if got := When(made.AddDate(-1, 0, 0)); got != fmt.Sprintf("%d-03-04", made.Year()-1) {
		t.Errorf("older than this year shows the year: %q", got)
	}
	if !strings.Contains(describeTask(&queue.Task{Created: made, Updated: made}), "created Mar  4 09:05") {
		t.Error("show says when it was made")
	}
}
