package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/llm"
	"github.com/baldur/machinefriends/internal/tools"
	"github.com/baldur/machinefriends/internal/ui"
)

// Tag examples are indented on purpose: closing tags at column 0 mark the end
// of a block, so a file that contains tags (like this one) can still be
// written with them.
const tagProtocol = `TOOLS - use these tags exactly. Put each closing tag at the start of its own line.

  <list path="."/>                         list a directory (here: the current one)
  <read path="FILE"/>                      read a file
  <read path="FILE" start="N" end="M"/>    read lines N-M only (shown with line numbers)
  <search pattern="REGEX" dir="."/>        search file contents (Go regexp syntax)

  <exec>
  shell command (runs with sh -c, 2 minute timeout)
  </exec>

  <edit path="FILE">
  <old>
  exact lines copied from the file
  </old>
  <new>
  replacement lines
  </new>
  </edit>

  <write path="FILE">
  complete file content
  </write>

  <done>
  one-line summary of what you did
  </done>`

const rulesTemplate = `RULES
1. Start by listing the directory, then read only the files the task needs. Read large files in parts with start/end.
2. Prefer edit for changes to existing files. The old text must match exactly one place in the file; include a few surrounding lines to make it unique.
3. Read a file before you edit or overwrite it; changes to unread files are refused.
4. Use write only for new files or full rewrites, and always write the complete content - never placeholders like "rest unchanged".
5. %s
6. After changing code, build or test it. Go code is checked with go vet automatically after every change. If something fails, fix it and retry.
7. Finish with done only when the task is complete and verified.
8. Keep prose to 1-2 short sentences.`

const (
	ToolResultPrefix = "TOOL RESULTS:\n"
	elidedMarker     = "[elided to save context]"
	AgentsFile       = "AGENTS.md"
)

// buildSystemPrompt assembles the protocol, rules, environment and the
// project's AGENTS.md. It is rebuilt at the start of every task so the file
// listing stays current.
func buildSystemPrompt(native bool) string {
	var b strings.Builder
	b.WriteString("You are a coding agent working in a project directory, with file and shell access.\n\n")
	if native {
		b.WriteString("Use the provided tools (list, read, search, exec, edit, write, done) to do the work.\n\n")
		fmt.Fprintf(&b, rulesTemplate, "You may call several tools at once. You only see results after they all run, so if a step depends on a result, wait for it. Never invent tool results.")
	} else {
		b.WriteString(tagProtocol + "\n\n")
		fmt.Fprintf(&b, rulesTemplate, "You may use several tools in one reply. After your tool tags STOP: the results arrive in the next message. Never invent tool results.")
	}
	b.WriteString("\n\n" + EnvironmentInfo())
	if data, err := os.ReadFile(AgentsFile); err == nil && strings.TrimSpace(string(data)) != "" {
		b.WriteString("\n\nPROJECT INSTRUCTIONS (from " + AgentsFile + ")\n")
		b.WriteString(tools.TruncateMiddle(strings.TrimSpace(string(data)), 8000))
	}
	return b.String()
}

// EnvironmentInfo describes where the agent is running, so the model doesn't
// spend a turn finding out.
func EnvironmentInfo() string {
	var b strings.Builder
	cwd, _ := os.Getwd()
	b.WriteString("ENVIRONMENT\n")
	fmt.Fprintf(&b, "Directory: %s\nOS: %s/%s\nDate: %s\n", cwd, runtime.GOOS, runtime.GOARCH, time.Now().Format("2006-01-02"))
	if branch := tools.GitBranch(); branch != "" {
		fmt.Fprintf(&b, "Git branch: %s\n", branch)
	}
	lines := strings.Split(tools.List(".").Output, "\n")
	if len(lines) > 60 {
		lines = append(lines[:60], fmt.Sprintf("... (%d more)", len(lines)-60))
	}
	b.WriteString("Top-level files:\n" + tools.Indent(strings.Join(lines, "\n"), "  "))
	return strings.TrimRight(b.String(), "\n")
}

