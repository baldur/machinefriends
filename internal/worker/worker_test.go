package worker

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/llm"
	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/testkit"
	"github.com/baldur/machinefriends/internal/tools"
)

func TestChooseModel(t *testing.T) {
	cfg := testkit.Home(t)
	cfg.Models = []config.ModelSpec{testkit.Spec("small", 2, false), testkit.Spec("big", 3, false), testkit.Spec("cloud-small", 2, true), testkit.Spec("cloud-strong", 5, true)}
	cfg.Bedrock.Prices = map[string]config.Price{"cloud-small": {InputPerM: 0.1, OutputPerM: 0.5}, "cloud-strong": {InputPerM: 3, OutputPerM: 15}}
	free := MachineState{}
	busy := MachineState{Busy: true, Reasons: []string{"running Final Cut Pro"}}
	task := &queue.Task{Kind: queue.KindAgent, Created: time.Now()}

	pick := func(t *queue.Task, m MachineState, depth int, localFree bool, spent float64) (string, string, string) {
		s, status, note := chooseModel(t, cfg, m, depth, localFree, true, spent)
		if s == nil {
			return "", status, note
		}
		return s.Name, status, note
	}

	if name, _, _ := pick(task, free, 1, true, 0); name != "small" {
		t.Errorf("free machine should use the smallest local model, got %q", name)
	}
	if name, status, note := pick(task, busy, 1, true, 0); name != "" || status != queue.StatusQueued || !strings.Contains(note, "Final Cut Pro") {
		t.Errorf("busy machine with a short queue should wait: %q %q %q", name, status, note)
	}
	if name, _, _ := pick(task, busy, cfg.Overflow.QueueDepth, true, 0); name != "cloud-small" {
		t.Errorf("busy machine with a deep queue should overflow to the cheapest cloud model, got %q", name)
	}
	old := &queue.Task{Kind: queue.KindAgent, Created: time.Now().Add(-2 * time.Hour)}
	if name, _, _ := pick(old, busy, 1, true, 0); name != "cloud-small" {
		t.Errorf("a task that waited too long should overflow, got %q", name)
	}
	if name, _, _ := pick(task, free, 1, false, 0); name != "" {
		t.Errorf("no free local slot and a short queue should wait, got %q", name)
	}
	strong := &queue.Task{Kind: queue.KindAgent, MinStrength: 4, Created: time.Now()}
	if name, _, _ := pick(strong, free, 1, true, 0); name != "cloud-strong" {
		t.Errorf("a task needing strength 4 should go to the strong cloud model, got %q", name)
	}
	if name, _, _ := pick(strong, free, 1, true, 99); name != "" {
		t.Errorf("no cloud once the budget is spent, got %q", name)
	}
	private := &queue.Task{Kind: queue.KindAgent, MinStrength: 4, Cloud: "never", Created: time.Now()}
	if _, status, note := pick(private, free, 1, true, 0); status != queue.StatusBlocked || !strings.Contains(note, "local-only") {
		t.Errorf("local-only task needing a cloud model should be blocked: %q %q", status, note)
	}
	if name, _, _ := pick(&queue.Task{Kind: queue.KindAgent, Cloud: "never", Created: time.Now()}, busy, 10, true, 0); name != "" {
		t.Errorf("local-only tasks never overflow, got %q", name)
	}
	impossible := &queue.Task{Kind: queue.KindAgent, MinStrength: 6, Created: time.Now()}
	if _, status, _ := pick(impossible, free, 1, true, 0); status != queue.StatusBlocked {
		t.Errorf("nothing is strength 6: want blocked, got %q", status)
	}
	pinned := &queue.Task{Kind: queue.KindAgent, Model: "big", Stage: queue.StageExecute, Created: time.Now()}
	if name, _, _ := pick(pinned, free, 1, true, 0); name != "big" {
		t.Errorf("a pinned model should be used, got %q", name)
	}
	pinned.Stage = queue.StageUnderstand
	if name, _, _ := pick(pinned, free, 1, true, 0); name != "small" {
		t.Errorf("a pin is for the execution; understanding uses the usual choice, got %q", name)
	}
	// Checking roles: at least as strong as what they check, and not the same model.
	judge := &queue.Task{Kind: queue.KindAgent, Stage: queue.StageEvaluate, Executor: "small", Created: time.Now()}
	if name, _, _ := pick(judge, free, 1, true, 0); name != "big" {
		t.Errorf("the evaluator should be another local model, got %q", name)
	}
	judge.Executor = "big"
	if name, _, _ := pick(judge, free, 1, true, 0); name != "cloud-strong" {
		t.Errorf("with no other local model strong enough, an independent cloud model judges, got %q", name)
	}
	judge.Cloud = "never"
	if name, _, _ := pick(judge, free, 1, true, 0); name != "big" {
		t.Errorf("a local-only task is judged by the same model rather than not at all, got %q", name)
	}
	confirm := &queue.Task{Kind: queue.KindAgent, Stage: queue.StageConfirm, Understood: "small", Created: time.Now()}
	if name, _, _ := pick(confirm, free, 1, true, 0); name != "big" {
		t.Errorf("the confirmer should not be the model that wrote the contract, got %q", name)
	}
	// A role's preferred model: Ergo judges whenever it can, even on a free Mac.
	cfg.Models = append(cfg.Models, config.ModelSpec{Name: "ergo", Model: "bedrock:global.amazon.ergo-1.0", Strength: 4})
	cfg.Roles["evaluate"] = config.RoleConfig{Prefer: []string{"ergo"}}
	judge = &queue.Task{Kind: queue.KindAgent, Stage: queue.StageEvaluate, Executor: "small", Created: time.Now()}
	if name, _, _ := pick(judge, free, 1, true, 0); name != "ergo" {
		t.Errorf("the preferred evaluator should judge, got %q", name)
	}
	if name, _, _ := pick(judge, free, 1, true, 99); name != "big" {
		t.Errorf("with the budget spent, the usual choice applies, got %q", name)
	}
	judge.Cloud = "never"
	if name, _, _ := pick(judge, free, 1, true, 0); name != "big" {
		t.Errorf("a local-only task never goes to the preferred cloud model, got %q", name)
	}
	ergoWork := &queue.Task{Kind: queue.KindAgent, Stage: queue.StageEvaluate, Executor: "ergo", Created: time.Now()}
	if name, _, _ := pick(ergoWork, free, 1, true, 0); name != "cloud-strong" {
		t.Errorf("Ergo must not judge its own work, got %q", name)
	}
	if name, _, _ := pick(&queue.Task{Kind: queue.KindAgent, Stage: queue.StageExecute, Created: time.Now()}, free, 1, true, 0); name != "small" {
		t.Errorf("the evaluate preference doesn't change who executes, got %q", name)
	}
	cfg.Models = cfg.Models[:len(cfg.Models)-1]
	delete(cfg.Roles, "evaluate")
	disputed := &queue.Task{Kind: queue.KindAgent, Stage: queue.StageUnderstand, UnderstandMin: 3, Created: time.Now()}
	if name, _, _ := pick(disputed, free, 1, true, 0); name != "big" {
		t.Errorf("after a dispute a stronger model writes the contract, got %q", name)
	}
	cmd := &queue.Task{Kind: queue.KindCommand, Created: time.Now()}
	if name, _, _ := pick(cmd, busy, 10, true, 0); name != "" {
		t.Errorf("command tasks only run when the machine is free, got %q", name)
	}
	if name, _, _ := pick(cmd, free, 1, true, 0); name != "command" {
		t.Errorf("command task on a free machine should run, got %q", name)
	}
}

