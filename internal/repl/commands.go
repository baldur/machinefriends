package repl

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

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

type command struct {
	usage string
	help  string
	run   func(s *session.Session, args []string) (quit bool)
}

// commands are the REPL's slash commands. Anything not starting with "/" is
// a message for the target slots.
var commands map[string]command

func init() {
	commands = map[string]command{
		"help":    {"/help", "show commands", cmdHelp},
		"slots":   {"/slots", "list slots: model, mode, settings, context use", cmdSlots},
		"add":     {"/add NAME MODEL [k=v..]", "new chat slot, e.g. /add hot qwen3-coder:30b temp=1.0", cmdAdd},
		"fork":    {"/fork SLOT NAME [k=v..]", "copy a slot with its conversation, e.g. /fork main cold temp=0.1", cmdFork},
		"rm":      {"/rm SLOT", "remove a slot", cmdRemove},
		"use":     {"/use SLOT.. | all", "set which slots get messages without @names", cmdUse},
		"set":     {"/set [SLOT|all] k=v..", "change settings (temp, top_p, top_k, seed, ctx, model, mode, think=on|off|hide...)", cmdSet},
		"unset":   {"/unset [SLOT|all] KEY..", "go back to the model's default for a setting", cmdUnset},
		"mode":    {"/mode [SLOT] chat|guide|agent|code", "chat; guide: knows MachineFriends, reads files; agent: messages become worklist tasks; code: codes with you live in its own worktree", cmdMode},
		"init":    {"/init", "make this folder a git project so code mode can work here (git init and a first version)", cmdInit},
		"changes": {"/changes [SLOT]", "what a code slot changed that you haven't applied", codeCmd(session.CodeChanges)},
		"undo":    {"/undo [SLOT]", "take back a code slot's last change", codeCmd(session.CodeUndo)},
		"ask":     {"/ask QUESTION", "ask the guide how MachineFriends works (adds a guide slot)", nil},
		"system":  {"/system SLOT [TEXT|off]", "show or set a chat slot's system prompt", cmdSystem},
		"model":   {"/model [NAME]", "show or switch the model of the target slots", cmdModel},
		"params":  {"/params [SLOT]", "every setting: your value, the model default, what it does", cmdParams},
		"ctx":     {"/ctx", "context window use per slot", cmdCtx},
		"models":  {"/models", "installed Ollama models and which are loaded", cmdModels},
		"share":   {"/share on|off", "shared transcript: slots see each other's replies", cmdShare},
		"clear":   {"/clear [SLOT|all]", "clear conversations (default: all)", cmdClear},
		"history": {"/history [SLOT]", "show a slot's conversation", cmdHistory},
		"copy":    {"/copy [SLOT] [N|all]", "copy a reply as written (default: the last) or the whole conversation to the clipboard", cmdCopy},
		"view":    {"/view [single [SLOT]|split]", "one window with the slot you talk to, or all side by side (f3)", cmdView},
		"diff":    {"/diff [args]", "show git status and diff", func(_ *session.Session, a []string) bool { tools.ShowGitDiff(strings.Join(a, " ")); return false }},
		"tree":    {"/tree", "show the directory tree (3 levels)", func(*session.Session, []string) bool { ui.Say("  .\n"); printTree(".", "", 3); return false }},
		"exit":    {"/exit", "quit (also Ctrl-D)", func(*session.Session, []string) bool { return true }},

		// The work queue (see `machinefriends --help`).
		"submit":      {"/submit [flags] TASK", "queue a task for this project (--local-only, --compare a,b, --kind chat...)", queueCmd(cli.Submit)},
		"queue":       {"/queue [--all|--done] [--since 7d]", "show the work queue (ctrl-w in the full-screen view)", cmdQueue},
		"task":        {"/task ID [--log]", "a queued task: attempts, result, branch", queueCmd(cli.Show)},
		"cancel":      {"/cancel ID", "stop a queued or running task", queueCmd(cli.Cancel)},
		"retry":       {"/retry ID [--stronger]", "queue a task again", queueCmd(cli.Retry)},
		"answer":      {"/answer ID TEXT", "answer a task's question", queueCmd(cli.Answer)},
		"mark":        {"/mark ID good|bad", "say whether a task's result was right (for calibration)", queueCmd(cli.Mark)},
		"calibration": {"/calibration", "how well verdicts and confidence matched your decisions", queueCmd(cli.Calibration)},
		"apply":       {"/apply [ID|SLOT]", "copy a reviewed task's or a code slot's changes into your working tree", orCode(session.CodeApply, queueCmd(cli.Apply))},
		"discard":     {"/discard [ID|SLOT]", "throw a task's branch, or a code slot's worktree and conversation, away", orCode(session.CodeDiscard, queueCmd(cli.Discard))},
		"status":      {"/status", "worker, machine, cloud budget and queue", queueCmd(cli.Status)},
		"spend":       {"/spend", "cloud spending", queueCmd(cli.Spend)},
		"usage":       {"/usage [--since 7d]", "how well the Mac was used: free time worked, GPU, memory, tokens", queueCmd(cli.UsageCmd)},
	}
}

