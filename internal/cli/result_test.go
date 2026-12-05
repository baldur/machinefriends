package cli

import (
	"errors"
	"strings"
	"testing"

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
