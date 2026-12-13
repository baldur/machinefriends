package worker

import (
	"fmt"
	"strings"
	"testing"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/llm"
	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/testkit"
	"github.com/baldur/machinefriends/internal/tools"
)

func msg(s string) llm.Message { return llm.Message{Role: "assistant", Content: s} }

const (
	understood = `{"decision":"accept","confidence":0.9,"reason":"clear","contract":{"goal":"add a.txt containing a","success":["a.txt contains a"]}}`
	agree      = `{"agree": true, "reason": "matches the task"}`
	writeA     = "<write path=\"a.txt\">\na\n</write>\n<done>\nadded a.txt\n</done>"
	accept     = `{"verdict":"accept","criteria":[{"criterion":"a.txt contains a","met":true}],"summary":"adds a.txt"}`
)

func roles(t *queue.Task) string {
	var out []string
	for _, a := range t.Attempts {
		out = append(out, a.Role+":"+a.Outcome)
	}
	return strings.Join(out, " ")
}

func TestConfirmDisagreementGoesToAStrongerModelThenAsks(t *testing.T) {
	repo := testkit.GitRepo(t)
	disagree := `{"agree": false, "reason": "the task asks for b.txt, not a.txt", "question": "a.txt or b.txt?"}`
	got, _ := runQueued(t, &queue.Task{Prompt: "add b.txt", Project: repo}, "fakemodel",
		msg(understood), msg(disagree))
	if got.CurrentStage() != queue.StageUnderstand || got.UnderstandMin != 3 || !strings.Contains(got.Objection, "b.txt") {
		t.Fatalf("a disputed contract is written again by a stronger model: %+v", got)
	}
	// The second attempt at understanding sees the objection; the second dispute asks the person.
	got, f := runMore(t, got.ID, msg(understood), msg(disagree))
	if got.Status != queue.StatusNeedsInput || got.Note != "a.txt or b.txt?" {
		t.Fatalf("a second dispute should ask the person: %s %q", got.Status, got.Note)
	}
	if !strings.Contains(fmt.Sprint(f.Requests[0]["messages"]), "turned down by a reviewer") {
		t.Error("the new understanding should be told why the last contract was disputed")
	}
}

func TestQuickRigorSkipsConfirm(t *testing.T) {
	repo := testkit.GitRepo(t)
	got, _ := runQueued(t, &queue.Task{Prompt: "add a.txt", Project: repo, Rigor: "quick"}, "fakemodel",
		msg(understood), msg(writeA), msg(accept))
	if roles(got) != "understand:understood execute:executed evaluate:accepted" {
		t.Errorf("attempts = %s", roles(got))
	}
	if got.Verdict != queue.VerdictAccepted || got.Confirmed != "" || !strings.Contains(strings.Join(got.Evidence, " "), "not confirmed") {
		t.Errorf("verdict %s, evidence %v", got.Verdict, got.Evidence)
	}
}

func TestEvaluatorSendsWorkBackUntilItIsRight(t *testing.T) {
	repo := testkit.GitRepo(t)
	revise := `{"verdict":"revise","problems":["a.txt should end with a newline and say 'a'"],"summary":"close"}`
	got, f := runQueued(t, &queue.Task{Prompt: "add a.txt", Project: repo}, "fakemodel",
		msg(understood), msg(agree),
		msg("<write path=\"a.txt\">\nb\n</write>\n<done>\nadded a.txt\n</done>"), msg(revise),
		msg("<read path=\"a.txt\"/>"), msg(writeA), msg(accept))
	if roles(got) != "understand:understood confirm:confirmed execute:executed evaluate:revise execute:executed evaluate:accepted" {
		t.Fatalf("attempts = %s", roles(got))
	}
	if got.Verdict != queue.VerdictAccepted || got.Status != queue.StatusReview || got.Rounds["revise"] != 1 {
		t.Fatalf("task = %s %s %v", got.Verdict, got.Status, got.Rounds)
	}
	if out, _ := tools.RunGit(repo, "show", got.Branch+":a.txt"); out != "a\n" {
		t.Errorf("the revision should build on the branch: %q", out)
	}
	reqs := f.RequestsFor("fakemodel")
	if !strings.Contains(fmt.Sprint(reqs[4]["messages"]), "should end with a newline") {
		t.Error("the executor should get the evaluator's problems")
	}
	if !strings.Contains(strings.Join(got.Evidence, " "), "needed 1 revision") || got.Confidence >= 0.75 {
		t.Errorf("a revision should lower the confidence: %.2f %v", got.Confidence, got.Evidence)
	}
}