// queueCmd adapts a queue subcommand to a slash command.
func queueCmd(fn func(args []string) error) func(*session.Session, []string) bool {
	return func(_ *session.Session, args []string) bool {
		var exit cli.ExitError
		if err := fn(args); err != nil && !errors.As(err, &exit) { // an exit code is the task's outcome, already shown
			errorf("%v", err)
		}
		return false
	}
}

// codeModeNote explains, at the start, why a code slot can't work in this
// folder yet; "" when it can (or there is no code slot).
func codeModeNote(s *session.Session) string {
	for _, a := range s.Slots {
		if a.Mode == "code" {
			cwd, _ := os.Getwd()
			if _, err := queue.GitRoot(cwd); err != nil {
				return worker.NotAProject(cwd).Error()
			}
			return ""
		}
	}
	return ""
}

// cmdInit sets the current folder up as a git project for code mode.
func cmdInit(s *session.Session, _ []string) bool {
	cwd, _ := os.Getwd()
	did, err := worker.InitProject(cwd)
	if err != nil {
		errorf("%v", err)
		return false
	}
	ui.Say("  %s%s%s\n", ui.ColorGreen, did, ui.ColorReset)
	for _, a := range s.Slots {
		if a.Mode == "code" {
			ui.Say("  code mode is ready: send %s a message\n", a.Name)
			break
		}
	}
	return false
}

// codeSlot is the code slot a command is about: the one named, or the
// first target in code mode.
func codeSlot(s *session.Session, args []string) (*agent.Agent, bool) {
	if len(args) > 0 {
		if a := s.Slot(args[0]); a != nil && a.Mode == "code" {
			return a, true
		}
		return nil, false
	}
	for _, name := range s.Targets {
		if a := s.Slot(name); a != nil && a.Mode == "code" {
			return a, true
		}
	}
	return nil, false
}

// codeCmd runs fn on a code slot.
func codeCmd(fn func(*agent.Agent) error) func(*session.Session, []string) bool {
	return func(s *session.Session, args []string) bool {
		a, ok := codeSlot(s, args)
		if !ok {
			errorf("no code slot: name one, or /mode SLOT code")
			return false
		}
		if err := fn(a); err != nil {
			errorf("%v", err)
		}
		s.Save()
		return false
	}
}

// orCode runs fn on a code slot when the argument is one (or there is no
// argument and a target is in code mode), else the queue command.
func orCode(fn func(*agent.Agent) error, queued func(*session.Session, []string) bool) func(*session.Session, []string) bool {
	return func(s *session.Session, args []string) bool {
		if _, ok := codeSlot(s, args); ok {
			return codeCmd(fn)(s, args)
		}
		return queued(s, args)
	}
}