// Agent is one slot: a model with its own settings and conversation. In
// "agent" mode it uses the coding tools; in "chat" mode it just talks.
type Agent struct {
	Name      string
	Model     string
	Mode      string         // "agent" or "chat"
	System    string         // chat-mode system prompt ("" = the model's own default)
	NumCtx    int            // context window sent as num_ctx
	Options   map[string]any // sampling options set by the user (temperature, ...)
	MaxTurns  int
	Stream    bool // agent mode: stream replies as they are generated
	Native    bool // agent mode: Ollama's tools API instead of XML-style tags
	Messages  []llm.Message
	LastStats llm.Stats
	Seen      map[string]bool // files read or written in this conversation
	Code      string          // code mode: the code session (its worktree and branch), "" until the first message
	Think     string          // a reasoning model's thinking: "" its default (shown), "on", "off" (answers without), "hide" (thinks, not shown)

	// Unattended work (queued tasks). All optional.
	Unattended  bool                                     // nobody is watching: nudge instead of waiting for the user
	Extra       string                                   // appended to the agent system prompt
	BeforeTurn  func() error                             // checked before every model call (pause, cancel)
	AllowExec   func(cmd string) (bool, string)          // command policy; false + reason refuses the command
	OnStats     func(llm.Stats)                          // called after every model call
	Verify      func(ctx context.Context) (string, bool) // must pass before <done> counts
	ExecArgv    bool                                     // run commands without a shell (unattended)
	DoneSummary string                                   // the <done> text of the last finished task
}

var (
	// ErrMaxTurns means the agent used all its turns without finishing.
	ErrMaxTurns = errors.New("max turns reached")
	// ErrNoProgress means an unattended agent kept replying without tools.
	ErrNoProgress = errors.New("the model stopped working without finishing")
)

// EscalateError means the model said the task is beyond it.
type EscalateError struct{ Reason string }

func (e *EscalateError) Error() string { return "escalated: " + e.Reason }

func NewAgent(model string, numCtx int) *Agent {
	a := &Agent{Name: "main", Model: model, Mode: "agent", NumCtx: numCtx, MaxTurns: 25, Options: map[string]any{}}
	a.Reset()
	return a
}

// Reset clears the conversation, keeping the slot's settings.
func (a *Agent) Reset() {
	a.Messages = []llm.Message{{Role: "system", Content: ""}}
	a.Seen = map[string]bool{}
	a.LastStats = llm.Stats{}
}

func (a *Agent) Add(m llm.Message) {
	entry := map[string]any{"type": "message", "slot": a.Name, "model": a.Model, "role": m.Role, "content": m.Content}
	if m.Thinking != "" {
		entry["thinking"] = m.Thinking // in the event log, but not the conversation: it is never sent back
		m.Thinking = ""
	}
	a.Messages = append(a.Messages, m)
	if len(m.ToolCalls) > 0 {
		entry["tool_calls"] = m.ToolCalls
	}
	config.LogEvent(entry)
}

type toolOutput struct {
	name, header, out string
}

