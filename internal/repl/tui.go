package repl

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/baldur/machinefriends/internal/agent"
	"github.com/baldur/machinefriends/internal/cli"
	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/llm"
	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/session"
	"github.com/baldur/machinefriends/internal/ui"
	"github.com/baldur/machinefriends/internal/worker"
)

// Full-screen interface: one column per slot, side by side, each with its
// settings and context use in the header; a console for command output; an
// input line and a status bar.
//
// The session runs in background goroutines and reaches the screen only
// through tuiUI, which turns UI calls into Bubble Tea messages. The screen
// never reads slot data while something runs: it draws from a snapshot taken
// when the session is idle.

type (
	printMsg      string
	routeMsg      string
	slotBeginMsg  struct{ slot, header, prompt string }
	slotTextMsg   struct{ slot, s string }
	slotStatusMsg struct{ slot, s string }
	slotStatsMsg  struct {
		slot string
		st   llm.Stats
	}
	slotEndMsg struct{ slot, summary string }
	runDoneMsg struct {
		err  error
		quit bool
	}
	refreshMsg struct{}
	queueMsg   struct {
		text, summary string
		tick          bool // keep the 2-second refresh going
	}
	showQueueMsg struct{}
)

type tuiUI struct{ p *tea.Program }

func (u *tuiUI) Print(s string)                        { u.p.Send(printMsg(s)) }
func (u *tuiUI) Route(slot string)                     { u.p.Send(routeMsg(slot)) }
func (u *tuiUI) SlotBegin(slot, header, prompt string) { u.p.Send(slotBeginMsg{slot, header, prompt}) }
func (u *tuiUI) SlotText(slot, s string)               { u.p.Send(slotTextMsg{slot, s}) }
func (u *tuiUI) SlotStatus(slot, s string)             { u.p.Send(slotStatusMsg{slot, s}) }
func (u *tuiUI) SlotStats(slot string, st llm.Stats)   { u.p.Send(slotStatsMsg{slot, st}) }
func (u *tuiUI) SlotEnd(slot, summary string)          { u.p.Send(slotEndMsg{slot, summary}) }

const (
	maxTranscript = 300_000 // bytes of scrollback kept per column
	maxColumns    = 4
)

// pane is a scrollable transcript: a slot column or the console.
type pane struct {
	vp     viewport.Model
	log    strings.Builder
	status string
	footer string
	stats  llm.Stats
}

func (p *pane) append(s string) {
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\t", "    ")
	p.log.WriteString(s)
	if p.log.Len() > maxTranscript {
		all := p.log.String()
		cut := len(all) - maxTranscript*3/4
		if i := strings.IndexByte(all[cut:], '\n'); i >= 0 {
			cut += i + 1
		}
		p.log.Reset()
		p.log.WriteString(all[cut:])
	}
	p.refresh(false)
}

// set replaces the pane's text (the worklist, redrawn every 2 seconds),
// keeping the reader's place.
func (p *pane) set(text string) {
	p.log.Reset()
	p.log.WriteString(strings.ReplaceAll(text, "\t", "    "))
	if p.vp.Width <= 0 {
		return
	}
	atBottom, off := p.vp.AtBottom(), p.vp.YOffset
	p.vp.SetContent(ansi.Wrap(p.log.String(), p.vp.Width, ""))
	if !atBottom || off == 0 {
		p.vp.SetYOffset(off)
	}
}

// below is how many lines of the pane are under what it shows: 0 at the
// bottom, where new text appears.
func (p *pane) below() int {
	return max(0, p.vp.TotalLineCount()-p.vp.YOffset-p.vp.Height)
}

// scrollHint says the reader is looking at older text, and how to get back.
func (p *pane) scrollHint() string {
	n := p.below()
	if n == 0 {
		return ""
	}
	return ui.ColorYellow + fmt.Sprintf("↓ %d more lines below", n) + ui.ColorReset + ui.ColorDim + " · end: latest" + ui.ColorReset
}

func (p *pane) scroll(lines int) {
	if lines < 0 {
		p.vp.ScrollUp(-lines)
	} else {
		p.vp.ScrollDown(lines)
	}
}

func (p *pane) newline() {
	if s := p.log.String(); s != "" && !strings.HasSuffix(s, "\n") {
		p.append("\n")
	}
}

