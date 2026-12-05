package repl

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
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
	"github.com/baldur/machinefriends/internal/tools"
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
	confirmMsg struct {
		prompt string
		reply  chan bool
	}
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
func (u *tuiUI) Confirm(prompt string) bool {
	reply := make(chan bool, 1)
	u.p.Send(confirmMsg{strings.TrimSpace(prompt), reply})
	return <-reply
}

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
	queueText   string
	queueSum    string
	route       string
	snap        []slotView
	shared      bool
	confirmExec bool
	targets     []string
	input       textinput.Model
	busy        bool
	cancel      context.CancelFunc
	confirm     *confirmMsg
	history     []string
	histPos     int
	width       int
	height      int
	ready       bool
}

var (
	barStyle  = lipgloss.NewStyle().Background(lipgloss.Color("236")).Foreground(lipgloss.Color("252"))
	barAccent = lipgloss.NewStyle().Background(lipgloss.Color("236")).Foreground(lipgloss.Color("86")).Bold(true)
	askStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("214")).Bold(true)
	sepStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("240"))
)

func newTUIModel(s *session.Session) *tuiModel {
	in := textinput.New()
	in.Prompt = "› "
	in.PromptStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("42"))
	in.Placeholder = "message the target slots, @name to pick slots, /help for commands"
	in.Focus()
	m := &tuiModel{sess: s, panes: map[string]*pane{}, console: &pane{}, input: in}
	m.console.append(fmt.Sprintf("%sMachineFriends v%s%s\n\n%s", ui.ColorBold, version, ui.ColorReset, commandHelp()))
	m.snapshot()
	return m
}

func runTUI(s *session.Session) error {
	m := newTUIModel(s)
	p := tea.NewProgram(m, tea.WithAltScreen())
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
	m.confirmExec = len(m.sess.Slots) > 0 && m.sess.Slots[0].ConfirmExec
	m.targets = append(m.targets[:0], m.sess.Targets...)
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

// visible returns the slots shown as columns: all of them, or the targets
// first when there are more than fit.
func (m *tuiModel) visible() []slotView {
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
	area := max(m.height-2, 3)
	m.console.resize(m.width, area-1)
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
	return tea.Batch(textinput.Blink, func() tea.Msg { q := loadQueue(); q.tick = true; return q })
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
			ui.ColorYellow, ui.ColorReset, llm.FormatUSD(llm.SpentToday()), llm.FormatUSD(cfg.Bedrock.DailyBudgetUSD))
	}
	b.WriteString(ui.ColorDim + "/submit TASK queues work for this project · /task ID details · /cancel /retry /answer /apply /discard" + ui.ColorReset + "\n\n")
	counts := map[string]int{}
	if len(tasks) == 0 {
		b.WriteString("  the queue is empty\n")
	} else {
		fmt.Fprintf(&b, "%s%-16s %-11s %-13s %-9s %4s %7s  %s%s\n", ui.ColorDim, "ID", "STATUS", "MODEL", "PROJECT", "AGE", "COST", "TITLE / NOTE", ui.ColorReset)
		for _, t := range tasks {
			b.WriteString(cli.TaskLine(t) + "\n")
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
		m.input.Width = max(msg.Width-4, 10)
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
	case confirmMsg:
		m.confirm = &msg
		return m, nil
	case refreshMsg:
		if !m.busy {
			m.snapshot()
		}
		return m, nil
	case queueMsg:
		m.queueText, m.queueSum = msg.text, msg.summary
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
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	return m, cmd
}

func (m *tuiModel) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.confirm != nil {
		yes := msg.String() == "y" || msg.String() == "Y"
		answer := "no"
		if yes {
			answer = "yes"
		}
		m.printRouted(fmt.Sprintf("%s %s\n", m.confirm.prompt, answer))
		m.confirm.reply <- yes
		m.confirm = nil
		if msg.Type == tea.KeyCtrlC && m.cancel != nil {
			m.cancel()
		}
		return m, nil
	}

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
	case tea.KeyPgUp, tea.KeyPgDown:
		var cmds []tea.Cmd
		if m.showConsole {
			var cmd tea.Cmd
			m.console.vp, cmd = m.console.vp.Update(msg)
			return m, cmd
		}
		for _, v := range m.visible() {
			p := m.pane(v.name)
			var cmd tea.Cmd
			p.vp, cmd = p.vp.Update(msg)
			cmds = append(cmds, cmd)
		}
		return m, tea.Batch(cmds...)
	case tea.KeyUp:
		if m.histPos > 0 {
			m.histPos--
			m.input.SetValue(m.history[m.histPos])
			m.input.CursorEnd()
		}
		return m, nil
	case tea.KeyDown:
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
		line := strings.TrimSpace(m.input.Value())
		if m.busy || line == "" {
			return m, nil
		}
		m.input.Reset()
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
	return m, cmd
}

func (m *tuiModel) printRouted(s string) {
	if m.route != "" {
		m.pane(m.route).append(s)
	} else {
		m.console.append(s)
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
	area := max(m.height-2, 3)
	var body string
	if m.showQueue {
		title := fit(ui.ColorBold+" worklist"+ui.ColorReset+ui.ColorDim+"  (ctrl-w or esc: back to the slots)"+ui.ColorReset, m.width)
		var lines []string
		for _, l := range strings.Split(strings.TrimRight(m.queueText, "\n"), "\n") {
			lines = append(lines, fit(l, m.width))
		}
		body = title + "\n" + strings.Join(lines[:min(len(lines), max(area-1, 0))], "\n")
	} else if m.showConsole {
		title := fit(ui.ColorBold+" console"+ui.ColorReset+ui.ColorDim+"  (esc: back to the slots)"+ui.ColorReset, m.width)
		body = title + "\n" + m.console.vp.View()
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
		lines := []string{
			fit(mark+ui.ColorBold+v.name+ui.ColorReset+" "+v.model+ui.ColorDim+" · "+v.mode+ui.ColorReset, w),
			fit("  "+v.params, w),
			fit("  ctx "+ctxBar(v.ctxUsed, v.numCtx, max(4, min(16, w-22))), w),
			sepStyle.Render(strings.Repeat("─", w)),
		}
		content := p.vp.View()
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
	if tools.DiffMode {
		flags = append(flags, "diff")
	}
	if m.confirmExec {
		flags = append(flags, "confirm")
	}
	if len(flags) > 0 {
		left += barStyle.Render("│ " + strings.Join(flags, " ") + " ")
	}
	if m.queueSum != "" {
		left += barStyle.Render("│ queue: " + m.queueSum + " ")
	}
	right := barStyle.Render(" ctrl-w worklist · esc console · ctrl-c cancel ")
	gap := m.width - lipgloss.Width(left) - lipgloss.Width(right)
	if gap < 0 {
		return ansi.Truncate(left, m.width, "…")
	}
	return left + barStyle.Render(strings.Repeat(" ", gap)) + right
}

func (m *tuiModel) inputLine() string {
	if m.confirm != nil {
		return askStyle.Render(m.confirm.prompt + " [y/N]")
	}
	return m.input.View()
}