func TestApplyOutcome(t *testing.T) {
	cfg := testkit.Home(t)
	small := testkit.Spec("small", 2, false)
	task := &queue.Task{Status: queue.StatusRunning, Attempts: []queue.Attempt{{}}}
	applyOutcome(task, "escalate", "too hard", small, cfg)
	if task.Status != queue.StatusQueued || task.MinStrength != 3 || !strings.Contains(task.Note, "too hard") {
		t.Errorf("escalate: %+v", task)
	}
	top := testkit.Spec("top", cfg.MaxStrength(), true)
	applyOutcome(task, "stuck", "looped", top, cfg)
	if task.Status != queue.StatusBlocked {
		t.Errorf("escalating past the strongest model should block, got %s", task.Status)
	}
	task = &queue.Task{}
	for i := 0; i < cfg.Worker.MaxAttempts; i++ {
		task.Attempts = append(task.Attempts, queue.Attempt{Outcome: "failed"})
	}
	applyOutcome(task, "failed", "boom", small, cfg)
	if task.Status != queue.StatusFailed {
		t.Errorf("too many attempts should fail, got %s", task.Status)
	}
	task = &queue.Task{Attempts: []queue.Attempt{{}}}
	applyOutcome(task, "failed", "boom", small, cfg)
	if task.Status != queue.StatusQueued {
		t.Errorf("a first failure should retry, got %s", task.Status)
	}
	applyOutcome(task, "paused", "busy", small, cfg)
	if task.Status != queue.StatusQueued || !strings.HasPrefix(task.Note, "paused") {
		t.Errorf("paused: %+v", task)
	}
}

func TestParseUnderstanding(t *testing.T) {
	d := parseUnderstanding("Sure! ```json\n{\"decision\": \"split\", \"confidence\": 0.8, \"reason\": \"big\", \"subtasks\": [\"a\", \"b\"]}\n```", "task")
	if d.Decision != "split" || len(d.Subtasks) != 2 {
		t.Errorf("got %+v", d)
	}
	if d := parseUnderstanding(`{"decision":"accept","confidence":0.2,"reason":"unsure"}`, "task"); d.Decision != "escalate" {
		t.Errorf("a low-confidence accept should escalate, got %+v", d)
	}
	if d := parseUnderstanding("I think I can do it", "the task"); d.Decision != "accept" || d.Contract.Goal != "the task" {
		t.Errorf("unreadable answers fall back to accept with the task as the contract, got %+v", d)
	}
	if d := parseUnderstanding(`<think>{"decision":"escalate"}</think>{"decision":"clarify","question":"which db?"}`, "task"); d.Decision != "clarify" || d.Question != "which db?" {
		t.Errorf("thinking must be ignored, got %+v", d)
	}
	d = parseUnderstanding(`{"decision":"accept","confidence":0.9,"contract":{"goal":"label photos","output":"a CSV","success":["every file labelled"],"needs":["vision"]}}`, "task")
	if d.Contract.Goal != "label photos" || len(d.Contract.Success) != 1 || d.Contract.Needs[0] != "vision" {
		t.Errorf("contract = %+v", d.Contract)
	}
}