func (p *pane) refresh(toBottom bool) {
	if p.vp.Width <= 0 {
		return
	}
	atBottom := p.vp.AtBottom()
	p.vp.SetContent(ansi.Wrap(p.log.String(), p.vp.Width, ""))
	if atBottom || toBottom {
		p.vp.GotoBottom()
	}
}

func (p *pane) resize(w, h int) {
	if p.vp.Width == w && p.vp.Height == h {
		return
	}
	p.vp.Width, p.vp.Height = max(w, 1), max(h, 1)
	p.refresh(true)
}

// slotView is the snapshot of a slot the screen draws from.
type slotView struct {
	name, model, mode, params string
	ctxUsed, numCtx           int
	target                    bool
}

type tuiModel struct {
	sess        *session.Session
	panes       map[string]*pane
	console     *pane
	showConsole bool
	showQueue   bool
	queuePane   *pane
	mouse       bool       // the mouse wheel scrolls; off, the terminal selects text
	sel         *selection // a mouse drag in progress (selecting text to copy)
	flash       string     // a short note in the status bar, such as "copied 3 lines"
	view        string     // "single": only the slot you talk to; "": all side by side
	viewDirty   bool       // f3 pressed during a reply: saved to the session when it's done
	queueText   string
	queueSum    string
	route       string
	snap        []slotView
	shared      bool
	targets     []string
	input       textarea.Model
	busy        bool
	cancel      context.CancelFunc
	history     []string
	histPos     int
	width       int
	height      int
	ready       bool
}

var (
	barStyle  = lipgloss.NewStyle().Background(lipgloss.Color("236")).Foreground(lipgloss.Color("252"))
	barAccent = lipgloss.NewStyle().Background(lipgloss.Color("236")).Foreground(lipgloss.Color("86")).Bold(true)
	sepStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("240"))
)

func newTUIModel(s *session.Session) *tuiModel {
	in := newInput()
	in.Placeholder = "message the target slots, @name to pick slots, /help for commands"
	if len(s.Slots) > 0 && s.Slots[0].Mode == "guide" {
		in.Placeholder = "ask " + s.Slots[0].Name + " how MachineFriends works, or anything else · @name picks slots · /help"
	}
	in.Focus()
	m := &tuiModel{sess: s, panes: map[string]*pane{}, console: &pane{}, queuePane: &pane{}, input: in, mouse: true}
	m.console.append(fmt.Sprintf("%sMachineFriends v%s%s\n\n%s", ui.ColorBold, config.Version, ui.ColorReset, commandHelp()))
	if len(s.Slots) > 0 && s.Slots[0].Mode == "guide" {
		m.console.append(fmt.Sprintf("\n  %s knows how MachineFriends works: ask it anything (/mode %s chat for a plain model)\n", s.Slots[0].Name, s.Slots[0].Name))
	}
	if note := codeModeNote(s); note != "" {
		m.console.append("\n  " + ui.ColorYellow + strings.ReplaceAll(note, "\n", "\n  ") + ui.ColorReset + "\n")
		m.showConsole = true
	}
	m.restoreTranscripts()
	m.snapshot()
	return m
}

// restoreTranscripts puts a resumed session's conversations back in the
// columns, so they can be scrolled back through: what you said and what
// each slot answered (not the system prompt or tool results).
func (m *tuiModel) restoreTranscripts() {
	for _, a := range m.sess.Slots {
		p := m.pane(a.Name)
		said := func(you bool, text string) {
			text = strings.TrimSpace(text)
			if text == "" {
				return
			}
			if you {
				if p.log.Len() > 0 {
					p.append("\n")
				}
				p.append(ui.ColorGreen + "you: " + ui.ColorReset + text + "\n\n")
				return
			}
			p.append(text + "\n")
		}
		if m.sess.Shared {
			for _, e := range m.sess.Log {
				if e.From == "user" || strings.EqualFold(e.From, a.Name) {
					said(e.From == "user", e.Content)
				}
			}
			continue
		}
		for _, msg := range a.Messages {
			switch {
			case msg.Role == "user" && !strings.HasPrefix(msg.Content, agent.ToolResultPrefix):
				said(true, msg.Content)
			case msg.Role == "assistant":
				said(false, session.Spoken(a, msg))
			}
		}
	}
}

