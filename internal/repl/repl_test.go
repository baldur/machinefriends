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