func TestUnattendedCommandsRunWithoutAShell(t *testing.T) {
	repo := testkit.GitRepo(t)
	runQueued(t, &queue.Task{Prompt: "list", Project: repo, Assessed: true}, "fakemodel",
		llm.Message{Role: "assistant", Content: "<exec>\nls *.go\n</exec>"},
		llm.Message{Role: "assistant", Content: "<done>\nlisted\n</done>"},
	)
	log, _ := os.ReadFile(queue.TaskLog(mustOnlyTask(t).ID))
	if !strings.Contains(string(log), "*.go: No such file") {
		t.Errorf("globs must not be expanded (no shell):\n%s", log)
	}
}

func mustOnlyTask(t *testing.T) *queue.Task {
	t.Helper()
	tasks, _ := queue.List()
	if len(tasks) != 1 {
		t.Fatalf("want one task, have %d", len(tasks))
	}
	return tasks[0]
}

func TestSampleMachine(t *testing.T) {
	prev := sysOutput
	defer func() { sysOutput = prev }()
	outputs := map[string]string{
		"ps":     "/sbin/launchd\n/Applications/Final Cut Pro.app/Contents/MacOS/Final Cut Pro\n/usr/bin/zsh\n",
		"ioreg":  `    | |   "HIDIdleTime" = 20000000000` + "\n",
		"pmset":  "Now drawing from 'Battery Power'\n",
		"sysctl": "4\n",
	}
	sysOutput = func(name string, args ...string) (string, error) { return outputs[name], nil }
	cfg := config.Default().Busy

	st := SampleMachine(cfg)
	if !st.Busy || len(st.HeavyApps) != 1 || st.HeavyApps[0] != "Final Cut Pro" || !st.OnBattery || st.MemoryPressure != 4 {
		t.Errorf("state = %+v", st)
	}
	if st.IdleSeconds != 20 || st.FreeMemory {
		t.Errorf("idle=%v freeMemory=%v", st.IdleSeconds, st.FreeMemory)
	}
	if len(st.Reasons) != 4 {
		t.Errorf("reasons = %v", st.Reasons)
	}

	outputs = map[string]string{"ps": "/usr/bin/zsh\n", "ioreg": `"HIDIdleTime" = 900000000000`, "pmset": "Now drawing from 'AC Power'", "sysctl": "1"}
	if st := SampleMachine(cfg); st.Busy {
		t.Errorf("an idle, plugged-in machine is free: %+v", st)
	}
	cfg.PauseWhenActive = false
	outputs["ioreg"] = `"HIDIdleTime" = 1000000000`
	if st := SampleMachine(cfg); st.Busy {
		t.Error("activity doesn't count when pause_when_active is off")
	}
}

