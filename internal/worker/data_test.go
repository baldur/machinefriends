package worker

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"image"
	"image/png"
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
)

// runData queues a data task with the given input files and runs its stages.
func runData(t *testing.T, task *queue.Task, files map[string][]byte, replies ...llm.Message) (*queue.Task, *testkit.FakeOllama) {
	t.Helper()
	cfg := testkit.Home(t)
	cfg.Models = []config.ModelSpec{{Name: "fake", Model: "fakemodel", Strength: 2, Ctx: 8000, Vision: true}}
	config.Save(cfg)
	f := testkit.StartFake(t, "fakemodel", replies...)
	testkit.UseCapture(t)
	task.ID, task.Kind, task.Project = queue.NewTaskID(), queue.KindData, t.TempDir()
	for name, data := range files {
		p := filepath.Join(queue.InputsDir(task.ID), name)
		os.MkdirAll(filepath.Dir(p), 0755)
		os.WriteFile(p, data, 0644)
	}
	if err := queue.Add(task); err != nil {
		t.Fatal(err)
	}
	got, _ := runMore(t, task.ID)
	return got, f
}

func readCSV(t *testing.T, id string) [][]string {
	t.Helper()
	f, err := os.Open(filepath.Join(queue.OutDir(id), "results.csv"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rows, _ := csv.NewReader(f).ReadAll()
	return rows
}

var reviews = map[string][]byte{"a.txt": []byte("I love it"), "b.txt": []byte("terrible, broke on day one"), "c.txt": []byte("it's fine")}

func TestDataTaskPerItem(t *testing.T) {
	got, f := runData(t, &queue.Task{Prompt: "classify the sentiment of each review", Rigor: "quick",
		Schema: map[string]string{"sentiment": "positive|negative|neutral"}}, reviews,
		msg(`{"decision":"accept","confidence":0.9,"contract":{"goal":"label each review","mode":"whole"}}`),
		msg(`{"sentiment": "Positive"}`),
		msg(`{"sentiment": "bad"}`), msg(`{"sentiment": "negative"}`), // an invalid value is asked again
		msg(`{"sentiment": "neutral"}`),
		msg(`{"items":[{"item":"a.txt","correct":true},{"item":"b.txt","correct":true},{"item":"c.txt","correct":true}],"summary":"all right"}`),
	)
	if got.Status != queue.StatusDone || got.Verdict != queue.VerdictAccepted {
		t.Fatalf("task = %s %s (%s)", got.Status, got.Verdict, roles(got))
	}
	if got.Contract.Mode != "per_item" || got.Contract.Fields["sentiment"] == "" {
		t.Errorf("the submitter's schema decides the per-item fields: %+v", got.Contract)
	}
	rows := readCSV(t, got.ID)
	if len(rows) != 4 || rows[1][1] != "positive" || rows[2][1] != "negative" || rows[3][1] != "neutral" {
		t.Errorf("results.csv = %v", rows)
	}
	if !strings.Contains(got.Result, "negative 1, neutral 1, positive 1") || len(got.Artifacts) != 2 {
		t.Errorf("result %q, artifacts %v", got.Result, got.Artifacts)
	}
	reqs := f.RequestsFor("fakemodel")
	if eval := fmt.Sprint(reqs[len(reqs)-1]["messages"]); !strings.Contains(eval, "broke on day one") || !strings.Contains(eval, `"negative"`) {
		t.Error("the evaluator should see sampled items and their results")
	}
	if !strings.Contains(strings.Join(got.Evidence, " "), "3 sampled items: 3 correct") {
		t.Errorf("evidence = %v", got.Evidence)
	}
}

func TestTheEvaluatorMayNameItemsByTheirHeading(t *testing.T) {
	sample := []string{"a.txt", "b.txt", "c.txt"}
	for name, want := range map[string]string{
		"b.txt": "b.txt", "ITEM 2: b.txt": "b.txt", "item 3": "c.txt", "1": "a.txt",
		"ITEM 3: a.txt": "c.txt", // the number is what it was shown; the name it may copy wrong
		"ITEM 9: b.txt": "b.txt", "made-up.txt": "made-up.txt", "3.jpg": "3.jpg"} {
		if got := sampledItem(name, sample); got != want {
			t.Errorf("%q: %q, want %q", name, got, want)
		}
	}
	// The whole way: judgements named by heading count, so the correct items
	// are kept and only the wrong one is done again.
	got, _ := runData(t, &queue.Task{Prompt: "classify the sentiment of each review", Rigor: "quick",
		Schema: map[string]string{"sentiment": "positive|negative|neutral"}}, reviews,
		msg(`{"decision":"accept","confidence":0.9,"contract":{"goal":"label each review","mode":"whole"}}`),
		msg(`{"sentiment": "positive"}`), msg(`{"sentiment": "negative"}`), msg(`{"sentiment": "neutral"}`),
		msg(`{"items":[{"item":"ITEM 1: a.txt","correct":true},{"item":"ITEM 2: b.txt","correct":true},{"item":"ITEM 3: c.txt","correct":true}],"summary":"all right"}`),
	)
	if got.Verdict != queue.VerdictAccepted || !strings.Contains(strings.Join(got.Evidence, " "), "3 sampled items: 3 correct") {
		t.Errorf("%s %v", got.Verdict, got.Evidence)
	}
}

func TestOneBrokenJudgementKeepsTheRest(t *testing.T) {
	// As a local model wrote it: one entry is not JSON.
	j := salvageJudgement(`{"items": [{"item": "a.txt", "correct": true, "why": "fine"}, {"item": "b.txt_dup": null, "item": "b.txt", "correct": false, "why": "x"}, {"item": "c.txt", "correct": false, "why": "wrong date"}], "summary": "two \"checked\""}`)
	if len(j.Items) != 2 || j.Items[0].Item != "a.txt" || !j.Items[0].Correct || j.Items[1].Item != "c.txt" || j.Summary != `two "checked"` {
		t.Errorf("%+v", j)
	}
}

func TestDataTaskSecondPassAgreement(t *testing.T) {
	got, _ := runData(t, &queue.Task{Prompt: "classify", Rigor: "thorough", Assessed: true,
		Contract: &queue.Contract{Goal: "classify", Mode: "per_item", Fields: map[string]string{"sentiment": "positive|negative|neutral"}}}, reviews,
		msg(`{"sentiment":"positive"}`), msg(`{"sentiment":"negative"}`), msg(`{"sentiment":"neutral"}`),
		msg(`{"sentiment":"positive"}`), msg(`{"sentiment":"negative"}`), msg(`{"sentiment":"positive"}`), // disagrees on c
		msg(`{"items":[{"item":"a.txt","correct":true},{"item":"b.txt","correct":true},{"item":"c.txt","correct":true}]}`),
	)
	if roles(got) != "execute:executed execute:executed evaluate:accept" {
		t.Fatalf("thorough per-item tasks get two passes: %s", roles(got))
	}
	if got.Verdict != queue.VerdictUncertain || !strings.Contains(strings.Join(got.Evidence, " "), "agreed on 2 of 3 items") {
		t.Errorf("two passes agreeing on 2 of 3 should leave it uncertain: %s %v", got.Verdict, got.Evidence)
	}
	rows := readCSV(t, got.ID)
	col := map[string]int{}
	for i, h := range rows[0] {
		col[h] = i
	}
	if rows[3][col["agree"]] != "false" || rows[1][col["agree"]] != "true" || rows[1][col["check"]] != "ok" {
		t.Errorf("results.csv should mark disagreements: %v", rows)
	}
}

func TestImageItemsGoToAVisionModel(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x02\x00\x00\x00\x90wS\xde\x00\x00\x00\x0cIDATx\x9cc\xf8\xcf\xc0\x00\x00\x03\x01\x01\x00\xc9\xfe\x92\xef\x00\x00\x00\x00IEND\xaeB`\x82")
	got, f := runData(t, &queue.Task{Prompt: "is there a boat?", Assessed: true,
		Contract: &queue.Contract{Goal: "boat or not", Mode: "per_item", Fields: map[string]string{"boat": "yes|no"}}},
		map[string][]byte{"p1.png": png}, msg(`{"boat":"no"}`), msg(`{"items":[{"item":"p1.png","correct":true}]}`))
	if !got.NeedsVision() {
		t.Error("image inputs need vision")
	}
	reqs := f.RequestsFor("fakemodel")
	msgs := reqs[0]["messages"].([]any)
	if imgs, _ := msgs[0].(map[string]any)["images"].([]any); len(imgs) != 1 {
		t.Errorf("the image should be sent to the model: %v", msgs[0])
	}
	if got.Verdict != queue.VerdictAccepted {
		t.Errorf("verdict = %s (%s)", got.Verdict, roles(got))
	}

	// The scheduler only gives such work to models that can see, and keeps
	// vision-only models for it.
	cfg, _ := config.Load()
	cfg.Models = []config.ModelSpec{testkit.Spec("text", 2, false), {Name: "eyes", Model: "eyes", Strength: 2, Vision: true, VisionOnly: true}}
	img := &queue.Task{ID: got.ID, Kind: queue.KindData, Stage: queue.StageExecute, Created: time.Now()}
	if s, _, _ := chooseModel(img, cfg, MachineState{}, 1, true, true, 0); s == nil || s.Name != "eyes" {
		t.Errorf("image work should go to the vision model, got %v", s)
	}
	text := &queue.Task{Kind: queue.KindAgent, Stage: queue.StageExecute, Created: time.Now()}
	if s, _, _ := chooseModel(text, cfg, MachineState{}, 1, true, true, 0); s == nil || s.Name != "text" {
		t.Errorf("text work must not use a vision-only model, got %v", s)
	}
	cfg.Models = cfg.Models[:1]
	if _, status, note := chooseModel(img, cfg, MachineState{}, 1, true, true, 0); status != queue.StatusBlocked || !strings.Contains(note, "see images") {
		t.Errorf("with no vision model the task is blocked and says why: %s %q", status, note)
	}
}

func TestCheckItem(t *testing.T) {
	fields := map[string]string{"label": "cat|dog|bird|none", "people": "number", "note": "a short description"}
	got, problem := checkItem(`sure: {"label":"Cat","people":2,"note":"red"}`, fields)
	if problem != "" || got["label"] != "cat" || got["people"] != "2" {
		t.Errorf("got %v %q", got, problem)
	}
	for reply, want := range map[string]string{
		`{"label":"boat","people":1,"note":"x"}`:     "must be one of",
		`{"label":"bird","people":"lots","note":""}`: "must be a number",
		`{"label":"bird","note":""}`:                 "missing field",
		`no json here`:                               "not a JSON object",
	} {
		if _, p := checkItem(reply, fields); !strings.Contains(p, want) {
			t.Errorf("%s: problem %q, want %q", reply, p, want)
		}
	}
	if allowedValues("a short description, e.g. red|blue") != nil {
		t.Error("free text mentioning | isn't a fixed choice")
	}
}

func TestThoroughNeedsTwoEvaluators(t *testing.T) {
	got, _ := runQueued(t, &queue.Task{Prompt: "what is 2+2?", Project: t.TempDir(), Kind: queue.KindChat, Assessed: true, Rigor: "thorough"}, "fakemodel",
		msg("4"), msg(`{"verdict":"accept","summary":"right"}`), msg(`{"verdict":"accept","summary":"also right"}`))
	if roles(got) != "execute:executed evaluate:accepted evaluate:accepted" || got.Verdict != queue.VerdictAccepted || len(got.Reviews) != 2 {
		t.Fatalf("%s %s", roles(got), got.Verdict)
	}
	if !strings.Contains(strings.Join(got.Evidence, " "), "second evaluator") || len(got.Judged) != 0 {
		t.Errorf("evidence = %v, judged = %v", got.Evidence, got.Judged)
	}
	second := &queue.Task{Kind: queue.KindChat, Stage: queue.StageEvaluate, Executor: "small", Judged: []string{"big"}, Created: time.Now()}
	cfg, _ := config.Load()
	cfg.Models = []config.ModelSpec{testkit.Spec("small", 2, false), testkit.Spec("big", 3, false), testkit.Spec("other", 3, false)}
	if s, _, _ := chooseModel(second, cfg, MachineState{}, 1, true, true, 0); s == nil || s.Name != "other" {
		t.Errorf("the second evaluator must differ from the first, got %v", s)
	}
}

// An item judged wrong is done again alone, with the evaluator's reason;
// the items judged correct are kept, and the batch is accepted once the
// redone item passes.
func TestOnlyTheItemsJudgedWrongAreDoneAgain(t *testing.T) {
	contract := &queue.Contract{Goal: "classify", Mode: "per_item", Fields: map[string]string{"sentiment": "positive|negative|neutral"}}
	got, f := runData(t, &queue.Task{Prompt: "classify", Rigor: "quick", Assessed: true, Contract: contract}, reviews,
		msg(`{"sentiment":"positive"}`), msg(`{"sentiment":"negative"}`), msg(`{"sentiment":"positive"}`),
		msg(`{"items":[{"item":"a.txt","correct":true},{"item":"b.txt","correct":true},{"item":"c.txt","correct":false,"why":"it is lukewarm, so neutral"}],"summary":"c is off"}`),
		msg(`{"sentiment":"neutral"}`),
		msg(`{"items":[{"item":"c.txt","correct":true}],"summary":"fixed"}`),
	)
	if roles(got) != "execute:executed evaluate:revise execute:executed evaluate:accept" || got.Verdict != queue.VerdictAccepted {
		t.Fatalf("one item sent back, then accepted: %s %s (%s)", got.Verdict, roles(got), got.Note)
	}
	reqs := f.RequestsFor("fakemodel")
	redo := fmt.Sprint(reqs[4]["messages"])
	if !strings.Contains(redo, "it is lukewarm, so neutral") || strings.Contains(redo, "broke on day one") {
		t.Errorf("only c is done again, with the reason it was wrong: %s", redo)
	}
	if eval := fmt.Sprint(reqs[5]["messages"]); strings.Contains(eval, "a.txt") {
		t.Errorf("items already judged correct aren't checked again: %s", eval)
	}
	rows := readCSV(t, got.ID)
	col := map[string]int{}
	for i, h := range rows[0] {
		col[h] = i
	}
	if rows[3][col["sentiment"]] != "neutral" || rows[1][col["check"]] != "ok" || rows[3][col["check"]] != "ok" {
		t.Errorf("results.csv = %v", rows)
	}
}

// When the strongest model the task may use is still wrong after the
// revisions, the rejection is final, and the results say which items were
// judged correct, so the client can still use them.
func TestARejectedBatchKeepsItsGoodItemsMarked(t *testing.T) {
	contract := &queue.Contract{Goal: "classify", Mode: "per_item", Fields: map[string]string{"sentiment": "positive|negative|neutral"}}
	got, _ := runData(t, &queue.Task{Prompt: "classify", Rigor: "quick", Assessed: true, Contract: contract}, reviews,
		msg(`{"sentiment":"positive"}`), msg(`{"sentiment":"positive"}`), msg(`{"sentiment":"positive"}`),
		msg(`{"items":[{"item":"a.txt","correct":true},{"item":"b.txt","correct":false,"why":"negative"},{"item":"c.txt","correct":false,"why":"neutral"}]}`),
		msg(`{"sentiment":"positive"}`), msg(`{"sentiment":"neutral"}`),
		msg(`{"items":[{"item":"b.txt","correct":false,"why":"still negative"},{"item":"c.txt","correct":true}]}`),
		msg(`{"sentiment":"positive"}`),
		msg(`{"items":[{"item":"b.txt","correct":false,"why":"it says it broke"}]}`),
	)
	if got.Status != queue.StatusFailed || got.Verdict != queue.VerdictRejected || got.Rounds["revise"] != 2 {
		t.Fatalf("rejected after two revisions: %s %s %v (%s)", got.Status, got.Verdict, got.Rounds, roles(got))
	}
	if !strings.Contains(strings.Join(got.Evidence, " "), "items checked: 2 correct, 1 wrong, 0 not checked") {
		t.Errorf("evidence = %v", got.Evidence)
	}
	res := readResults(resultsPath(got.ID, 0))
	if len(res) != 3 || res["c.txt"].Fields["sentiment"] != "neutral" {
		t.Errorf("all results stay, with the fixed ones: %+v", res)
	}
	data, _ := os.ReadFile(resultsPath(got.ID, 0))
	if !strings.Contains(string(data), `"_check":"ok"`) || !strings.Contains(string(data), `"_check":"wrong: it says it broke"`) {
		t.Errorf("results.jsonl marks each checked item: %s", data)
	}
}

// A data task doesn't stop at a question: it goes ahead on the most
// cautious reading, says so, and its confidence shows it.
func TestADataTaskGoesAheadInsteadOfAsking(t *testing.T) {
	got, f := runData(t, &queue.Task{Prompt: "classify the sentiment of each review", Rigor: "quick",
		Schema: map[string]string{"sentiment": "positive|negative|neutral"}}, reviews,
		msg(`{"decision":"clarify","question":"Is a lukewarm review neutral or negative?"}`),
		msg(`{"decision":"accept","confidence":0.8,"contract":{"goal":"Assumed: lukewarm is neutral. Label each review."}}`),
		msg(`{"sentiment":"positive"}`), msg(`{"sentiment":"negative"}`), msg(`{"sentiment":"neutral"}`),
		msg(`{"items":[{"item":"a.txt","correct":true},{"item":"b.txt","correct":true},{"item":"c.txt","correct":true}]}`),
	)
	if got.Status != queue.StatusDone || len(got.Assumptions) != 1 || !strings.Contains(got.Assumptions[0], "lukewarm") {
		t.Fatalf("it went ahead and noted the question: %s %v (%s)", got.Status, got.Assumptions, roles(got))
	}
	if again := fmt.Sprint(f.RequestsFor("fakemodel")[1]["messages"]); !strings.Contains(again, "Do not choose clarify") || !strings.Contains(again, "lukewarm") {
		t.Errorf("the second understanding is told not to ask again: %s", again)
	}
	if !strings.Contains(strings.Join(got.Evidence, " "), "went ahead without asking") {
		t.Errorf("the evidence says so: %v", got.Evidence)
	}
}

func TestAnItemTheModelRefusesDoesntFailTheBatch(t *testing.T) {
	refuse := llm.Message{Role: "error", Content: "image aspect ratio 256 exceeds 200"}
	got, _ := runData(t, &queue.Task{Prompt: "classify the sentiment of each review", Rigor: "quick",
		Schema: map[string]string{"sentiment": "positive|negative|neutral"}}, reviews,
		msg(`{"decision":"accept","confidence":0.9,"contract":{"goal":"label each review","mode":"whole"}}`),
		msg(`{"sentiment": "positive"}`),
		refuse,
		msg(`{"sentiment": "neutral"}`),
		msg(`{"items":[{"item":"a.txt","correct":true},{"item":"c.txt","correct":true}],"summary":"right"}`),
	)
	if got.Status == queue.StatusFailed {
		t.Fatalf("one refused item failed the batch: %s", got.Note)
	}
	res := readResults(resultsPath(got.ID, 0))
	if len(res) != 3 || res["a.txt"].Fields["sentiment"] != "positive" || res["c.txt"].Fields["sentiment"] != "neutral" {
		t.Errorf("the other items are done: %+v", res)
	}
	if res["b.txt"].Error == "" {
		t.Errorf("the refused item is marked: %+v", res["b.txt"])
	}
	log, _ := os.ReadFile(filepath.Join(queue.TaskDir(got.ID), "log.txt"))
	if !strings.Contains(string(log), "the model refused this item: ollama: image aspect ratio 256 exceeds 200") {
		t.Errorf("the log says why the item was refused:\n%s", log)
	}
}

func TestAModelRefusingEveryItemFailsTheBatch(t *testing.T) {
	refuse := llm.Message{Role: "error", Content: "something is wrong with the server"}
	many := map[string][]byte{"a.txt": []byte("a"), "b.txt": []byte("b"), "c.txt": []byte("c"), "d.txt": []byte("d")}
	got, _ := runData(t, &queue.Task{Prompt: "label each", Rigor: "quick", Schema: map[string]string{"x": "a|b"}}, many,
		msg(`{"decision":"accept","confidence":0.9,"contract":{"goal":"label","mode":"whole"}}`),
		refuse, refuse, refuse, refuse, refuse, refuse, refuse, refuse, refuse, refuse, refuse, refuse)
	// the attempt fails (and is retried like any failed attempt)
	if a := got.LastAttempt(); a == nil || a.Outcome != "failed" || !strings.Contains(got.Note, "server") {
		t.Errorf("refusing item after item is the model's problem, not the items': %s %q", got.Status, got.Note)
	}
}

func TestLongThinImagesArePaddedToAShapeModelsTake(t *testing.T) {
	if _, err := exec.LookPath("sips"); err != nil {
		t.Skip("needs macOS's sips")
	}
	dir := t.TempDir()
	img := image.NewRGBA(image.Rect(0, 0, 1024, 4)) // 256:1, like a banner strip
	var b bytes.Buffer
	png.Encode(&b, img)
	path := filepath.Join(dir, "strip.png")
	os.WriteFile(path, b.Bytes(), 0644)
	padToAspect(path)
	out, _ := exec.Command("sips", "-g", "pixelWidth", "-g", "pixelHeight", path).Output()
	if !strings.Contains(string(out), "pixelWidth: 1024") || !strings.Contains(string(out), "pixelHeight: 52") {
		t.Errorf("padded to at most %d:1:\n%s", maxAspect, out)
	}
}