// Run works on one instruction with the coding tools until the model
// finishes, gives up, runs out of turns, or ctx is cancelled (Ctrl-C).
func (a *Agent) Run(ctx context.Context, instruction string) error {
	if a.Seen == nil {
		a.Seen = map[string]bool{}
	}
	native := a.Native && !config.IsBedrock(a.Model) // Bedrock slots use the tag protocol
	system := buildSystemPrompt(native)
	if a.Extra != "" {
		system += "\n\n" + a.Extra
	}
	a.Messages[0] = llm.Message{Role: "system", Content: system}
	if instruction != "" {
		a.Add(llm.Message{Role: "user", Content: instruction})
	}
	idle := 0                   // replies in a row without tools (unattended)
	lastReply, repeats := "", 0 // loop detection

	for turn := 0; turn < a.MaxTurns; turn++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if a.BeforeTurn != nil {
			if err := a.BeforeTurn(); err != nil {
				return err
			}
		}
		a.trimContext()
		var toolDefs []any
		if native {
			toolDefs = nativeTools
		}
		reply, err := a.Call(ctx, a.Messages, toolDefs, a.Stream)
		if err != nil {
			return err
		}
		a.Add(reply)
		if a.Stream && reply.Content != "" && !strings.HasSuffix(reply.Content, "\n") {
			ui.Say("\n") // the tool log starts on its own line after a streamed reply
		}

		var actions []Action
		var text string
		if native {
			text = strings.TrimSpace(ReThink.ReplaceAllString(reply.Content, ""))
			for _, tc := range reply.ToolCalls {
				actions = append(actions, actionFromCall(tc))
			}
		} else {
			actions, text = ParseActions(reply.Content)
		}
		if text != "" && !a.Stream {
			ui.Say("%s", tools.Indent(text, "  "))
		}
		if len(actions) == 0 {
			if !a.Unattended {
				return nil // the model is just talking: hand control back to the user
			}
			if idle++; idle > 2 {
				return ErrNoProgress
			}
			a.Add(llm.Message{Role: "user", Content: "Nobody can answer you: this task runs unattended. Continue with the tools, finish with <done>, or stop with <escalate>reason</escalate> if it is beyond you."})
			continue
		}
		idle = 0

		// The same reply over and over means the model is stuck in a loop.
		calls, _ := json.Marshal(reply.ToolCalls)
		if norm := strings.Join(strings.Fields(reply.Content), " ") + string(calls); norm == lastReply {
			if repeats++; repeats >= 2 {
				return ErrNoProgress
			}
		} else {
			lastReply, repeats = norm, 0
		}
		var newReads []string
		for _, act := range actions {
			if act.Kind == "read" {
				if rel, err := tools.ResolvePath(act.Path); err == nil && !a.Seen[rel] {
					newReads = append(newReads, rel)
				}
			}
		}

		var results []toolOutput
		var extra []string
		var done, escalate *Action
		var goChanged []string
		failed := false
		for i := range actions {
			act := actions[i]
			if ctx.Err() != nil {
				results = append(results, toolOutput{act.Kind, "[" + act.Kind + "]", "not run: cancelled by the user"})
				continue
			}
			if act.Kind == "done" {
				done = &actions[i]
				continue
			}
			if act.Kind == "escalate" {
				escalate = &actions[i]
				continue
			}
			header, r := a.execute(ctx, act)
			results = append(results, toolOutput{act.Kind, header, r.Output})
			if !r.OK {
				failed = true
				continue
			}
			if act.Kind == "write" || act.Kind == "edit" {
				if rel, err := tools.ResolvePath(act.Path); err == nil {
					if strings.HasSuffix(rel, ".go") {
						goChanged = append(goChanged, rel)
					}
				}
			}
		}

		if len(goChanged) > 0 && ctx.Err() == nil {
			if out, ok := a.checkGo(ctx, goChanged); out != "" {
				extra = append(extra, "[auto-check: go vet ./...]\n"+out)
				if !ok {
					failed = true
				}
			}
		}

		if escalate != nil {
			a.addResults(results, extra)
			ui.Say("  %s↑ escalating: %s%s\n", ui.ColorYellow, escalate.Content, ui.ColorReset)
			return &EscalateError{escalate.Content}
		}

		// A reply that reads a file the model hasn't seen yet is still
		// gathering information: it can't also be finished.
		gathering := len(newReads) > 0
		finished := done != nil && !failed && !gathering && ctx.Err() == nil
		if finished && a.Verify != nil {
			if out, ok := a.Verify(ctx); !ok {
				finished, failed = false, true
				extra = append(extra, "[check before finishing]\n"+out+"\nThe task is not finished until this passes. Fix it, or <escalate> if you can't.")
			}
		}
		if done != nil && !finished {
			note := "You called done, but something above failed or was cancelled. Fix it before finishing."
			if gathering && !failed {
				note = "You called done in the same reply as reading " + strings.Join(newReads, ", ") + ", before seeing it. Check the results above, then finish with done if the task is complete."
			}
			if native {
				results = append(results, toolOutput{"done", "[done]", note})
			} else {
				extra = append(extra, note)
			}
		}
		a.addResults(results, extra)

		if ctx.Err() != nil {
			return ctx.Err()
		}
		if finished {
			a.DoneSummary = done.Content
			ui.Say("  %s✓ %s%s\n", ui.ColorGreen, done.Content, ui.ColorReset)
			return nil
		}
	}

	ui.Say("  %s⚠ max turns (%d) reached; say \"continue\" to keep going%s\n", ui.ColorYellow, a.MaxTurns, ui.ColorReset)
	return ErrMaxTurns
}