func runTUI(s *session.Session) error {
	m := newTUIModel(s)
	p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseCellMotion())
	prev := ui.Current
	ui.Current = &tuiUI{p}
	llm.ModelInfoFetched = func() { p.Send(refreshMsg{}) }
	showQueueView = func() bool { p.Send(showQueueMsg{}); return true }
	defer func() { ui.Current = prev; llm.ModelInfoFetched = func() {}; showQueueView = nil }()
	_, err := p.Run()
	if m.cancel != nil {
		m.cancel()
	}
	return err
}

// snapshot copies what the screen shows about each slot. Only call it while
// nothing runs in the background.
func (m *tuiModel) snapshot() {
	targets := map[string]bool{}
	for _, t := range m.sess.Targets {
		targets[strings.ToLower(t)] = true
	}
	m.snap = m.snap[:0]
	for _, a := range m.sess.Slots {
		m.snap = append(m.snap, slotView{
			name: a.Name, model: a.Model, mode: a.Mode, params: agent.ParamLine(a),
			ctxUsed: m.sess.ContextTokens(a), numCtx: a.NumCtx, target: targets[strings.ToLower(a.Name)],
		})
	}
	m.shared = m.sess.Shared
	m.targets = append(m.targets[:0], m.sess.Targets...)
	if m.viewDirty {
		m.sess.View, m.viewDirty = m.view, false
	}
	m.view = m.sess.View
	m.layout()
}

func (m *tuiModel) pane(slot string) *pane {
	key := strings.ToLower(slot)
	p := m.panes[key]
	if p == nil {
		p = &pane{}
		m.panes[key] = p
		m.layout()
	}
	return p
}

// visible returns the slots shown as columns: in the single view the one
// you talk to; else all of them, or the targets first when there are more
// than fit.
func (m *tuiModel) visible() []slotView {
	if m.view == "single" && len(m.snap) > 0 {
		for _, v := range m.snap {
			if v.target {
				return []slotView{v}
			}
		}
		return m.snap[:1]
	}
	if len(m.snap) <= maxColumns {
		return m.snap
	}
	var out []slotView
	for _, v := range m.snap {
		if v.target {
			out = append(out, v)
		}
	}
	for _, v := range m.snap {
		if !v.target && len(out) < maxColumns {
			out = append(out, v)
		}
	}
	return out[:min(len(out), maxColumns)]
}

const columnChrome = 5 // header (3) + rule (1) + footer (1)

func (m *tuiModel) layout() {
	if !m.ready {
		return
	}
	area := m.area()
	m.console.resize(m.width, area-1)
	m.queuePane.resize(m.width, area-1)
	vis := m.visible()
	if len(vis) == 0 {
		return
	}
	w := (m.width - (len(vis) - 1)) / len(vis)
	for i, v := range vis {
		cw := w
		if i == len(vis)-1 {
			cw = m.width - (len(vis)-1)*(w+1)
		}
		m.pane(v.name).resize(cw, area-columnChrome)
	}
}

func (m *tuiModel) Init() tea.Cmd {
	return tea.Batch(textarea.Blink, func() tea.Msg { q := loadQueue(); q.tick = true; return q })
}

// loadQueue reads the work queue for the worklist panel and status bar.
func loadQueue() queueMsg {
	tasks := cli.VisibleTasks(false)
	var b strings.Builder
	st, alive := worker.ReadWorkerState()
	cfg, _ := config.Load()
	if alive {
		color := ui.ColorGreen
		if st.Machine.Busy {
			color = ui.ColorYellow
		}
		fmt.Fprintf(&b, "worker %srunning%s · machine %s%s%s · cloud %s of %s today\n", ui.ColorGreen, ui.ColorReset,
			color, st.Machine, ui.ColorReset, llm.FormatUSD(st.SpentToday), llm.FormatUSD(st.Budget))
	} else {
		fmt.Fprintf(&b, "worker %snot running%s (start it in a terminal: machinefriends worker) · cloud %s of %s today\n",
			ui.ColorYellow, ui.ColorReset, llm.FormatUSD(llm.DailySpent()), llm.FormatUSD(cfg.Bedrock.DailyBudgetUSD))
	}
	b.WriteString(ui.ColorDim + "/submit TASK queues work for this project · /task ID details · /cancel /retry /answer /apply /discard" + ui.ColorReset + "\n\n")
	counts := map[string]int{}
	if len(tasks) == 0 {
		b.WriteString("  the queue is empty\n")
	} else {
		b.WriteString(cli.QueueText(tasks, cli.QueueView{Collapse: true}, time.Now()))
		for _, t := range tasks {
			counts[t.Status]++
		}
	}
	var parts []string
	for _, s := range []string{queue.StatusRunning, queue.StatusQueued, queue.StatusNeedsInput, queue.StatusReview, queue.StatusBlocked, queue.StatusFailed} {
		if counts[s] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", counts[s], s))
		}
	}
	sum := strings.Join(parts, " · ")
	if sum != "" && !alive && (counts[queue.StatusQueued] > 0 || counts[queue.StatusRunning] > 0) {
		sum += " · worker off"
	}
	return queueMsg{text: b.String(), summary: sum}
}

