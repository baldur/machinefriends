package session

import (
	"context"
	"os/exec"
	"strings"
	"testing"

	"github.com/baldur/machinefriends/internal/agent"
	"github.com/baldur/machinefriends/internal/llm"
	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/testkit"
)

func newTestSession(t *testing.T) (*Session, *testkit.FakeOllama, *testkit.Capture) {
	t.Helper()
	t.Chdir(t.TempDir())
	c := testkit.UseCapture(t)
	f := testkit.StartFake(t, "model-a")
	first := agent.NewAgent("model-a", 8000)
	first.Mode = "chat"
	return NewSession(first), f, c
}

func TestSplitTargets(t *testing.T) {
	names, text := splitTargets("@a @b  hello @c there")
	if strings.Join(names, ",") != "a,b" || text != "hello @c there" {
		t.Errorf("got %v %q", names, text)
	}
	if names, text := splitTargets("plain"); len(names) != 0 || text != "plain" {
		t.Errorf("got %v %q", names, text)
	}
}

func TestEffectiveParamsShowsSources(t *testing.T) {
	_, _, _ = newTestSession(t)
	if _, err := llm.FetchModelInfo(context.Background(), "model-a"); err != nil {
		t.Fatal(err)
	}
	a := agent.NewAgent("model-a", 8000)
	a.Options["temperature"] = 0.2
	got := map[string]agent.ParamView{}
	for _, v := range agent.EffectiveParams(a) {
		got[v.Def.Name] = v
	}
	if v := got["temperature"]; v.Value != "0.2" || v.Source != "slot" {
		t.Errorf("temperature = %+v", v)
	}
	if v := got["top_k"]; v.Value != "20" || v.Source != "model" {
		t.Errorf("top_k = %+v", v)
	}
	info, _ := llm.CachedModelInfo("model-a")
	if info.ContextLength != 40960 || info.Quant != "Q4_K_M" || info.Params["stop"] == "" {
		t.Errorf("info = %+v", info)
	}
}