// addResults feeds tool output back to the model: one "tool" message per
// call in native mode, or one combined user message in tag mode.
func (a *Agent) addResults(results []toolOutput, extra []string) {
	if a.Native && !config.IsBedrock(a.Model) {
		for i, r := range results {
			content := r.header + "\n" + r.out
			if i == len(results)-1 && len(extra) > 0 {
				content += "\n\n" + strings.Join(extra, "\n\n")
			}
			a.Add(llm.Message{Role: "tool", ToolName: r.name, Content: content})
		}
		if len(results) == 0 && len(extra) > 0 {
			a.Add(llm.Message{Role: "user", Content: ToolResultPrefix + strings.Join(extra, "\n\n")})
		}
		return
	}
	var parts []string
	for _, r := range results {
		parts = append(parts, r.header+"\n"+r.out)
	}
	parts = append(parts, extra...)
	if len(parts) > 0 {
		a.Add(llm.Message{Role: "user", Content: ToolResultPrefix + strings.Join(parts, "\n\n")})
	}
}

// Call sends messages to this slot's model with its settings. While waiting
// it shows a spinner in the slot's status; if stream is set the reply text
// goes to the slot as it arrives.
func (a *Agent) Call(ctx context.Context, messages []llm.Message, toolDefs []any, stream bool) (llm.Message, error) {
	if len(messages) > 0 && messages[0].Role == "system" && messages[0].Content == "" {
		messages = messages[1:] // no system prompt: let the model's default apply
	}
	stop := spinner(a.Name, "thinking")
	var onToken, onThinking func(string)
	if stream {
		first, thought := true, false
		onToken = func(t string) {
			if first {
				stop()
				ui.Current.SlotStatus(a.Name, "writing...")
				first = false
				if thought {
					ui.Current.SlotText(a.Name, "\n\n") // the answer starts below the thinking
				}
			}
			ui.Current.SlotText(a.Name, t)
		}
		if a.Think != "hide" && a.Think != "off" {
			onThinking = func(t string) {
				if !thought {
					stop()
					ui.Current.SlotStatus(a.Name, "thinking...")
					ui.Current.SlotText(a.Name, ui.ColorDim+"thinking: "+ui.ColorReset)
					thought = true
				}
				ui.Current.SlotText(a.Name, ui.ColorDim+t+ui.ColorReset)
			}
		}
	}
	think := a.Think
	if think == "hide" {
		think = ""
	}
	reply, stats, err := llm.Complete(ctx, llm.ChatRequest{Model: a.Model, Messages: messages, Options: optionsFor(a), Tools: toolDefs,
		Think: think, OnThinking: onThinking}, onToken)
	stop()
	ui.Current.SlotStatus(a.Name, "")
	if err != nil {
		return llm.Message{}, err
	}
	a.LastStats = stats
	if a.OnStats != nil {
		a.OnStats(stats)
	}
	config.LogEvent(map[string]any{"type": "stats", "slot": a.Name, "model": a.Model, "options": optionsFor(a),
		"prompt_tokens": stats.PromptTokens, "output_tokens": stats.OutputTokens,
		"tok_per_sec": stats.TokPerSec(), "load_ms": stats.LoadTime.Milliseconds(), "total_ms": stats.Total.Milliseconds()})
	ui.Current.SlotStats(a.Name, stats)
	return reply, nil
}