func queueTick() tea.Cmd {
	return tea.Tick(2*time.Second, func(time.Time) tea.Msg { q := loadQueue(); q.tick = true; return q })
}

func (m *tuiModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height, m.ready = msg.Width, msg.Height, true
		m.input.SetWidth(max(msg.Width, 10))
		m.fitInput()
		m.layout()
		return m, nil
	case printMsg:
		if m.route != "" {
			m.pane(m.route).append(string(msg))
		} else {
			m.console.append(string(msg))
			m.showConsole = true
		}
		return m, nil
	case routeMsg:
		m.route = string(msg)
		return m, nil
	case slotBeginMsg:
		p := m.pane(msg.slot)
		p.newline()
		if p.log.Len() > 0 {
			p.append("\n")
		}
		p.append(ui.ColorGreen + "you: " + ui.ColorReset + msg.prompt + "\n\n")
		p.footer = ""
		p.refresh(true)
		return m, nil
	case slotTextMsg:
		m.pane(msg.slot).append(msg.s)
		return m, nil
	case slotStatusMsg:
		m.pane(msg.slot).status = msg.s
		return m, nil
	case slotStatsMsg:
		p := m.pane(msg.slot)
		p.stats = msg.st
		for i := range m.snap {
			if strings.EqualFold(m.snap[i].name, msg.slot) {
				m.snap[i].ctxUsed = msg.st.PromptTokens + msg.st.OutputTokens
			}
		}
		return m, nil
	case slotEndMsg:
		p := m.pane(msg.slot)
		p.newline()
		p.footer = msg.summary
		return m, nil
	case refreshMsg:
		if !m.busy {
			m.snapshot()
		}
		return m, nil
	case queueMsg:
		m.queueText, m.queueSum = msg.text, msg.summary
		m.queuePane.set(msg.text)
		if !msg.tick {
			return m, nil // an extra refresh (ctrl-w); the regular one keeps running
		}
		return m, queueTick()
	case showQueueMsg:
		m.showQueue, m.showConsole = true, false
		return m, nil
	case runDoneMsg:
		m.busy, m.cancel = false, nil
		if msg.err != nil {
			text := ui.ColorRed + "error: " + msg.err.Error() + ui.ColorReset + "\n"
			if errors.Is(msg.err, context.Canceled) {
				text = ui.ColorYellow + "cancelled" + ui.ColorReset + "\n"
			}
			m.console.append(text)
			if !errors.Is(msg.err, context.Canceled) {
				m.showConsole = true
			}
		}
		if msg.quit {
			return m, tea.Quit
		}
		m.snapshot()
		return m, nil
	case tea.KeyMsg:
		return m.handleKey(msg)
	case tea.MouseMsg:
		switch {
		case msg.Button == tea.MouseButtonWheelUp && msg.Action == tea.MouseActionPress:
			m.scrollAt(msg.X, -3)
		case msg.Button == tea.MouseButtonWheelDown && msg.Action == tea.MouseActionPress:
			m.scrollAt(msg.X, 3)
		case msg.Button == tea.MouseButtonLeft && msg.Action == tea.MouseActionPress:
			m.sel = m.selectAt(msg.X, msg.Y)
		case msg.Action == tea.MouseActionMotion && m.sel != nil:
			m.sel.extend(msg.X, msg.Y)
		case msg.Action == tea.MouseActionRelease && m.sel != nil:
			m.sel.extend(msg.X, msg.Y)
			m.flash = m.sel.copy()
			m.sel = nil
		}
		return m, nil
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	return m, cmd
}