func TestSendToSeveralSlotsKeepsContextsSeparate(t *testing.T) {
	sess, f, c := newTestSession(t)
	if _, err := sess.AddSlot("b", "model-b", sess.Slots[0], []agent.Setting{{Key: "temp", Value: "1.5"}}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := sess.Send(ctx, "@main first question"); err != nil {
		t.Fatal(err)
	}
	if err := sess.Send(ctx, "@all second question"); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(c.Reply("b"), "reply from model-b") || !strings.Contains(c.Reply("main"), "reply from model-a") {
		t.Errorf("each slot should stream its own reply")
	}
	reqB := f.RequestsFor("model-b")
	if len(reqB) != 1 {
		t.Fatalf("model-b should get one request, got %d", len(reqB))
	}
	msgs := reqB[0]["messages"].([]any)
	if len(msgs) != 1 || !strings.Contains(msgs[0].(map[string]any)["content"].(string), "second question") {
		t.Errorf("model-b must not see main's earlier conversation: %v", msgs)
	}
	if opts := reqB[0]["options"].(map[string]any); opts["temperature"] != 1.5 || opts["num_ctx"] != float64(8000) {
		t.Errorf("model-b options = %v", opts)
	}
	reqA := f.RequestsFor("model-a")
	if got := len(reqA[1]["messages"].([]any)); got != 3 {
		t.Errorf("main's second request should carry its history (3 messages), got %d", got)
	}
	if _, ok := reqA[0]["options"].(map[string]any)["temperature"]; ok {
		t.Error("main has no temperature set, so none should be sent")
	}
}

func TestSharedTranscript(t *testing.T) {
	sess, f, _ := newTestSession(t)
	sess.AddSlot("b", "model-b", sess.Slots[0], nil)
	sess.Shared = true
	ctx := context.Background()
	sess.Send(ctx, "@all what is 2+2?")
	sess.Send(ctx, "@b do you agree with main?")

	reqB := f.RequestsFor("model-b")
	last := reqB[len(reqB)-1]["messages"].([]any)
	var all []string
	for _, m := range last {
		mm := m.(map[string]any)
		all = append(all, mm["role"].(string)+": "+mm["content"].(string))
	}
	joined := strings.Join(all, "\n")
	if !strings.Contains(joined, "[main]: reply from model-a") {
		t.Errorf("b should see main's reply, labelled:\n%s", joined)
	}
	if !strings.Contains(joined, "assistant: reply from model-b") {
		t.Errorf("b should see its own reply as assistant:\n%s", joined)
	}
	if len(sess.Log) != 5 {
		t.Errorf("shared log should have 5 entries, got %d", len(sess.Log))
	}
}

func TestAgentSlotsCompareThroughTheQueue(t *testing.T) {
	sess, f, c := newTestSession(t)
	t.Setenv("MF_HOME", t.TempDir())
	sess.Slots[0].Mode = "agent"
	sess.AddSlot("b", "model-b", sess.Slots[0], nil)
	sess.Slot("b").Mode = "agent"
	sess.AddSlot("talk", "model-c", sess.Slots[0], nil)

	if err := sess.Send(context.Background(), "@all fix it"); err == nil || !strings.Contains(err.Error(), "git repository") {
		t.Fatalf("outside a git repo: %v", err)
	}
	exec.Command("git", "init", "-q").Run()
	if err := sess.Send(context.Background(), "@all fix it"); err != nil {
		t.Fatal(err)
	}
	tasks, _ := queue.ListTasks()
	if len(tasks) != 2 || tasks[0].Group == "" || tasks[0].Group != tasks[1].Group {
		t.Fatalf("one queued task per agent slot, same group: %+v", tasks)
	}
	models := map[string]bool{tasks[0].Model: true, tasks[1].Model: true}
	if !models["model-a"] || !models["model-b"] || !tasks[0].Assessed {
		t.Errorf("tasks must be pinned to each slot's model: %v", models)
	}
	if !strings.Contains(c.Reply("main"), "queued as task") {
		t.Error("the agent slot's column should say where its work went")
	}
	if len(f.RequestsFor("model-c")) != 1 {
		t.Error("the chat slot still answers directly")
	}
}

func TestForkCopiesConversationAndSettings(t *testing.T) {
	sess, f, _ := newTestSession(t)
	sess.Slots[0].Options["top_k"] = 10
	sess.Send(context.Background(), "remember the number 7")
	fork, err := sess.ForkSlot("main", "hot", []agent.Setting{{Key: "temp", Value: "1.3"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(fork.Messages) != len(sess.Slots[0].Messages) || fork.Options["top_k"] != 10 || fork.Options["temperature"] != 1.3 {
		t.Errorf("fork = %+v", fork)
	}
	if _, ok := sess.Slots[0].Options["temperature"]; ok {
		t.Error("settings on the fork must not change the original")
	}
	sess.Send(context.Background(), "@hot what number?")
	reqs := f.RequestsFor("model-a")
	if got := len(reqs[len(reqs)-1]["messages"].([]any)); got != 3 {
		t.Errorf("fork should carry the conversation, got %d messages", got)
	}
	if _, err := sess.ForkSlot("main", "hot", nil); err == nil {
		t.Error("duplicate names must be rejected")
	}
}

func TestSessionSaveAndLoad(t *testing.T) {
	sess, _, _ := newTestSession(t)
	sess.AddSlot("b", "model-b", sess.Slots[0], []agent.Setting{{Key: "seed", Value: "42"}, {Key: "temp", Value: "0.5"}})
	sess.Targets = []string{"b"}
	sess.Send(context.Background(), "hello")

	loaded := NewSession(agent.NewAgent("x", 1000))
	if err := loaded.Load(agent.NewAgent("x", 1000)); err != nil {
		t.Fatal(err)
	}
	b := loaded.Slot("b")
	if b == nil || b.Model != "model-b" || b.Options["seed"] != 42 || b.Options["temperature"] != 0.5 {
		t.Fatalf("slot b = %+v", b)
	}
	if len(b.Messages) != 3 || strings.Join(loaded.Targets, ",") != "b" {
		t.Errorf("messages=%d targets=%v", len(b.Messages), loaded.Targets)
	}
}