// showQueueView is set by the full-screen view so /queue opens its panel.
var showQueueView func() bool

func cmdQueue(_ *session.Session, args []string) bool {
	if showQueueView != nil && len(args) == 0 && showQueueView() {
		return false
	}
	if err := cli.Queue(args); err != nil {
		errorf("%v", err)
	}
	return false
}

func commandHelp() string {
	names := make([]string, 0, len(commands))
	for n := range commands {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, n := range names {
		c := commands[n]
		fmt.Fprintf(&b, "  %-26s %s\n", c.usage, c.help)
	}
	b.WriteString("\n  Messages go to the target slots (/use). Start with @name to pick slots for one\n")
	b.WriteString("  message: \"@main @hot explain channels\" or \"@all ...\". Ctrl-C cancels.\n")
	return b.String()
}

// completeCommand is the tab-completion function for slash commands. Each
// completion ends in a space so an argument can be typed straight away.
func completeCommand(line string) []string {
	if !strings.HasPrefix(line, "/") || strings.Contains(line, " ") {
		return nil
	}
	var out []string
	for n := range commands {
		if strings.HasPrefix("/"+n, line) {
			out = append(out, "/"+n+" ")
		}
	}
	sort.Strings(out)
	return out
}

// dispatch handles one line of input: a slash command or a message.
func dispatch(ctx context.Context, s *session.Session, line string) (quit bool, err error) {
	line = strings.TrimSpace(line)
	if line == "exit" || line == "quit" {
		return true, nil
	}
	if !strings.HasPrefix(line, "/") {
		return false, s.Send(ctx, line)
	}
	fields := strings.Fields(line[1:])
	if len(fields) == 0 {
		return false, nil
	}
	name := strings.ToLower(fields[0])
	if name == "quit" || name == "q" {
		name = "exit"
	}
	c, ok := commands[name]
	if !ok {
		ui.Say("  unknown command /%s (try /help)\n", name)
		return false, nil
	}
	if name == "ask" {
		return false, ask(ctx, s, strings.Join(fields[1:], " "))
	}
	quit = c.run(s, fields[1:])
	if name != "exit" && name != "help" {
		s.Save()
	}
	return quit, nil
}

func cmdHelp(*session.Session, []string) bool {
	ui.Say("%s", commandHelp())
	return false
}

func errorf(format string, args ...any) {
	ui.Say("  %s"+format+"%s\n", append(append([]any{ui.ColorRed}, args...), ui.ColorReset)...)
}

// slotArgs splits optional leading slot names (or "all") from the rest. With
// no slot names it uses the session's default targets.
func slotArgs(s *session.Session, args []string, isRest func(string) bool) ([]*agent.Agent, []string, error) {
	var names []string
	for len(args) > 0 && !isRest(args[0]) {
		names = append(names, args[0])
		args = args[1:]
	}
	if len(names) == 0 {
		names = s.Targets
	}
	slots, err := s.ResolveTargets(names)
	return slots, args, err
}

func cmdSlots(s *session.Session, _ []string) bool {
	targets := map[string]bool{}
	for _, t := range s.Targets {
		targets[strings.ToLower(t)] = true
	}
	for _, a := range s.Slots {
		mark := "  "
		if targets[strings.ToLower(a.Name)] {
			mark = ui.ColorGreen + "→ " + ui.ColorReset
		}
		ui.Say("%s%s%-10s%s %-34s %-5s %s  %s\n", mark, ui.ColorBold, a.Name, ui.ColorReset, a.Model, a.Mode,
			ctxBar(s.ContextTokens(a), a.NumCtx, 10), agent.ParamLine(a))
	}
	shared := "off"
	if s.Shared {
		shared = "on"
	}
	ui.Say("  %s→ = default target · shared transcript: %s%s\n", ui.ColorDim, shared, ui.ColorReset)
	return false
}

func cmdAdd(s *session.Session, args []string) bool {
	if len(args) < 2 {
		errorf("usage: /add NAME MODEL [key=value ...]")
		return false
	}
	settings, err := agent.ParseSettings(args[2:])
	if err != nil {
		errorf("%v", err)
		return false
	}
	a, err := s.AddSlot(args[0], args[1], s.Slots[0], settings)
	if err != nil {
		errorf("%v", err)
		return false
	}
	ui.Say("  added %s%s%s (%s, chat). Send to it with @%s, or /use %s\n", ui.ColorBold, a.Name, ui.ColorReset, a.Model, a.Name, a.Name)
	return false
}

func cmdFork(s *session.Session, args []string) bool {
	if len(args) < 2 {
		errorf("usage: /fork SLOT NEWNAME [key=value ...]")
		return false
	}
	settings, err := agent.ParseSettings(args[2:])
	if err != nil {
		errorf("%v", err)
		return false
	}
	a, err := s.ForkSlot(args[0], args[1], settings)
	if err != nil {
		errorf("%v", err)
		return false
	}
	ui.Say("  forked %s → %s%s%s with %d messages: %s\n", args[0], ui.ColorBold, a.Name, ui.ColorReset, len(a.Messages)-1, agent.ParamLine(a))
	return false
}

func cmdRemove(s *session.Session, args []string) bool {
	if len(args) != 1 {
		errorf("usage: /rm SLOT")
		return false
	}
	if err := s.RemoveSlot(args[0]); err != nil {
		errorf("%v", err)
		return false
	}
	ui.Say("  removed %s\n", args[0])
	return false
}

func cmdUse(s *session.Session, args []string) bool {
	if len(args) == 0 {
		ui.Say("  messages go to: %s\n", strings.Join(s.Targets, ", "))
		return false
	}
	slots, err := s.ResolveTargets(args)
	if err != nil {
		errorf("%v", err)
		return false
	}
	s.Targets = nil
	for _, a := range slots {
		s.Targets = append(s.Targets, a.Name)
	}
	ui.Say("  messages go to: %s\n", strings.Join(s.Targets, ", "))
	return false
}

func isSetting(arg string) bool { return strings.Contains(arg, "=") }

func cmdSet(s *session.Session, args []string) bool {
	slots, rest, err := slotArgs(s, args, isSetting)
	if err != nil {
		errorf("%v", err)
		return false
	}
	settings, err := agent.ParseSettings(rest)
	if err != nil || len(settings) == 0 {
		errorf("usage: /set [SLOT|all] key=value ... (keys: /params)")
		return false
	}
	for _, a := range slots {
		model := a.Model
		if err := agent.ApplySettings(a, settings); err != nil {
			errorf("%v", err)
			return false
		}
		if a.Model != model {
			go llm.FetchModelInfo(context.Background(), a.Model)
		}
		ui.Say("  %s%s%s: %s ctx %s\n", ui.ColorBold, a.Name, ui.ColorReset, agent.ParamLine(a), llm.Kilo(a.NumCtx))
	}
	warnReloads(s)
	return false
}

func cmdUnset(s *session.Session, args []string) bool {
	isKey := func(arg string) bool { _, ok := agent.LookupParam(arg); return ok || arg == "think" }
	slots, keys, err := slotArgs(s, args, isKey)
	if err != nil {
		errorf("%v", err)
		return false
	}
	if len(keys) == 0 {
		errorf("usage: /unset [SLOT|all] key ...")
		return false
	}
	for _, a := range slots {
		for _, k := range keys {
			if k == "think" {
				a.Think = ""
				continue
			}
			p, _ := agent.LookupParam(k)
			delete(a.Options, p.Name)
		}
		ui.Say("  %s%s%s: %s\n", ui.ColorBold, a.Name, ui.ColorReset, agent.ParamLine(a))
	}
	return false
}

func cmdMode(s *session.Session, args []string) bool {
	slots, rest, err := slotArgs(s, args, agent.IsMode)
	if err != nil || len(rest) != 1 {
		errorf("usage: /mode [SLOT] chat|guide|agent|code")
		return false
	}
	for _, a := range slots {
		a.Mode = rest[0]
		ui.Say("  %s is now in %s mode\n", a.Name, a.Mode)
		if a.Mode == "code" {
			cwd, _ := os.Getwd()
			if _, err := queue.GitRoot(cwd); err != nil {
				ui.Say("  %s%s%s\n", ui.ColorYellow, strings.ReplaceAll(worker.NotAProject(cwd).Error(), "\n", "\n  "), ui.ColorReset)
				continue
			}
			ui.Say("  it codes with you live in its own worktree (made with its first message): /changes, /apply, /undo, /discard\n")
		}
	}
	return false
}

func cmdSystem(s *session.Session, args []string) bool {
	if len(args) == 0 {
		errorf("usage: /system SLOT [text|off]")
		return false
	}
	a := s.Slot(args[0])
	if a == nil {
		errorf("no slot called %q", args[0])
		return false
	}
	text := strings.Join(args[1:], " ")
	switch {
	case text == "":
		if a.System == "" {
			ui.Say("  %s has no system prompt; the model's own default applies (chat mode)\n", a.Name)
		} else {
			ui.Say("  %s: %s\n", a.Name, a.System)
		}
	case text == "off":
		a.System = ""
		ui.Say("  %s: system prompt cleared\n", a.Name)
	default:
		a.System = text
		ui.Say("  %s: system prompt set (used in chat mode)\n", a.Name)
	}
	return false
}

func cmdModel(s *session.Session, args []string) bool {
	slots, _ := s.ResolveTargets(s.Targets)
	for _, a := range slots {
		if len(args) > 0 {
			a.Model = args[0]
			go llm.FetchModelInfo(context.Background(), a.Model)
		}
		ui.Say("  %s: %s\n", a.Name, a.Model)
	}
	return false
}

func cmdParams(s *session.Session, args []string) bool {
	slots := s.Slots
	if len(args) > 0 {
		var err error
		if slots, err = s.ResolveTargets(args); err != nil {
			errorf("%v", err)
			return false
		}
	}
	for _, a := range slots {
		info, err := llm.FetchModelInfo(context.Background(), a.Model)
		ui.Say("%s%s%s  %s", ui.ColorBold, a.Name, ui.ColorReset, a.Model)
		if err == nil {
			ui.Say("  %s%s %s %s%s", ui.ColorDim, info.Family, info.Size, info.Quant, ui.ColorReset)
			if info.ContextLength > 0 {
				ui.Say("%s, max context %s%s", ui.ColorDim, llm.Kilo(info.ContextLength), ui.ColorReset)
			}
		} else {
			ui.Say("  %s(model info unavailable: %v)%s", ui.ColorRed, err, ui.ColorReset)
		}
		ui.Say("\n  %-18s %-9s %-9s %s\n", "setting", "yours", "model", "what it does")
		ui.Say("  %-18s %-9s %-9s %s\n", "num_ctx (ctx)", llm.Kilo(a.NumCtx), "-", "context window in tokens; memory grows with it")
		think, can := "-", "no"
		if a.Think != "" {
			think = a.Think
		}
		if info.Thinking || config.IsBedrock(a.Model) {
			can = "can"
		}
		ui.Say("  %-18s %-9s %-9s %s\n", "think", think, can, "a reasoning model's thinking: shown dimmed (default), off (answers without; faster), hide (thinks, not shown)")
		for _, p := range agent.KnownParams {
			mine, model := "-", "-"
			if v, ok := a.Options[p.Name]; ok {
				mine = ui.ColorCyan + agent.FormatValue(v) + ui.ColorReset + strings.Repeat(" ", max(0, 9-len(agent.FormatValue(v))))
			} else {
				mine = fmt.Sprintf("%-9s", mine)
			}
			if v, ok := info.Params[p.Name]; ok {
				model = v
			}
			ui.Say("  %-18s %s %-9s %s%s%s\n", p.Name, mine, model, ui.ColorDim, p.Help, ui.ColorReset)
		}
		if a.Mode == "chat" && a.System != "" {
			ui.Say("  system prompt: %s\n", a.System)
		}
		ui.Say("\n")
	}
	warnReloads(s)
	return false
}

// warnReloads points out slots that share a model but not a context size:
// Ollama reloads the model whenever num_ctx changes, which is slow.
func warnReloads(s *session.Session) {
	ctxs := map[string]map[int]bool{}
	for _, a := range s.Slots {
		if ctxs[a.Model] == nil {
			ctxs[a.Model] = map[int]bool{}
		}
		ctxs[a.Model][a.NumCtx] = true
	}
	for model, sizes := range ctxs {
		if len(sizes) > 1 {
			ui.Say("  %snote: slots using %s have different ctx sizes; Ollama reloads the model each time ctx changes (watch \"load\" in the stats)%s\n",
				ui.ColorYellow, model, ui.ColorReset)
		}
	}
}

func ctxBar(used, total, width int) string {
	if total <= 0 {
		return ""
	}
	frac := float64(used) / float64(total)
	filled := min(width, int(frac*float64(width)+0.5))
	color := ui.ColorGreen
	if frac > 0.9 {
		color = ui.ColorRed
	} else if frac > 0.6 {
		color = ui.ColorYellow
	}
	return color + strings.Repeat("█", filled) + ui.ColorDim + strings.Repeat("░", width-filled) + ui.ColorReset +
		fmt.Sprintf(" %s/%s", llm.Kilo(used), llm.Kilo(total))
}

func cmdCtx(s *session.Session, _ []string) bool {
	for _, a := range s.Slots {
		msgs := a.Messages
		if s.Shared {
			msgs = session.SharedMessages(a, s.Log)
		}
		byRole := map[string]int{}
		for _, m := range msgs {
			byRole[m.Role] += llm.EstimateTokens(m)
		}
		ui.Say("%s%-10s%s %s\n", ui.ColorBold, a.Name, ui.ColorReset, ctxBar(s.ContextTokens(a), a.NumCtx, 20))
		ui.Say("  %s~%d system · ~%d user · ~%d assistant · ~%d tool  (%d messages)%s\n", ui.ColorDim,
			byRole["system"], byRole["user"], byRole["assistant"], byRole["tool"], len(msgs), ui.ColorReset)
		if st := a.LastStats; st.PromptTokens > 0 {
			ui.Say("  %slast call: %s%s\n", ui.ColorDim, st.Summary(), ui.ColorReset)
		}
		if info, ok := llm.CachedModelInfo(a.Model); ok && info.ContextLength > 0 {
			ui.Say("  %smodel supports up to %s tokens%s\n", ui.ColorDim, llm.Kilo(info.ContextLength), ui.ColorReset)
		}
	}
	if s.Shared {
		ui.Say("  %sshared transcript: %d messages (system prompts and estimates include it)%s\n", ui.ColorDim, len(s.Log), ui.ColorReset)
	}
	return false
}

func cmdModels(s *session.Session, _ []string) bool {
	models, err := llm.ListModels(context.Background())
	if err != nil {
		errorf("cannot list models: %v", err)
		return false
	}
	used := map[string][]string{}
	for _, a := range s.Slots {
		used[a.Model] = append(used[a.Model], a.Name)
	}
	for _, m := range models {
		loaded := ""
		if m.Loaded {
			loaded = fmt.Sprintf("%sloaded %.1f GB", ui.ColorGreen, float64(m.VRAM)/1e9)
			if m.LoadCtx > 0 {
				loaded += " ctx " + llm.Kilo(m.LoadCtx)
			}
			loaded += ui.ColorReset
		}
		slots := ""
		if names := used[m.Name]; len(names) > 0 {
			slots = ui.ColorCyan + "← " + strings.Join(names, ", ") + ui.ColorReset
		}
		ui.Say("  %-38s %6s %-7s %5.1f GB  %s %s\n", m.Name, m.Params, m.Quant, float64(m.Size)/1e9, loaded, slots)
	}
	return false
}

func cmdShare(s *session.Session, args []string) bool {
	if len(args) != 1 || (args[0] != "on" && args[0] != "off") {
		errorf("usage: /share on|off")
		return false
	}
	s.Mu.Lock()
	s.Shared = args[0] == "on"
	s.Log = nil
	s.Mu.Unlock()
	if s.Shared {
		ui.Say("  shared transcript on: chat slots now see one conversation, including each other's replies\n")
	} else {
		ui.Say("  shared transcript off: each slot uses its own history again\n")
	}
	return false
}

func cmdClear(s *session.Session, args []string) bool {
	slots := s.Slots
	if len(args) > 0 {
		var err error
		if slots, err = s.ResolveTargets(args); err != nil {
			errorf("%v", err)
			return false
		}
	}
	for _, a := range slots {
		a.Reset()
	}
	if len(args) == 0 || args[0] == "all" {
		s.Mu.Lock()
		s.Log = nil
		s.Mu.Unlock()
	}
	ui.Say("  cleared %d slot(s)\n", len(slots))
	return false
}

func cmdHistory(s *session.Session, args []string) bool {
	if s.Shared && len(args) == 0 {
		for i, e := range s.Log {
			ui.Say("  %3d %s%-9s%s %s\n", i+1, ui.ColorDim, e.From, ui.ColorReset, preview(e.Content))
		}
		if len(s.Log) == 0 {
			ui.Say("  shared transcript is empty\n")
		}
		return false
	}
	slots, _, err := slotArgs(s, args, func(string) bool { return false })
	if err != nil {
		errorf("%v", err)
		return false
	}
	for _, a := range slots {
		ui.Say("%s%s%s\n", ui.ColorBold, a.Name, ui.ColorReset)
		showHistory(a.Messages)
	}
	return false
}

func preview(content string) string {
	content = strings.Join(strings.Fields(content), " ")
	if r := []rune(content); len(r) > 100 {
		content = string(r[:100]) + "..."
	}
	return content
}

// printTree prints a directory tree, skipping .git and state directories.
func printTree(dir, prefix string, depth int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		ui.Say("  %s[error: %v]\n", prefix, err)
		return
	}
	var kept []os.DirEntry
	for _, e := range entries {
		if !tools.SkipDir(e.Name()) {
			kept = append(kept, e)
		}
	}
	for i, e := range kept {
		branch, next := "├── ", "│   "
		if i == len(kept)-1 {
			branch, next = "└── ", "    "
		}
		name := e.Name()
		if e.IsDir() {
			name += "/"
		}
		ui.Say("  %s%s%s\n", prefix, branch, name)
		if e.IsDir() && depth > 1 {
			printTree(filepath.Join(dir, e.Name()), prefix+next, depth-1)
		}
	}
}

// showHistory prints a one-line preview of each message in a conversation.
func showHistory(messages []llm.Message) {
	if len(messages) <= 1 {
		ui.Say("  no conversation yet\n")
		return
	}
	for i, m := range messages[1:] {
		role := m.Role
		content := m.Content
		if role == "user" && strings.HasPrefix(content, agent.ToolResultPrefix) {
			role = "tool"
			content = strings.TrimPrefix(content, agent.ToolResultPrefix)
		}
		if content == "" && len(m.ToolCalls) > 0 {
			var names []string
			for _, tc := range m.ToolCalls {
				names = append(names, tc.Function.Name)
			}
			content = "(tool calls: " + strings.Join(names, ", ") + ")"
		}
		ui.Say("  %3d %s%-9s%s %s\n", i+1, ui.ColorDim, role, ui.ColorReset, preview(content))
	}
}