func (m *tuiModel) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	m.flash = ""

	switch msg.Type {
	case tea.KeyCtrlC:
		if m.busy {
			if m.cancel != nil {
				m.cancel()
				m.console.append(ui.ColorYellow + "cancelling..." + ui.ColorReset + "\n")
			}
			return m, nil
		}
		return m, tea.Quit
	case tea.KeyCtrlD:
		if !m.busy && m.input.Value() == "" {
			return m, tea.Quit
		}
	case tea.KeyEsc, tea.KeyCtrlO:
		if m.showQueue {
			m.showQueue = false
			return m, nil
		}
		m.showConsole = !m.showConsole
		return m, nil
	case tea.KeyCtrlW:
		m.showQueue = !m.showQueue
		if m.showQueue {
			m.showConsole = false
		}
		return m, func() tea.Msg { return loadQueue() }
	case tea.KeyF3:
		if m.view == "single" {
			m.view = ""
		} else {
			m.view = "single"
		}
		if m.busy {
			m.viewDirty = true
		} else {
			m.sess.View = m.view
		}
		m.layout()
		return m, nil
	case tea.KeyF4:
		// The single view's next slot, which you then talk to.
		if m.view != "single" || m.busy || len(m.snap) < 2 {
			return m, nil
		}
		cur := m.visible()[0].name
		for i, v := range m.snap {
			if v.name == cur {
				m.sess.Targets = []string{m.snap[(i+1)%len(m.snap)].name}
				break
			}
		}
		m.snapshot()
		return m, nil
	case tea.KeyF2:
		m.mouse = !m.mouse
		if m.mouse {
			return m, tea.EnableMouseCellMotion
		}
		return m, tea.DisableMouse
	case tea.KeyPgUp, tea.KeyPgDown, tea.KeyShiftUp, tea.KeyShiftDown, tea.KeyCtrlUp, tea.KeyCtrlDown:
		for _, p := range m.scrolled(-1) {
			switch msg.Type {
			case tea.KeyPgUp:
				p.scroll(-max(1, p.vp.Height-2))
			case tea.KeyPgDown:
				p.scroll(max(1, p.vp.Height-2))
			case tea.KeyShiftUp, tea.KeyCtrlUp:
				p.scroll(-3)
			default:
				p.scroll(3)
			}
		}
		return m, nil
	case tea.KeyEnd, tea.KeyHome, tea.KeyCtrlEnd, tea.KeyCtrlHome:
		// With nothing typed, home and end move the transcript instead of the cursor.
		if m.input.Value() != "" && (msg.Type == tea.KeyEnd || msg.Type == tea.KeyHome) {
			break
		}
		for _, p := range m.scrolled(-1) {
			if msg.Type == tea.KeyEnd || msg.Type == tea.KeyCtrlEnd {
				p.vp.GotoBottom()
			} else {
				p.vp.GotoTop()
			}
		}
		return m, nil
	case tea.KeyUp:
		if m.input.Line() > 0 {
			break // moving within a message of several lines
		}
		if m.histPos > 0 {
			m.histPos--
			m.input.SetValue(m.history[m.histPos])
			m.input.CursorEnd()
		}
		return m, nil
	case tea.KeyDown:
		if m.input.Line() < m.input.LineCount()-1 {
			break
		}
		if m.histPos < len(m.history)-1 {
			m.histPos++
			m.input.SetValue(m.history[m.histPos])
			m.input.CursorEnd()
		} else {
			m.histPos = len(m.history)
			m.input.SetValue("")
		}
		return m, nil
	case tea.KeyTab:
		if c := completeCommand(m.input.Value()); len(c) == 1 {
			m.input.SetValue(c[0])
			m.input.CursorEnd()
		}
		return m, nil
	case tea.KeyEnter:
		if msg.Alt {
			break // alt-enter: a new line in the message
		}
		line := strings.TrimSpace(m.input.Value())
		if m.busy || line == "" {
			return m, nil
		}
		m.input.Reset()
		m.fitInput()
		m.history = append(m.history, line)
		m.histPos = len(m.history)
		if strings.HasPrefix(line, "/") {
			m.console.append(ui.ColorGreen + "› " + ui.ColorReset + line + "\n")
		} else {
			m.showConsole, m.showQueue = false, false
		}
		m.busy = true
		ctx, cancel := context.WithCancel(context.Background())
		m.cancel = cancel
		s := m.sess
		return m, func() tea.Msg {
			quit, err := dispatch(ctx, s, line)
			cancel()
			return runDoneMsg{err, quit}
		}
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	m.fitInput()
	return m, cmd
}

