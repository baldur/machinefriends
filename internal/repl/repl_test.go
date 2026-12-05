package repl

import (
	"context"
	"strings"
	"testing"

	"github.com/baldur/machinefriends/internal/agent"
	"github.com/baldur/machinefriends/internal/session"
	"github.com/baldur/machinefriends/internal/testkit"
	"github.com/baldur/machinefriends/internal/ui"
)

func TestCommandsEndToEnd(t *testing.T) {
	sess, _, c := newTestSession(t)
	ctx := context.Background()
	for _, line := range []string{"/add b model-b temp=0.9", "/use main b", "/set b top_k=5", "/unset b temp", "/params b", "/slots", "/ctx", "/share on", "/clear"} {
		if _, err := dispatch(ctx, sess, line); err != nil {
			t.Fatalf("%s: %v", line, err)
		}
	}
	b := sess.Slot("b")
	if b.Options["top_k"] != 5 || b.Options["temperature"] != nil {
		t.Errorf("b options = %v", b.Options)
	}
	if strings.Join(sess.Targets, ",") != "main,b" || !sess.Shared {
		t.Errorf("targets=%v shared=%v", sess.Targets, sess.Shared)
	}
	out := ui.StripANSI(c.String())
	for _, want := range []string{"added b", "what it does", "top_k", "shared transcript on"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q", want)
		}
	}
	dispatch(ctx, sess, "/rm b")
	if sess.Slot("b") != nil || strings.Join(sess.Targets, ",") != "main" {
		t.Errorf("rm: targets=%v", sess.Targets)
	}
}

func newTestSession(t *testing.T) (*session.Session, *testkit.FakeOllama, *testkit.Capture) {
	t.Helper()
	t.Chdir(t.TempDir())
	c := testkit.UseCapture(t)
	f := testkit.StartFake(t, "model-a")
	first := agent.NewAgent("model-a", 8000)
	first.Mode = "chat"
	return session.NewSession(first), f, c
}

func TestAskAddsAGuideThatKnowsTheCommands(t *testing.T) {
	sess, f, c := newTestSession(t)
	t.Setenv("MF_HOME", t.TempDir())
	session.GuideInfo = func() string { return guideInfo(sess) }
	t.Cleanup(func() { session.GuideInfo = func() string { return "" } })
	if _, err := dispatch(context.Background(), sess, "/ask how do I compare two models?"); err != nil {
		t.Fatal(err)
	}
	g := sess.Slot("guide")
	if g == nil || g.Mode != "guide" || g.Model != "model-a" {
		t.Fatalf("want a guide slot on the first slot's model, got %+v", g)
	}
	reqs := f.RequestsFor("model-a")
	if len(reqs) != 1 {
		t.Fatalf("only the guide should be asked, got %d calls", len(reqs))
	}
	system := reqs[0]["messages"].([]any)[0].(map[string]any)["content"].(string)
	for _, want := range []string{"/submit", "/fork SLOT NAME", "temperature", "daily_budget_usd", "guide · model-a"} {
		if !strings.Contains(system, want) {
			t.Errorf("guide reference should mention %q", want)
		}
	}
	if !strings.Contains(c.Reply("guide"), "reply from model-a") {
		t.Error("the answer should show in the guide's column")
	}
}

func TestAskUsesAnExistingGuideSlot(t *testing.T) {
	sess, f, _ := newTestSession(t)
	t.Setenv("MF_HOME", t.TempDir())
	sess.Slots[0].Mode = "guide"
	sess.AddSlot("b", "model-b", sess.Slots[0], nil)
	if sess.Slot("b").Mode != "chat" {
		t.Error("added slots start in chat, so comparisons aren't coloured by the guide")
	}
	if _, err := dispatch(context.Background(), sess, "/ask what is this for?"); err != nil {
		t.Fatal(err)
	}
	if sess.Slot("guide") != nil || len(sess.Slots) != 2 {
		t.Errorf("the first slot is already a guide; /ask must not add another: %d slots", len(sess.Slots))
	}
	if len(f.RequestsFor("model-a")) != 1 || len(f.RequestsFor("model-b")) != 0 {
		t.Error("/ask should go to the guide slot only")
	}
}