// execute runs one tool, prints a status line and returns the header and
// result to feed back to the model.
func (a *Agent) execute(ctx context.Context, act Action) (string, tools.ToolResult) {
	tag := func(name, detail string) {
		ui.Say("  %s[%s]%s %s\n", ui.ColorCyan, name, ui.ColorReset, detail)
	}
	var header string
	var r tools.ToolResult
	switch act.Kind {
	case "read":
		header = "[read " + act.Path + "]"
		detail := act.Path
		if act.Start > 0 || act.End > 0 {
			header = fmt.Sprintf("[read %s lines %d-%d]", act.Path, act.Start, act.End)
			detail = fmt.Sprintf("%s (lines %d-%d)", act.Path, act.Start, act.End)
		}
		tag("read", detail)
		r = tools.Read(act.Path, act.Start, act.End)
		if r.OK {
			a.MarkSeen(act.Path)
		}
	case "list":
		header = "[list " + act.Path + "]"
		tag("list", act.Path)
		r = tools.List(act.Path)
	case "search":
		header = fmt.Sprintf("[search %q in %s]", act.Pattern, act.Dir)
		tag("search", act.Pattern+" in "+act.Dir)
		r = tools.Search(act.Pattern, act.Dir)
	case "write", "edit":
		header = "[" + act.Kind + " " + act.Path + "]"
		if act.Kind == "write" {
			tag("write", fmt.Sprintf("%s (%d lines)", act.Path, strings.Count(act.Content, "\n")))
		} else {
			tag("edit", act.Path)
		}
		if msg := a.checkSeen(act.Path); msg != "" {
			r = tools.Fail("%s", msg)
		} else if act.Kind == "write" {
			r = tools.Write(act.Path, act.Content)
		} else {
			r = tools.Edit(act.Path, act.Old, act.New)
		}
		if r.OK {
			a.MarkSeen(act.Path)
		}
	case "exec":
		header = "[exec " + act.Cmd + "]"
		tag("exec", act.Cmd)
		if a.AllowExec != nil {
			if ok, why := a.AllowExec(act.Cmd); !ok {
				r = tools.Fail("refused: %s", why)
				break
			}
		}
		ui.Current.SlotStatus(a.Name, "running: "+FirstLine(act.Cmd))
		if a.ExecArgv {
			argv, err := tools.SplitArgs(act.Cmd)
			if err != nil {
				r = tools.Fail("%v", err)
			} else {
				r = tools.ExecArgv(ctx, argv)
			}
		} else {
			r = tools.Exec(ctx, act.Cmd)
		}
		ui.Current.SlotStatus(a.Name, "")
		ui.Say("%s", ui.ColorDim+tools.Indent(tools.TruncateMiddle(r.Output, 600), "    ")+ui.ColorReset)
		return header, r
	default:
		return "[" + act.Kind + "]", tools.Fail("unknown tool %q", act.Kind)
	}
	if !r.OK {
		ui.Say("    %s✗ %s%s\n", ui.ColorRed, FirstLine(r.Output), ui.ColorReset)
	}
	return header, r
}

func (a *Agent) MarkSeen(path string) {
	if rel, err := tools.ResolvePath(path); err == nil {
		a.Seen[rel] = true
	}
}

// checkSeen refuses changes to existing files the model hasn't read yet, so
// it can't edit based on a guess of the content. New files are fine.
func (a *Agent) checkSeen(path string) string {
	rel, err := tools.ResolvePath(path)
	if err != nil {
		return "" // the tool reports the path error itself
	}
	if _, err := os.Stat(rel); err != nil {
		return ""
	}
	if !a.Seen[rel] {
		return fmt.Sprintf("refused: %s exists and you have not read it in this conversation. Read it first, then change it.", rel)
	}
	return ""
}