// scrolled is what a scroll moves: the worklist or the console when shown,
// else the column under the mouse at x, or every column when x < 0 (keys).
func (m *tuiModel) scrolled(x int) []*pane {
	switch {
	case m.showQueue:
		return []*pane{m.queuePane}
	case m.showConsole:
		return []*pane{m.console}
	}
	var out []*pane
	left := 0
	for _, v := range m.visible() {
		p := m.pane(v.name)
		if x < 0 || (x >= left && x < left+p.vp.Width+1) {
			out = append(out, p)
		}
		left += p.vp.Width + 1 // the separator
	}
	return out
}

func (m *tuiModel) scrollAt(x, lines int) {
	for _, p := range m.scrolled(x) {
		p.scroll(lines)
	}
}

// fit truncates or pads a line to exactly w cells.
func fit(s string, w int) string {
	if lipgloss.Width(s) > w {
		s = ansi.Truncate(s, w, "…")
	}
	return s + strings.Repeat(" ", max(0, w-lipgloss.Width(s)))
}

func (m *tuiModel) View() string {
	if !m.ready {
		return "starting..."
	}
	area := m.area()
	var body string
	if m.showQueue {
		title := fit(ui.ColorBold+" worklist"+ui.ColorReset+ui.ColorDim+"  (ctrl-w or esc: back to the slots)  "+ui.ColorReset+m.queuePane.scrollHint(), m.width)
		body = title + "\n" + m.paneView(m.queuePane)
	} else if m.showConsole {
		title := fit(ui.ColorBold+" console"+ui.ColorReset+ui.ColorDim+"  (esc: back to the slots)  "+ui.ColorReset+m.console.scrollHint(), m.width)
		body = title + "\n" + m.paneView(m.console)
	} else {
		body = m.columnsView(area)
	}
	return lipgloss.NewStyle().Height(area).MaxHeight(area).Render(body) + "\n" + m.statusBar() + "\n" + m.inputLine()
}