func TestEndlessRevisionsEndUncertain(t *testing.T) {
	repo := testkit.GitRepo(t)
	revise := msg(`{"verdict":"revise","problems":["still wrong"],"summary":"not yet"}`)
	again := msg("<read path=\"a.txt\"/>")
	got, _ := runQueued(t, &queue.Task{Prompt: "add a.txt", Project: repo, Assessed: true}, "fakemodel",
		msg(writeA), revise, again, msg(writeA), revise, again, msg(writeA), revise)
	if got.Verdict != queue.VerdictUncertain || got.Status != queue.StatusReview || got.Rounds["revise"] != 2 {
		t.Fatalf("after max revisions the result is kept as uncertain: %s %s %v (%s)", got.Verdict, got.Status, got.Rounds, roles(got))
	}
}

func TestRejectedWorkStartsOverOnAStrongerModel(t *testing.T) {
	repo := testkit.GitRepo(t)
	reject := `{"verdict":"reject","problems":["wrote the wrong file"],"summary":"does not do the task"}`
	got, _ := runQueued(t, &queue.Task{Prompt: "add a.txt", Project: repo, Assessed: true}, "fakemodel",
		msg("<write path=\"wrong.txt\">\nx\n</write>\n<done>\nadded\n</done>"), msg(reject))
	if got.MinStrength != 3 || got.CurrentStage() != queue.StageExecute || !strings.Contains(got.Feedback, "wrong file") {
		t.Fatalf("a rejection should send it to a stronger executor: %+v", got)
	}
	if _, err := tools.RunGit(repo, "show", got.Branch+":wrong.txt"); err == nil {
		t.Error("the rejected work should be thrown away")
	}
}

func TestRejectionByTheStrongestModelFails(t *testing.T) {
	repo := testkit.GitRepo(t)
	cfg := testkit.Home(t)
	cfg.Models = []config.ModelSpec{{Name: "fake", Model: "fakemodel", Strength: 2, Ctx: 8000}}
	config.Save(cfg)
	testkit.StartFake(t, "fakemodel", msg(writeA), msg(`{"verdict":"reject","summary":"not what was asked"}`))
	testkit.UseCapture(t)
	task := &queue.Task{Prompt: "add a.txt", Project: repo, Assessed: true}
	queue.Add(task)
	got, _ := runMore(t, task.ID)
	if got.Status != queue.StatusFailed || got.Verdict != queue.VerdictRejected || got.Confidence > 0.1 {
		t.Fatalf("no stronger model: the task fails with a rejected verdict: %s %s %.2f", got.Status, got.Verdict, got.Confidence)
	}
}

// A local-only task can't use the cloud's stronger models: a rejection by
// the strongest local one is final, as if no stronger model existed,
// instead of leaving the task blocked for good.
func TestALocalOnlyRejectionIsFinal(t *testing.T) {
	repo := testkit.GitRepo(t)
	cfg := testkit.Home(t)
	cfg.Models = []config.ModelSpec{{Name: "fake", Model: "fakemodel", Strength: 2, Ctx: 8000}, testkit.Spec("strongcloud", 4, true)}
	config.Save(cfg)
	testkit.StartFake(t, "fakemodel", msg(writeA), msg(`{"verdict":"reject","summary":"not what was asked"}`))
	testkit.UseCapture(t)
	task := &queue.Task{Prompt: "add a.txt", Project: repo, Assessed: true, Cloud: "never"}
	queue.Add(task)
	got, _ := runMore(t, task.ID)
	if got.Status != queue.StatusFailed || got.Verdict != queue.VerdictRejected || got.MinStrength > 2 {
		t.Fatalf("local-only, no stronger local model: rejected, not escalated: %s %s needs %d (%s)", got.Status, got.Verdict, got.MinStrength, got.Note)
	}
	if !strings.Contains(got.Note, "not what was asked") {
		t.Errorf("the checker's reason is kept: %q", got.Note)
	}
	cloudOK := &queue.Task{Prompt: "add a.txt", Cloud: "allow"}
	if MaxStrengthFor(cfg, cloudOK) != 4 || MaxStrengthFor(cfg, task) != 2 {
		t.Errorf("max strength: cloud allowed %d, local-only %d", MaxStrengthFor(cfg, cloudOK), MaxStrengthFor(cfg, task))
	}
}