// checkGo formats the changed Go files and runs go vet. Returns "" if this
// is not a Go module.
func (a *Agent) checkGo(ctx context.Context, files []string) (string, bool) {
	if _, err := os.Stat("go.mod"); err != nil {
		return "", true
	}
	if _, err := exec.LookPath("gofmt"); err == nil {
		exec.CommandContext(ctx, "gofmt", append([]string{"-w"}, files...)...).Run()
	}
	ui.Current.SlotStatus(a.Name, "running: go vet ./...")
	r := tools.Exec(ctx, "go vet ./...")
	ui.Current.SlotStatus(a.Name, "")
	if r.OK {
		ui.Say("  %s✓ go vet ok%s\n", ui.ColorGreen, ui.ColorReset)
		return "ok", true
	}
	ui.Say("  %s✗ go vet failed%s\n", ui.ColorRed, ui.ColorReset)
	ui.Say("%s", ui.ColorDim+tools.Indent(tools.TruncateMiddle(r.Output, 600), "    ")+ui.ColorReset)
	return r.Output, false
}

// trimContext elides old tool results and assistant replies, oldest first,
// until the conversation fits in roughly 75% of the context window.
// User instructions and the latest exchanges are always kept.
func (a *Agent) trimContext() {
	total := 0
	for _, m := range a.Messages {
		total += llm.EstimateTokens(m)
	}
	budget := a.NumCtx * 3 / 4
	keepFrom := len(a.Messages) - 3
	for i := 1; i < keepFrom && total > budget; i++ {
		m := &a.Messages[i]
		if strings.Contains(m.Content, elidedMarker) {
			continue
		}
		before := llm.EstimateTokens(*m)
		switch {
		case m.Role == "tool":
			m.Content = "[" + m.ToolName + "] " + elidedMarker
		case m.Role == "user" && strings.HasPrefix(m.Content, ToolResultPrefix):
			m.Content = ToolResultPrefix + elidedMarker + " (re-run the tools if you need this again)"
		case m.Role == "assistant":
			m.Content = summarizeReply(*m)
			for _, tc := range m.ToolCalls {
				for k, v := range tc.Function.Arguments {
					if s, ok := v.(string); ok && len(s) > 200 {
						tc.Function.Arguments[k] = elidedMarker
					}
				}
			}
		default:
			continue
		}
		total -= before - llm.EstimateTokens(*m)
	}
}

// summarizeReply describes an old assistant reply in plain prose. Plain
// prose (not tags) keeps the model from imitating elided tool calls.
func summarizeReply(m llm.Message) string {
	actions, _ := ParseActions(m.Content)
	for _, tc := range m.ToolCalls {
		actions = append(actions, actionFromCall(tc))
	}
	var did []string
	for _, act := range actions {
		switch act.Kind {
		case "exec":
			did = append(did, "ran `"+FirstLine(act.Cmd)+"`")
		case "search":
			did = append(did, "searched for "+act.Pattern)
		case "done":
			did = append(did, "finished: "+act.Content)
		default:
			did = append(did, act.Kind+" "+act.Path)
		}
	}
	if len(did) == 0 {
		return "(earlier reply " + elidedMarker + ")"
	}
	return "(earlier reply " + elidedMarker + ": " + strings.Join(did, ", ") + ")"
}

func FirstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i] + " ..."
	}
	return s
}

// spinner shows elapsed time in a slot's status while waiting; call the
// returned function to stop it (safe to call more than once).
func spinner(slot, label string) func() {
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		start := time.Now()
		frames := []rune(`⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏`)
		t := time.NewTicker(100 * time.Millisecond)
		defer t.Stop()
		for i := 0; ; i++ {
			select {
			case <-done:
				ui.Current.SlotStatus(slot, "")
				return
			case <-t.C:
				ui.Current.SlotStatus(slot, fmt.Sprintf("%c %s %.0fs", frames[i%len(frames)], label, time.Since(start).Seconds()))
			}
		}
	}()
	var once bool
	return func() {
		if once {
			return
		}
		once = true
		close(done)
		<-stopped
	}
}