func (m *tuiModel) columnsView(area int) string {
	vis := m.visible()
	if len(vis) == 0 {
		return ""
	}
	var cols [][]string
	for _, v := range vis {
		p := m.pane(v.name)
		w := p.vp.Width
		mark := "  "
		if v.target {
			mark = ui.ColorGreen + "→ " + ui.ColorReset
		}
		others := ""
		if m.view == "single" && len(m.snap) > 1 {
			others = ui.ColorDim + fmt.Sprintf("   1 of %d slots · f4 next · f3 all side by side", len(m.snap)) + ui.ColorReset
		}
		lines := []string{
			fit(mark+ui.ColorBold+v.name+ui.ColorReset+" "+v.model+ui.ColorDim+" · "+v.mode+ui.ColorReset+others, w),
			fit("  "+v.params, w),
			fit("  ctx "+ctxBar(v.ctxUsed, v.numCtx, max(4, min(16, w-22))), w),
			sepStyle.Render(strings.Repeat("─", w)),
		}
		content := m.paneView(p)
		if p.log.Len() == 0 {
			content = ui.ColorDim + "  (no messages yet)" + ui.ColorReset
		}
		for _, l := range strings.Split(content, "\n") {
			lines = append(lines, fit(l, w))
		}
		for len(lines) < area-1 {
			lines = append(lines, strings.Repeat(" ", w))
		}
		lines = lines[:area-1]
		footer := p.footer
		if p.status != "" {
			footer = ui.ColorDim + p.status + ui.ColorReset
		}
		if hint := p.scrollHint(); hint != "" {
			if p.status != "" {
				hint = ui.ColorDim + p.status + " · " + ui.ColorReset + hint
			}
			footer = hint
		}
		lines = append(lines, fit(" "+footer, w))
		cols = append(cols, lines)
	}
	sep := sepStyle.Render("│")
	var b strings.Builder
	for row := 0; row < area; row++ {
		for i, c := range cols {
			if i > 0 {
				b.WriteString(sep)
			}
			b.WriteString(c[row])
		}
		if row < area-1 {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func (m *tuiModel) statusBar() string {
	state := "idle"
	if m.busy {
		state = "working"
	}
	left := barAccent.Render(" → "+strings.Join(m.targets, ", ")+" ") + barStyle.Render("│ "+state+" ")
	var flags []string
	if m.shared {
		flags = append(flags, "shared")
	}
	if len(flags) > 0 {
		left += barStyle.Render("│ " + strings.Join(flags, " ") + " ")
	}
	if m.queueSum != "" {
		left += barStyle.Render("│ queue: " + m.queueSum + " ")
	}
	view := "f3 one window"
	if m.view == "single" {
		view = "f3 side by side"
	}
	hints := []string{" drag copies · wheel scrolls · " + view + " · ctrl-w worklist · esc console ", " drag copies · " + view + " ", ""}
	if !m.mouse {
		hints = []string{" the terminal has the mouse: f2 gives it back · " + view + " ", " f2: mouse back ", ""}
	}
	style := barStyle
	if m.flash != "" {
		hints, style = []string{" ✓ " + m.flash + " ", ""}, barAccent
	}
	// The longest hint that fits.
	var right string
	for _, hint := range hints {
		right = style.Render(hint)
		if m.width-lipgloss.Width(left)-lipgloss.Width(right) >= 0 {
			break
		}
	}
	gap := m.width - lipgloss.Width(left) - lipgloss.Width(right)
	if gap < 0 {
		return ansi.Truncate(left, m.width, "…")
	}
	return left + barStyle.Render(strings.Repeat(" ", gap)) + right
}

// newInput is the message box: it wraps at the edge of the screen and grows
// with the message (up to maxInputLines). Enter sends; alt-enter or ctrl-j
// starts a new line, and pasted text keeps its lines.
func newInput() textarea.Model {
	in := textarea.New()
	in.ShowLineNumbers = false
	in.CharLimit = 0
	in.MaxHeight = maxInputLines
	in.SetHeight(1)
	in.Prompt = ""
	in.SetPromptFunc(2, func(line int) string {
		if line == 0 {
			return ui.ColorGreen + "› " + ui.ColorReset
		}
		return "  "
	})
	in.FocusedStyle.CursorLine = lipgloss.NewStyle()
	in.FocusedStyle.Base = lipgloss.NewStyle()
	in.BlurredStyle.Base = lipgloss.NewStyle()
	in.KeyMap.InsertNewline = key.NewBinding(key.WithKeys("alt+enter", "ctrl+j"))
	return in
}

const maxInputLines = 8

// inputLines is how many screen lines the message takes, wrapped the way
// the text area wraps: by words, keeping the last column for the cursor.
func (m *tuiModel) inputLines() int {
	w := max(m.input.Width()-1, 1)
	n := 0
	for _, line := range strings.Split(m.input.Value(), "\n") {
		rows, col := 1, 0
		for _, word := range strings.SplitAfter(line, " ") {
			lw := lipgloss.Width(strings.TrimRight(word, " "))
			if col > 0 && col+lw > w {
				rows, col = rows+1, 0
			}
			for lw > w { // a word longer than the line is cut
				rows, lw = rows+1, lw-w
			}
			col += lipgloss.Width(word)
		}
		if col > w {
			rows++ // the cursor after a full line starts the next one
		}
		n += rows
	}
	return min(max(n, 1), maxInputLines)
}

// fitInput makes the message box as tall as the message. The text area
// scrolled to keep the cursor in view while it was too short; with the
// cursor at the end, setting the text again brings the start back.
func (m *tuiModel) fitInput() {
	h := m.inputLines()
	if h == m.input.Height() {
		return
	}
	m.input.SetHeight(h)
	lines := strings.Split(m.input.Value(), "\n")
	li := m.input.LineInfo()
	if m.input.Line() == len(lines)-1 && li.StartColumn+li.ColumnOffset >= len([]rune(lines[len(lines)-1])) {
		m.input.SetValue(m.input.Value())
	}
	m.layout()
}

// area is the height left for the columns above the status bar and the
// message box.
func (m *tuiModel) area() int { return max(m.height-1-m.input.Height(), 3) }

func (m *tuiModel) inputLine() string {
	return m.input.View()
}