func TestInspectDiffFlagsGamedChecks(t *testing.T) {
	diff := `--- a/x_test.go
+++ b/x_test.go
-func TestOne(t *testing.T) {
-func TestTwo(t *testing.T) {
+	t.Skip("flaky")
+// TODO: implement properly
+	// ... rest unchanged`
	flags := strings.Join(inspectDiff(diff, "D\tparse_test.go\nM\tmain.go"), "\n")
	for _, want := range []string{"deletes test file parse_test.go", "removes 2 test(s)", "skipped test", "placeholder"} {
		if !strings.Contains(flags, want) {
			t.Errorf("missing %q in:\n%s", want, flags)
		}
	}
	if f := inspectDiff("+func TestNew(t *testing.T) {\n+\tif x {", "A\tnew_test.go"); len(f) != 0 {
		t.Errorf("adding a test is fine: %v", f)
	}
}

func TestModelFamilies(t *testing.T) {
	for model, want := range map[string]string{
		"qwen3-coder:30b":                        "qwen",
		"bedrock:qwen.qwen3-coder-30b-a3b-v1:0":  "qwen",
		"bedrock:mistral.devstral-2-123b":        "mistral",
		"bedrock:eu.anthropic.claude-sonnet-4-6": "anthropic",
		"bedrock:openai.gpt-oss-120b-1:0":        "openai",
		"dolphin-llama3:8b":                      "dolphin",
	} {
		if got := (config.ModelSpec{Model: model}).ModelFamily(); got != want {
			t.Errorf("%s: family %q, want %q", model, got, want)
		}
	}
	if got := (config.ModelSpec{Model: "dolphin-llama3:8b", Family: "Llama"}).ModelFamily(); got != "llama" {
		t.Errorf("the config's family wins, got %q", got)
	}
}

func TestOllamaCloudModelsCountAsCloud(t *testing.T) {
	for model, cloud := range map[string]bool{
		"ergo:cloud": true, "gpt-oss:120b-cloud": true, "bedrock:mistral.devstral-2-123b": true,
		"qwen3-coder:30b": false, "cloudy-llama:8b": false,
	} {
		if got := (config.ModelSpec{Model: model}).Cloud(); got != cloud {
			t.Errorf("%s: cloud = %v, want %v", model, got, cloud)
		}
	}
	// So a local-only task never gets one.
	cfg := testkit.Home(t)
	cfg.Models = []config.ModelSpec{{Name: "ergo-ollama", Model: "ergo:cloud", Strength: 4}}
	private := &queue.Task{Kind: queue.KindAgent, Cloud: "never", Stage: queue.StageExecute}
	if s, _, _ := chooseModel(private, cfg, MachineState{}, 1, true, true, 0); s != nil {
		t.Errorf("a local-only task must not run on an Ollama cloud model, got %s", s.Name)
	}
}

func TestContractTextShowsDataFields(t *testing.T) {
	text := contractText(&queue.Contract{Goal: "label", Mode: "per_item", Fields: map[string]string{"colour": "red|blue"}})
	if !strings.Contains(text, "Mode: per_item") || !strings.Contains(text, `"colour":"red|blue"`) {
		t.Errorf("the confirmer and evaluator must see the per-item fields:\n%s", text)
	}
}

func TestSplitVerdictIsTheWeakestPart(t *testing.T) {
	parent := &queue.Task{}
	splitVerdict(parent, []*queue.Task{
		{ID: "a", Verdict: queue.VerdictAccepted, Confidence: 0.9},
		{ID: "b", Verdict: queue.VerdictUncertain, Confidence: 0.4},
	})
	if parent.Verdict != queue.VerdictUncertain || parent.Confidence != 0.4 || len(parent.Evidence) != 2 {
		t.Errorf("parent = %s %.2f %v", parent.Verdict, parent.Confidence, parent.Evidence)
	}
}

// runMore runs an existing task's next stages (with more scripted replies
// queued on a fresh fake) until it stops moving forward.
func runMore(t *testing.T, id string, replies ...llm.Message) (*queue.Task, *testkit.FakeOllama) {
	t.Helper()
	var f *testkit.FakeOllama
	if len(replies) > 0 {
		f = testkit.StartFake(t, "fakemodel", replies...)
	}
	advancing := map[string]bool{"understood": true, "confirmed": true, "executed": true, "revise": true, "accepted": true, "clarify": true}
	for i := 0; i < 12; i++ {
		cur, _ := queue.Read(id)
		if cur.Status != queue.StatusQueued {
			break
		}
		if err := RunTask(id, "fake"); err != nil {
			t.Fatal(err)
		}
		cur, _ = queue.Read(id)
		if a := cur.LastAttempt(); cur.Status != queue.StatusQueued || !advancing[a.Outcome] {
			break
		}
	}
	got, _ := queue.Read(id)
	return got, f
}
