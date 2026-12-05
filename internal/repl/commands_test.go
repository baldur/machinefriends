package repl

import (
	"context"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/baldur/machinefriends/internal/agent"
	"github.com/baldur/machinefriends/internal/session"
	"github.com/baldur/machinefriends/internal/testkit"
	"github.com/baldur/machinefriends/internal/ui"
)

// --- commands, git, tui ---

func TestDispatch(t *testing.T) {
	t.Chdir(t.TempDir())
	c := testkit.UseCapture(t)
	sess := session.NewSession(agent.NewAgent("m1", 8000))
	ctx := context.Background()

	if quit, _ := dispatch(ctx, sess, "/model m2"); quit || sess.Slots[0].Model != "m2" {
		t.Errorf("/model: quit=%v model=%s", quit, sess.Slots[0].Model)
	}
	dispatch(ctx, sess, "/nope")
	if !strings.Contains(c.String(), "unknown command /nope") {
		t.Error("unknown command should be reported")
	}
	for _, q := range []string{"/exit", "/quit", "exit"} {
		if quit, _ := dispatch(ctx, sess, q); !quit {
			t.Errorf("%s should quit", q)
		}
	}
	if got := completeCommand("/he"); len(got) != 1 || got[0] != "/help " {
		t.Errorf("completion = %v", got)
	}
}

func TestTUIModel(t *testing.T) {
	t.Chdir(t.TempDir())
	c := testkit.UseCapture(t)
	sess := session.NewSession(agent.NewAgent("model-a", 8000))
	sess.AddSlot("hot", "model-b", sess.Slots[0], []agent.Setting{{Key: "temp", Value: "1.2"}})
	m := newTUIModel(sess)
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 20})

	view := m.View()
	for _, want := range []string{"main", "model-a", "hot", "model-b", "temp 1.2", "ctx"} {
		if !strings.Contains(ui.StripANSI(view), want) {
			t.Errorf("columns should show %q:\n%s", want, ui.StripANSI(view))
		}
	}

	m.Update(slotBeginMsg{"hot", "", "hello?"})
	m.Update(slotTextMsg{"hot", "streamed reply"})
	m.Update(slotEndMsg{"hot", "✓ 10 tok"})
	view = ui.StripANSI(m.View())
	if !strings.Contains(view, "streamed reply") || !strings.Contains(view, "✓ 10 tok") {
		t.Errorf("reply should show in the hot column:\n%s", view)
	}

	m.input.SetValue("/use hot")
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if !m.busy || cmd == nil {
		t.Fatal("enter should start a command")
	}
	m.Update(cmd().(runDoneMsg))
	if m.busy || len(m.targets) != 1 || m.targets[0] != "hot" || !strings.Contains(c.String(), "messages go to: hot") {
		t.Errorf("command did not run: busy=%v targets=%v", m.busy, m.targets)
	}

	reply := make(chan bool, 1)
	m.Update(confirmMsg{"apply?", reply})
	if !strings.Contains(m.View(), "apply? [y/N]") {
		t.Error("confirm prompt should show")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")})
	if !<-reply {
		t.Error("y should confirm")
	}
}
