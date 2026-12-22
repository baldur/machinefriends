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
	if m.mouse || cmd == nil || !strings.Contains(ui.StripANSI(m.statusBar()), "f2") {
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

func TestCopyingARepliesExactText(t *testing.T) {
	t.Chdir(t.TempDir())
	testkit.UseCapture(t)
	var got string
	orig := copyText
	copyText = func(s string) error { got = s; return nil }
	t.Cleanup(func() { copyText = orig })
	a := agent.NewAgent("model-a", 8000)
	a.Messages = append(a.Messages, llm.Message{Role: "user", Content: "one"}, llm.Message{Role: "assistant", Content: "first **answer**"},
		llm.Message{Role: "user", Content: "two"}, llm.Message{Role: "assistant", Content: "second answer\n  with an indented line"})
	sess := session.NewSession(a)
	sess.AddSlot("hot", "model-b", a, nil)

	cmdCopy(sess, nil)
	if got != "second answer\n  with an indented line\n" {
		t.Errorf("the last reply, exactly: %q", got)
	}
	cmdCopy(sess, []string{"2"})
	if got != "first **answer**\n" {
		t.Errorf("one back: %q", got)
	}
	cmdCopy(sess, []string{"main", "all"})
	if !strings.HasPrefix(got, "you: one\n\nmain: first **answer**") {
		t.Errorf("the conversation: %q", got)
	}
	got = ""
	cmdCopy(sess, []string{"hot"})
	if got != "" {
		t.Error("a slot that hasn't answered has nothing to copy")
	}
}

func TestOneWindowOrSideBySide(t *testing.T) {
	t.Chdir(t.TempDir())
	testkit.UseCapture(t)
	sess := session.NewSession(agent.NewAgent("model-a", 8000))
	sess.AddSlot("hot", "model-b", sess.Slots[0], nil)
	m := newTUIModel(sess)
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 20})
	if len(m.visible()) != 2 {
		t.Fatal("side by side by default")
	}
	cmdView(sess, []string{"single", "hot"})
	m.snapshot()
	if v := m.visible(); len(v) != 1 || v[0].name != "hot" || sess.Targets[0] != "hot" {
		t.Fatalf("one window, with the slot you talk to: %+v %v", v, sess.Targets)
	}
	if view := ui.StripANSI(m.View()); !strings.Contains(view, "1 of 2 slots") || strings.Contains(view, "model-a") {
		t.Errorf("only hot shows, and says there are others:\n%s", view)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyF4})
	if v := m.visible(); v[0].name != "main" || sess.Targets[0] != "main" {
		t.Errorf("f4: the next slot, which you now talk to: %+v", v)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyF3})
	if len(m.visible()) != 2 || sess.View != "" {
		t.Error("f3: back to side by side")
	}

	// The choice is kept with the session.
	sess.View = "single"
	if err := sess.Save(); err != nil {
		t.Fatal(err)
	}
	again := session.NewSession(agent.NewAgent("model-a", 8000))
	if err := again.Load(sess.Slots[0]); err != nil || again.View != "single" {
		t.Errorf("resumed: %v %q", err, again.View)
	}
}

func TestALongMessageWrapsAndTheBoxGrows(t *testing.T) {
	t.Chdir(t.TempDir())
	testkit.UseCapture(t)
	m := newTUIModel(session.NewSession(agent.NewAgent("model-a", 8000)))
	m.Update(tea.WindowSizeMsg{Width: 40, Height: 20})
	long := strings.Repeat("word ", 20) + "END"
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(long)})
	view := ui.StripANSI(m.View())
	if m.input.Height() < 3 || !strings.Contains(view, "END") || !strings.Contains(view, "› word") {
		t.Errorf("the message wraps and the box grows (%d lines):\n%s", m.input.Height(), view)
	}
	if lines := strings.Split(view, "\n"); len(lines) != 20 {
		t.Errorf("the screen still fits: %d lines", len(lines))
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEnter, Alt: true})
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("second line")})
	if !strings.Contains(m.input.Value(), "END\nsecond line") {
		t.Errorf("alt-enter starts a new line: %q", m.input.Value())
	}
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("a\nb"), Paste: true})
	if !strings.Contains(m.input.Value(), "linea\nb") {
		t.Errorf("a paste keeps its lines: %q", m.input.Value())
	}
}

func TestDraggingInAColumnCopiesWhatWasWritten(t *testing.T) {
	t.Chdir(t.TempDir())
	testkit.UseCapture(t)
	var got string
	orig := copyText
	copyText = func(s string) error { got = s; return nil }
	t.Cleanup(func() { copyText = orig })
	sess := session.NewSession(agent.NewAgent("model-a", 8000))
	sess.AddSlot("hot", "model-b", sess.Slots[0], nil)
	m := newTUIModel(sess)
	m.Update(tea.WindowSizeMsg{Width: 61, Height: 24}) // two columns of 30
	m.Update(slotBeginMsg{"main", "", "q"})
	m.Update(slotTextMsg{"main", "The quick brown fox jumps over the lazy dog and keeps running far away.\nSecond line.\n"})
	m.Update(slotTextMsg{"hot", "the other column\n"})

	// Find the rows on screen: the reply starts after "you: q" and a blank line.
	view := strings.Split(ui.StripANSI(m.View()), "\n")
	first := -1
	for i, l := range view {
		if strings.HasPrefix(l, "The quick") {
			first = i
			break
		}
	}
	if first < 0 {
		t.Fatalf("the reply is on screen:\n%s", strings.Join(view, "\n"))
	}
	press := func(a tea.MouseAction, x, y int) {
		m.Update(tea.MouseMsg{X: x, Y: y, Button: tea.MouseButtonLeft, Action: a})
	}
	// From "quick" on the first row to the end of "Second line."
	press(tea.MouseActionPress, 4, first)
	press(tea.MouseActionMotion, 10, first+3)
	if !strings.Contains(m.View(), "\x1b[7m") {
		t.Error("the selection shows while dragging")
	}
	press(tea.MouseActionRelease, 11, first+3)
	want := "quick brown fox jumps over the lazy dog and keeps running far away.\nSecond line."
	if got != want {
		t.Errorf("wrapped rows are joined again, one column only:\n got %q\nwant %q", got, want)
	}
	if !strings.Contains(ui.StripANSI(m.statusBar()), "copied 2 lines") {
		t.Errorf("the status bar says so: %s", ui.StripANSI(m.statusBar()))
	}
	got = ""
	press(tea.MouseActionPress, 4, first)
	press(tea.MouseActionRelease, 4, first)
	if got != "" {
		t.Error("a click copies nothing")
	}
}

func TestTypingKeyByKeyKeepsTheStartOfTheMessageInView(t *testing.T) {
	t.Chdir(t.TempDir())
	testkit.UseCapture(t)
	for _, width := range []int{40, 50, 120} {
		m := newTUIModel(session.NewSession(agent.NewAgent("model-a", 8000)))
		m.Update(tea.WindowSizeMsg{Width: width, Height: 20})
		for _, r := range strings.Repeat("word ", 40) + "END" {
			m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
			m.View() // the screen is drawn after every key, which moves the text area's view
		}
		lines := strings.Split(ui.StripANSI(m.View()), "\n")
		box := lines[len(lines)-m.input.Height():]
		if !strings.HasPrefix(box[0], "› word") || !strings.Contains(box[len(box)-1], "END") {
			t.Errorf("width %d: the whole message shows, from its start:\n%s", width, strings.Join(box, "\n"))
		}
	}
}
