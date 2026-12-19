package repl

import (
	"context"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/baldur/machinefriends/internal/agent"
	"github.com/baldur/machinefriends/internal/llm"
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
}

func TestScrollingBackThroughAConversation(t *testing.T) {
	t.Chdir(t.TempDir())
	testkit.UseCapture(t)
	sess := session.NewSession(agent.NewAgent("model-a", 8000))
	sess.AddSlot("hot", "model-b", sess.Slots[0], nil)
	m := newTUIModel(sess)
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 20})
	m.Update(slotBeginMsg{"main", "", "first question"})
	for i := 0; i < 60; i++ {
		m.Update(slotTextMsg{"main", "line of the answer\n"})
	}
	main, hot := m.pane("main"), m.pane("hot")
	if main.below() != 0 || strings.Contains(ui.StripANSI(m.View()), "first question") {
		t.Fatal("a long answer shows its end")
	}

	// The wheel over the left column scrolls that column only.
	for i := 0; i < 30; i++ {
		m.Update(tea.MouseMsg{X: 5, Y: 8, Button: tea.MouseButtonWheelUp, Action: tea.MouseActionPress})
	}
	view := ui.StripANSI(m.View())
	if !strings.Contains(view, "first question") || !strings.Contains(view, "more lines below") {
		t.Errorf("scrolled back to the question, with a hint:\n%s", view)
	}
	if hot.vp.YOffset != 0 {
		t.Error("the other column stays put")
	}

	// New text while reading doesn't pull the reader down.
	off := main.vp.YOffset
	m.Update(slotTextMsg{"main", "more\n"})
	if main.vp.YOffset != off {
		t.Error("reading older text keeps its place")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEnd})
	if main.below() != 0 {
		t.Error("end goes back to the latest")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyPgUp})
	if main.below() == 0 {
		t.Error("page up scrolls the columns")
	}
	m.input.SetValue("draft")
	m.Update(tea.KeyMsg{Type: tea.KeyEnd})
	if main.below() == 0 {
		t.Error("with text typed, end moves the cursor instead")
	}
	m.input.SetValue("")

	// Sending a message jumps to it.
	m.Update(slotBeginMsg{"main", "", "second question"})
	if main.below() != 0 {
		t.Error("a new message shows at the bottom")
	}

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyF2})
	if m.mouse || cmd == nil || !strings.Contains(ui.StripANSI(m.statusBar()), "f2 wheel scrolls") {
		t.Error("f2 hands the mouse back to the terminal for selecting text")
	}
}

func TestAResumedConversationCanBeReadAgain(t *testing.T) {
	t.Chdir(t.TempDir())
	testkit.UseCapture(t)
	a := agent.NewAgent("model-a", 8000)
	a.Messages = append(a.Messages, llm.Message{Role: "user", Content: "what is a tide?"},
		llm.Message{Role: "assistant", Content: "the sea rising and falling"},
		llm.Message{Role: "tool", Content: "raw tool output"})
	m := newTUIModel(session.NewSession(a))
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 20})
	view := ui.StripANSI(m.View())
	if !strings.Contains(view, "you: what is a tide?") || !strings.Contains(view, "the sea rising and falling") || strings.Contains(view, "raw tool output") {
		t.Errorf("the earlier conversation shows:\n%s", view)
	}
}