// runQueued adds a task and runs it in-process with a fake Ollama, stage
// after stage, until it stops moving forward by itself (finished, or an
// outcome such as escalate or paused that the test wants to look at).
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
	advancing := map[string]bool{"understood": true, "confirmed": true, "executed": true, "revise": true, "accepted": true, "clarify": true}
	for i := 0; i < 12; i++ {
		if err := RunTask(task.ID, "fake"); err != nil {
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

func TestRunTaskSplitsIntoAChain(t *testing.T) {
	repo := testkit.GitRepo(t)
	got, _ := runQueued(t, &queue.Task{Prompt: "build everything", Project: repo}, "fakemodel",
		llm.Message{Role: "assistant", Content: `{"decision":"split","confidence":0.7,"reason":"big","subtasks":["part one","part two","part three"]}`},
	)
	if got.Status != queue.StatusSplit || len(got.Children) != 3 {
		t.Fatalf("task = %+v", got)
	}
	second, _ := queue.Read(got.Children[1])
	if second.After != got.Children[0] || second.Parent != got.ID || !strings.Contains(second.Title, "(2/3)") {
		t.Errorf("parts must form a chain: %+v", second)
	}
}

func TestRunTaskEscalatesWhenTheModelSaysSo(t *testing.T) {
	repo := testkit.GitRepo(t)
	got, _ := runQueued(t, &queue.Task{Prompt: "prove P != NP", Project: repo}, "fakemodel",
		llm.Message{Role: "assistant", Content: `{"decision":"accept","confidence":0.8}`},
		llm.Message{Role: "assistant", Content: `{"agree": true}`},
		llm.Message{Role: "assistant", Content: "<list path=\".\"/>"},
		llm.Message{Role: "assistant", Content: "<escalate>\nthis needs a research mathematician\n</escalate>"},
	)
	if got.Status != queue.StatusQueued || got.MinStrength != 3 || !strings.Contains(got.Note, "mathematician") {
		t.Fatalf("task = %+v", got)
	}
	if a := got.LastAttempt(); a.Outcome != "escalate" || a.Role != queue.StageExecute || got.CurrentStage() != queue.StageExecute {
		t.Errorf("an escalation during execution keeps the contract and runs execute again: %+v", a)
	}
}

func TestRunTaskStopsALoopingModel(t *testing.T) {
	repo := testkit.GitRepo(t)
	same := llm.Message{Role: "assistant", Content: "<list path=\".\"/>"}
	got, _ := runQueued(t, &queue.Task{Prompt: "do something", Project: repo, Assessed: true}, "fakemodel",
		same, same, same, same, same)
	if got.Attempts[0].Outcome != "stuck" || got.MinStrength != 3 {
		t.Fatalf("a model repeating itself should be stopped and escalated: %+v", got)
	}
}

func TestUnattendedCommandsAreLimited(t *testing.T) {
	repo := testkit.GitRepo(t)
	got, f := runQueued(t, &queue.Task{Prompt: "clean up", Project: repo, Assessed: true}, "fakemodel",
		llm.Message{Role: "assistant", Content: "<exec>\nrm -rf main.go\n</exec>"},
		llm.Message{Role: "assistant", Content: "<done>\nnothing to do\n</done>"},
	)
	if _, err := os.Stat(repo + "/main.go"); err != nil {
		t.Fatal("main.go must survive")
	}
	reqs := f.RequestsFor("fakemodel")
	if !strings.Contains(fmt.Sprint(reqs[1]["messages"]), "refused: not on the list of commands") {
		t.Errorf("the model should be told the command was refused")
	}
	if got.Status != queue.StatusDone {
		t.Errorf("status = %s", got.Status)
	}
}

func TestChatTask(t *testing.T) {
	got, f := runQueued(t, &queue.Task{Prompt: "what is 2+2?", Project: t.TempDir(), Kind: queue.KindChat,
		Settings: map[string]map[string]any{"evaluate": {"seed": 7}}}, "fakemodel",
		llm.Message{Role: "assistant", Content: `{"decision":"accept","confidence":0.95,"contract":{"goal":"add 2 and 2","output":"a number","success":["the answer is 4"]}}`},
		llm.Message{Role: "assistant", Content: `{"agree": true, "reason": "simple arithmetic"}`},
		llm.Message{Role: "assistant", Content: "4"},
		llm.Message{Role: "assistant", Content: `{"verdict":"accept","criteria":[{"criterion":"the answer is 4","met":true}],"summary":"correct"}`},
	)
	if got.Status != queue.StatusDone || got.Result != "4" || got.Verdict != queue.VerdictAccepted {
		t.Fatalf("task = %+v", got)
	}
	// Each role used its own sampling settings: the config's, then the task's.
	reqs := f.RequestsFor("fakemodel")
	want := []float64{0.2, 0.1, 0.7, 0}
	for i, w := range want {
		if temp := reqs[i]["options"].(map[string]any)["temperature"]; temp != w {
			t.Errorf("call %d (%s): temperature %v, want %v", i, got.Attempts[i].Role, temp, w)
		}
	}
	if seed := reqs[3]["options"].(map[string]any)["seed"]; seed != float64(7) {
		t.Errorf("the task's evaluate setting should apply, got seed %v", seed)
	}
	if !strings.Contains(fmt.Sprint(reqs[2]["messages"]), "the answer is 4") {
		t.Error("the executor should get the contract")
	}
	if got.Confidence < 0.7 || len(got.Evidence) == 0 {
		t.Errorf("an accepted, confirmed result should come with confidence and evidence: %.2f %v", got.Confidence, got.Evidence)
	}
}

func TestPinIsIgnoredWhenTooWeak(t *testing.T) {
	cfg := testkit.Home(t)
	cfg.Models = []config.ModelSpec{testkit.Spec("small", 2, false), testkit.Spec("strong", 4, true)}
	pinned := &queue.Task{Kind: queue.KindAgent, Model: "small", MinStrength: 3, Created: time.Now()}
	s, _, note := chooseModel(pinned, cfg, MachineState{}, 1, true, true, 0)
	if s == nil || s.Name != "strong" {
		t.Errorf("an escalated task must not stay on its weak pinned model: %v %q", s, note)
	}
}

func TestDoneWaitsForFailingChecks(t *testing.T) {
	repo := testkit.GitRepo(t)
	os.WriteFile(repo+"/.machinefriends.json", []byte(`{"test": "go vet ./..."}`), 0644)
	exec.Command("git", "-C", repo, "add", ".").Run()
	exec.Command("git", "-C", repo, "commit", "-qm", "config").Run()
	got, f := runQueued(t, &queue.Task{Prompt: "break it, then fix it", Project: repo, Assessed: true}, "fakemodel",
		llm.Message{Role: "assistant", Content: "<write path=\"bad.go\">\npackage main\n\nfunc broken( {\n</write>\n<done>\nall done\n</done>"},
		llm.Message{Role: "assistant", Content: "<read path=\"bad.go\"/>"},
		llm.Message{Role: "assistant", Content: "<write path=\"bad.go\">\npackage main\n\nfunc fixed() {}\n</write>\n<done>\nfixed\n</done>"},
		llm.Message{Role: "assistant", Content: `{"verdict":"accept","summary":"fixed"}`},
	)
	if got.Status != queue.StatusReview || got.Result != "fixed" || got.Checks != "passed" {
		t.Fatalf("task = %+v", got)
	}
	if n := len(f.RequestsFor("fakemodel")); n != 4 {
		t.Errorf("the first done must be refused while the checks fail: %d model calls (3 work + 1 evaluation)", n)
	}
	if !strings.Contains(strings.Join(got.Evidence, "\n"), "checks passed") {
		t.Errorf("evidence should mention the checks: %v", got.Evidence)
	}
}

func TestStandingOrders(t *testing.T) {
	cfg := testkit.Home(t)
	cfg.Standing = []config.StandingOrder{
		{Name: "nightly", Project: "~/somewhere", Command: []string{"true"}, IntervalMinutes: 60, Priority: -10, Enabled: true},
		{Name: "off", Project: "/tmp", Command: []string{"true"}, Enabled: false},
	}
	w := &Worker{Running: map[string]*RunningTask{}, Used: map[string]bool{}}
	if n := w.enqueueStanding(cfg, nil); n != 1 {
		t.Fatalf("one enabled order is due, queued %d", n)
	}
	tasks, _ := queue.List()
	got := tasks[0]
	home, _ := os.UserHomeDir()
	if got.Kind != queue.KindCommand || got.Group != "standing:nightly" || got.Priority != -10 || got.Project != home+"/somewhere" {
		t.Errorf("task = %+v", got)
	}
	if n := w.enqueueStanding(cfg, tasks); n != 0 {
		t.Error("no second task while the first is unfinished")
	}
	queue.Update(got.ID, func(t *queue.Task) error { t.Status = queue.StatusDone; return nil })
	tasks, _ = queue.List()
	if n := w.enqueueStanding(cfg, tasks); n != 0 {
		t.Error("not again before the interval has passed")
	}
	cfg.Standing[0].IntervalMinutes = 0
	if n := w.enqueueStanding(cfg, tasks); n != 1 {
		t.Error("due again once the interval has passed")
	}
}

func TestCommandTask(t *testing.T) {
	dir := t.TempDir()
	got, _ := runQueued(t, &queue.Task{Kind: queue.KindCommand, Project: dir, Prompt: "write a file",
		Command: []string{"sh", "-c", "echo made > out.txt; echo to the log"}}, "unused")
	if got.Status != queue.StatusDone {
		t.Fatalf("task = %+v", got)
	}
	if b, _ := os.ReadFile(dir + "/out.txt"); string(b) != "made\n" {
		t.Errorf("the command should run in the project folder: %q", b)
	}
	if log, _ := os.ReadFile(queue.TaskLog(got.ID)); !strings.Contains(string(log), "to the log") {
		t.Error("command output belongs in the task log")
	}
	failing, _ := runQueued(t, &queue.Task{Kind: queue.KindCommand, Project: dir, Prompt: "fail", Command: []string{"false"}}, "unused")
	if failing.Status != queue.StatusQueued || failing.Attempts[0].Outcome != "failed" {
		t.Errorf("a failing command is retried: %+v", failing)
	}
}

func TestFinalOutcomeRules(t *testing.T) {
	repo := testkit.GitRepo(t)
	// A cancel that arrives while the attempt runs wins over its outcome.
	got, _ := runQueued(t, &queue.Task{Prompt: "x", Project: repo, Assessed: true, Kind: queue.KindChat}, "fakemodel",
		llm.Message{Role: "assistant", Content: "answer"})
	if got.Status != queue.StatusDone {
		t.Fatalf("baseline: %s", got.Status)
	}
	cfg, _ := config.Load()
	small := testkit.Spec("small", 2, false)
	paused := &queue.Task{Attempts: []queue.Attempt{{Outcome: "paused"}, {Outcome: "paused"}, {Outcome: "budget"}, {Outcome: "unavailable"}, {Outcome: "failed"}}}
	applyOutcome(paused, "failed", "boom", small, cfg)
	if paused.Status != queue.StatusQueued {
		t.Errorf("pauses and budget stops are not failures: %s", paused.Status)
	}
	b := &queue.Task{}
	applyOutcome(b, "budget", "", small, cfg)
	if !b.CloudAfter.After(time.Now()) {
		t.Error("a budget stop keeps the task off the cloud until tomorrow")
	}
	cfg.Models = []config.ModelSpec{testkit.Spec("cloud", 2, true)}
	if s, _, _ := chooseModel(b, cfg, MachineState{}, 9, true, true, 0); s != nil {
		t.Error("no cloud before CloudAfter")
	}
}

func TestChainKeepsWorkPastAnEmptyPart(t *testing.T) {
	repo := testkit.GitRepo(t)
	testkit.Home(t)
	testkit.UseCapture(t)
	wd, _ := os.Getwd()
	t.Cleanup(func() { os.Chdir(wd) })
	// part 1 made a commit on its branch; part 2 made none (status done)
	tools.RunGit(repo, "branch", "mf/p1")
	wt := t.TempDir() + "/wt"
	tools.RunGit(repo, "worktree", "add", wt, "mf/p1")
	os.WriteFile(wt+"/one.txt", []byte("1\n"), 0644)
	tools.RunGit(wt, "add", ".")
	tools.RunGit(wt, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "part 1")
	tools.RunGit(repo, "worktree", "remove", "--force", wt)
	tools.RunGit(repo, "branch", "mf/p2", "mf/p1")
	p2 := &queue.Task{ID: "p2", Prompt: "nothing", Project: repo, Status: queue.StatusDone, Branch: "mf/p2"}
	queue.Add(p2)
	p3 := &queue.Task{ID: "p3", Prompt: "third", Project: repo, After: "p2"}
	queue.Add(p3)
	wt3, err := PrepareWorktree(p3)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wt3 + "/one.txt"); err != nil {
		t.Error("part 3 must start from part 2's branch, which carries part 1's work")
	}
}

func TestTimeoutsCountTowardTheAttemptLimit(t *testing.T) {
	cfg := testkit.Home(t)
	cmd := &queue.Task{Kind: queue.KindCommand}
	for i := 1; i <= cfg.Worker.MaxAttempts; i++ {
		cmd.Attempts = append(cmd.Attempts, queue.Attempt{Outcome: "timeout"})
		applyOutcome(cmd, "timeout", "ran out of time", testkit.Spec("command", 1, false), cfg)
		want := queue.StatusQueued
		if i == cfg.Worker.MaxAttempts {
			want = queue.StatusFailed
		}
		if cmd.Status != want {
			t.Fatalf("command timeout %d: status %s, want %s (%s)", i, cmd.Status, want, cmd.Note)
		}
	}
	if cmd.MinStrength != 0 {
		t.Error("a command has no stronger model to move to")
	}
	// An agent task still moves to a stronger model, until the limit.
	agent := &queue.Task{Kind: queue.KindAgent, Attempts: []queue.Attempt{{Outcome: "timeout"}}}
	applyOutcome(agent, "timeout", "ran out of time", testkit.Spec("small", 2, false), cfg)
	if agent.Status != queue.StatusQueued || agent.MinStrength != 3 {
		t.Errorf("agent timeout: %s %d", agent.Status, agent.MinStrength)
	}
}

func TestStandingOrderAtATimeOfDay(t *testing.T) {
	o := config.StandingOrder{At: "05:00", IntervalMinutes: 1}
	day := func(h, m int) time.Time { return time.Date(2026, 12, 6, h, m, 0, 0, time.Local) }
	if standingDue(o, time.Time{}, time.Time{}, day(4, 59)) {
		t.Error("not before the time")
	}
	if !standingDue(o, time.Time{}, time.Time{}, day(5, 0)) {
		t.Error("due at the time")
	}
	if !standingDue(o, day(1, 0), day(0, 30), day(9, 0)) {
		t.Error("a run before today's time doesn't count")
	}
	if standingDue(o, day(5, 20), day(5, 1), day(23, 0)) {
		t.Error("only once a day")
	}
	if !standingDue(o, day(5, 20), day(5, 1), day(5, 0).Add(24*time.Hour)) {
		t.Error("due again the next day")
	}
}

func TestCommandsReportTheirOwnVerdict(t *testing.T) {
	dir := t.TempDir()
	silent, _ := runQueued(t, &queue.Task{Kind: queue.KindCommand, Project: dir, Prompt: "quiet", Command: []string{"true"}}, "unused")
	if silent.Verdict != queue.VerdictUncertain || silent.Confidence > 0.5 {
		t.Errorf("exiting 0 alone isn't proof of work: %s %.2f", silent.Verdict, silent.Confidence)
	}
	script := `printf '{"verdict":"accepted","confidence":0.8,"summary":"labelled 40 photos","evidence":["40 of 40 items"]}' > "$MF_REPORT"`
	got, _ := runQueued(t, &queue.Task{Kind: queue.KindCommand, Project: dir, Prompt: "report",
		Command: []string{"sh", "-c", script}}, "unused")
	if got.Status != queue.StatusDone || got.Verdict != queue.VerdictAccepted || got.Confidence != 0.8 ||
		got.Result != "labelled 40 photos" || !strings.Contains(strings.Join(got.Evidence, " "), "40 of 40") {
		t.Errorf("the command's report should be the verdict: %+v", got)
	}
	bad, _ := runQueued(t, &queue.Task{Kind: queue.KindCommand, Project: dir, Prompt: "report",
		Command: []string{"sh", "-c", `echo '{"verdict":"rejected","summary":"feed was empty"}' > "$MF_REPORT"`}}, "unused")
	if bad.Status != queue.StatusFailed || bad.Note != "feed was empty" {
		t.Errorf("a rejected report fails the task: %s %q", bad.Status, bad.Note)
	}
}

func TestFairShareWithinAPriority(t *testing.T) {
	now := time.Now()
	ran := func(src string, d time.Duration) *queue.Task {
		return &queue.Task{Source: src, Status: queue.StatusDone, Attempts: []queue.Attempt{
			{Model: "command", Started: now.Add(-d - time.Minute), Ended: now.Add(-time.Minute)}}}
	}
	cfg := config.Config{}
	used := MachineTime(cfg, []*queue.Task{ran("standing:nightly", 50*time.Minute), ran("standing:photos", 5*time.Minute),
		{Source: "standing:photos", Attempts: []queue.Attempt{{Model: "command", Started: now.Add(-48 * time.Hour), Ended: now.Add(-47 * time.Hour)}}}}, now.Add(-24*time.Hour), now)
	if used["standing:nightly"] != 50*time.Minute || used["standing:photos"] != 5*time.Minute {
		t.Fatalf("only the last day counts: %v", used)
	}
	night := &queue.Task{ID: "n", Source: "standing:nightly", Priority: -5, Created: now.Add(-time.Hour)}
	mail := &queue.Task{ID: "g", Source: "standing:photos", Priority: -5, Created: now}
	mine := &queue.Task{ID: "m", Project: "/p", Priority: 0, Created: now}
	fresh := &queue.Task{ID: "s", Source: "standing:s3", Priority: -5, Created: now}
	w := []*queue.Task{night, mail, mine, fresh}
	orderWaiting(w, used, nil, nil, now)
	if got := w[0].ID + w[1].ID + w[2].ID + w[3].ID; got != "msgn" {
		t.Errorf("priority first, then the source with the least machine time: %s", got)
	}
	w = []*queue.Task{night, mail}
	orderWaiting(w, used, map[string]float64{"standing:nightly": 20}, nil, now)
	if w[0].ID != "n" {
		t.Error("a larger share earns more of the time")
	}

	// Lower priority waits behind busy work, but not for ever.
	old := &queue.Task{ID: "o", Source: "standing:nightshift", Priority: -10, Created: now.Add(-20 * time.Hour)}
	older := &queue.Task{ID: "O", Source: "standing:sweep", Priority: -10, Created: now.Add(-30 * time.Hour)}
	paused := &queue.Task{ID: "p", Priority: -10, Created: now.Add(-30 * time.Hour),
		Attempts: []queue.Attempt{{Ended: now.Add(-time.Hour), Outcome: "paused"}}}
	w = []*queue.Task{mine, paused, mail, old, older}
	orderWaiting(w, used, nil, nil, now)
	if got := w[0].ID + w[1].ID + w[2].ID + w[3].ID + w[4].ID; got != "Oomgp" {
		t.Errorf("tasks waiting over %v go first, oldest first; a task paused an hour ago hasn't waited that long: %s", starveAfter, got)
	}
}

func TestStandingOrdersChainOnRequest(t *testing.T) {
	cfg := testkit.Home(t)
	cfg.Standing = []config.StandingOrder{{Name: "photos", Project: t.TempDir(), Command: []string{"true"}, IntervalMinutes: 30, Priority: -5, Enabled: true}}
	w := &Worker{Running: map[string]*RunningTask{}, Used: map[string]bool{}}
	w.enqueueStanding(cfg, nil)
	tasks, _ := queue.List()
	tick := tasks[0]
	if tick.Source != "standing:photos" {
		t.Errorf("a tick's source is its order: %q", tick.Source)
	}
	batch := &queue.Task{Title: "sort 60 photos", Project: tick.Project, Kind: queue.KindData, Source: tick.Source, Priority: -5}
	queue.Add(batch)
	queue.Update(tick.ID, func(t *queue.Task) error { t.Status, t.Next = queue.StatusDone, batch.ID; return nil })
	tasks, _ = queue.List()
	if n := w.enqueueStanding(cfg, tasks); n != 1 {
		t.Fatal("a tick that names its batch gets the next tick queued without waiting 30 minutes")
	}
	tasks, _ = queue.List()
	byID := map[string]*queue.Task{}
	var next *queue.Task
	for _, x := range tasks {
		byID[x.ID] = x
		if x.Group == "standing:photos" && x.ID != tick.ID {
			next = x
		}
	}
	if next.WaitFor != batch.ID || waitingOn(next, byID) == "" {
		t.Fatalf("the next tick waits for the batch: %+v", next)
	}
	byID[batch.ID].Status = queue.StatusFailed
	if waitingOn(next, byID) != "" {
		t.Error("any end releases it, failure too: the tick deals with that")
	}
	// A failed tick falls back to its interval.
	queue.Update(next.ID, func(t *queue.Task) error { t.Status, t.Next = queue.StatusFailed, "now"; return nil })
	tasks, _ = queue.List()
	if n := w.enqueueStanding(cfg, tasks); n != 0 {
		t.Error("only a tick that went well chains")
	}
}

func TestAStuckChainWaitsForItsInterval(t *testing.T) {
	cfg := testkit.Home(t)
	cfg.Standing = []config.StandingOrder{{Name: "photos", Project: t.TempDir(), Command: []string{"true"}, IntervalMinutes: 30, Enabled: true}}
	w := &Worker{Running: map[string]*RunningTask{}, Used: map[string]bool{}}
	now := time.Now()
	tick := func(ago time.Duration, next string, done int) *queue.Task {
		return &queue.Task{ID: fmt.Sprint(ago), Group: "standing:photos", Status: queue.StatusDone, Next: next,
			Backlog: &queue.Backlog{Remaining: 100 - done, Done: done}, Created: now.Add(-ago), Updated: now.Add(-ago)}
	}
	if n := w.enqueueStanding(cfg, []*queue.Task{tick(2*time.Second, "batch-1", 0), tick(time.Second, "batch-1", 0)}); n != 0 {
		t.Error("the same follow-up with the same progress twice is stuck: wait for the interval")
	}
	if n := w.enqueueStanding(cfg, []*queue.Task{tick(4*time.Second, "now", 0), tick(3*time.Second, "now", 24)}); n != 1 {
		t.Error("a chain that makes progress keeps going")
	}
}

func TestCommandsReportBacklogAndPassTheirSourceOn(t *testing.T) {
	dir := t.TempDir()
	script := `printf '{"verdict":"accepted","confidence":0.9,"summary":"%s %s","remaining":38000,"done":2000,"unit":"photos","next":"now"}' "$MF_SOURCE" "$MF_PRIORITY" > "$MF_REPORT"`
	got, _ := runQueued(t, &queue.Task{Kind: queue.KindCommand, Project: dir, Prompt: "tick", Source: "standing:photos", Priority: -5,
		Command: []string{"sh", "-c", script}}, "unused")
	if got.Result != "standing:photos -5" {
		t.Errorf("the command sees its source and priority: %q", got.Result)
	}
	if got.Backlog == nil || got.Backlog.Remaining != 38000 || got.Backlog.Done != 2000 || got.Backlog.Unit != "photos" || got.Next != "now" {
		t.Errorf("backlog and next are recorded: %+v %q", got.Backlog, got.Next)
	}
}

func TestProjectSetupRunsOncePerWorktree(t *testing.T) {
	wt := t.TempDir()
	pc := queue.ProjectConfig{Setup: "echo ran >> setup.log"}
	wd, _ := os.Getwd()
	defer os.Chdir(wd)
	os.Chdir(wt)
	for i := 0; i < 2; i++ {
		if err := projectSetup(context.Background(), wt, pc); err != nil {
			t.Fatal(err)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(wt, "setup.log")); string(b) != "ran\n" {
		t.Errorf("setup runs once per worktree, got %q", b)
	}
	if _, err := os.Stat(filepath.Join(wt, config.StateDir, "setup-done")); err != nil {
		t.Error("the marker lives in the worktree's state folder")
	}
}

func TestFailingSetupCallsNoModel(t *testing.T) {
	repo := testkit.GitRepo(t)
	os.WriteFile(repo+"/.machinefriends.json", []byte(`{"setup": "echo lockfile is out of date; exit 3"}`), 0644)
	exec.Command("git", "-C", repo, "add", ".").Run()
	exec.Command("git", "-C", repo, "commit", "-qm", "config").Run()
	got, f := runQueued(t, &queue.Task{Prompt: "add a feature", Project: repo, Assessed: true}, "fakemodel",
		llm.Message{Role: "assistant", Content: "<done>\nnothing\n</done>"})
	if n := len(f.RequestsFor("fakemodel")); n != 0 {
		t.Errorf("a failing setup must not reach the model: %d calls", n)
	}
	a := got.LastAttempt()
	if a == nil || a.Outcome != "failed" || !strings.Contains(got.Note+a.Summary, "lockfile is out of date") {
		t.Errorf("the attempt fails with the setup's output: %+v %+v", got, a)
	}
}

func TestSetupRunsBeforeTheModel(t *testing.T) {
	repo := testkit.GitRepo(t)
	os.WriteFile(repo+"/.machinefriends.json", []byte(`{"setup": "mkdir -p deps && echo ok > deps/ready", "test": "test -f deps/ready"}`), 0644)
	os.WriteFile(repo+"/.gitignore", []byte("deps/\n"), 0644)
	exec.Command("git", "-C", repo, "add", ".").Run()
	exec.Command("git", "-C", repo, "commit", "-qm", "config").Run()
	got, f := runQueued(t, &queue.Task{Prompt: "check deps", Project: repo, Assessed: true}, "fakemodel",
		llm.Message{Role: "assistant", Content: "<done>\ndeps were there\n</done>"},
		llm.Message{Role: "assistant", Content: `{"verdict":"accept","summary":"ok"}`})
	if got.Status != queue.StatusDone || got.Checks != "passed" {
		t.Fatalf("the check sees what setup made before the first turn: %+v", got)
	}
	if n := len(f.RequestsFor("fakemodel")); n != 2 {
		t.Errorf("one turn and one evaluation: %d", n)
	}
}

func TestABlockedTaskNamesModelsKeptForImages(t *testing.T) {
	cfg := testkit.Home(t)
	strong := testkit.Spec("strong", 4, true)
	strong.Vision, strong.VisionOnly = true, true
	cfg.Models = []config.ModelSpec{testkit.Spec("small", 2, false), strong}
	task := &queue.Task{Kind: queue.KindAgent, MinStrength: 4, Stage: queue.StageExecute, Created: time.Now()}
	s, status, note := chooseModel(task, cfg, MachineState{}, 1, true, true, 0)
	if s != nil || status != queue.StatusBlocked || !strings.Contains(note, "strong would do, but is set to vision_only") {
		t.Errorf("the note says why the strong model was passed over: %v %q %q", s, status, note)
	}
	local := *task
	local.Cloud = "never"
	if _, status, note := chooseModel(&local, cfg, MachineState{}, 1, true, true, 0); status != queue.StatusBlocked ||
		strings.Contains(note, "vision_only") || !strings.Contains(note, "local-only") {
		t.Errorf("a local-only task can't use the cloud model anyway, so the note says local-only: %q", note)
	}
	strong.VisionOnly = false
	cfg.Models[1] = strong
	if s, _, _ := chooseModel(task, cfg, MachineState{}, 1, true, true, 0); s == nil || s.Name != "strong" {
		t.Error("without vision_only it takes the code task")
	}
}

// pnpm writes to its store even offline. Setup may write there; the model's
// commands and the check must not, or code a model wrote could change the
// packages every project on the Mac installs.
func TestSetupWritableIsForSetupOnly(t *testing.T) {
	if !tools.SandboxAvailable() {
		t.Skip("needs sandbox-exec (and not already inside a sandbox)")
	}
	wt, store := t.TempDir(), t.TempDir()
	tools.Current = &tools.Sandbox{Writable: []string{wt, "/dev"}}
	defer func() { tools.Current = nil }()
	wd, _ := os.Getwd()
	defer os.Chdir(wd)
	os.Chdir(wt)
	pc := queue.ProjectConfig{Setup: "touch " + store + "/from-setup", SetupWritable: []string{store}}
	if err := projectSetup(context.Background(), wt, pc); err != nil {
		t.Fatalf("setup may write to setup_writable: %v", err)
	}
	if _, err := os.Stat(filepath.Join(store, "from-setup")); err != nil {
		t.Fatal("setup's file is there")
	}
	if r := tools.Exec(context.Background(), "touch "+store+"/from-model"); r.OK {
		t.Error("a command the model runs later in the task must not write there")
	}
	if r := tools.ExecTimeout(context.Background(), "touch "+store+"/from-check", time.Minute); r.OK {
		t.Error("nor may the test check")
	}
	if len(tools.Current.Writable) != 2 {
		t.Errorf("the task's own sandbox is unchanged: %v", tools.Current.Writable)
	}
	if r := tools.Exec(context.Background(), "touch "+wt+"/in-worktree"); !r.OK {
		t.Errorf("the worktree stays writable: %s", r.Output)
	}
}
