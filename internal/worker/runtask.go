package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/baldur/machinefriends/internal/agent"
	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/llm"
	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/tools"
	"github.com/baldur/machinefriends/internal/ui"
)

// A task process: `machinefriends run-task ID --model SPEC` does one attempt
// at one task and records the outcome in the queue. The worker starts it in
// its own process group so it can be cancelled as a unit.
//
// Agent tasks work in a git worktree of the project on branch mf/<id>, so
// the person's own checkout is never touched. Before working, the model
// assesses the task and may accept it, split it, ask for a stronger model,
// or ask a question.

var errPaused = errors.New("paused")
var errCancelled = errors.New("cancelled")

// fileUI is the UI for a task process: output goes to the task log, the
// last action shows as the task's progress, and questions get "no".
type fileUI struct {
	mu       sync.Mutex
	f        *os.File
	taskID   string
	lastSave time.Time
	action   string
	turn     int
	tokens   int
}

func (u *fileUI) write(s string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.f.WriteString(ui.StripANSI(s))
}

func (u *fileUI) Print(s string) {
	u.write(s)
	if line := strings.TrimSpace(ui.StripANSI(s)); strings.HasPrefix(line, "[") || strings.HasPrefix(line, "✓") || strings.HasPrefix(line, "✗") || strings.HasPrefix(line, "↑") {
		u.progress(agent.FirstLine(line), 0)
	}
}
func (u *fileUI) Route(string)                          {}
func (u *fileUI) SlotBegin(slot, header, prompt string) { u.write("\n── " + header + " ──\n") }
func (u *fileUI) SlotText(slot, s string)               { u.write(s) }
func (u *fileUI) SlotStatus(slot, s string)             {}
func (u *fileUI) SlotEnd(slot, summary string)          { u.write("\n" + summary + "\n") }
func (u *fileUI) SlotStats(slot string, st llm.Stats) {
	u.write("  · " + st.Summary() + "\n")
	u.progress("", st.PromptTokens+st.OutputTokens)
}
func (u *fileUI) Confirm(prompt string) bool {
	u.write(prompt + " -> no (unattended)\n")
	return false
}

// progress records what the task is doing, at most once a second.
func (u *fileUI) progress(action string, tokens int) {
	u.mu.Lock()
	if action != "" {
		u.action = action
	}
	if tokens > 0 {
		u.tokens = tokens
		u.turn++
	}
	if time.Since(u.lastSave) < time.Second {
		u.mu.Unlock()
		return
	}
	u.lastSave = time.Now()
	p := queue.Progress{Turn: u.turn, Action: u.action, Tokens: u.tokens, Updated: time.Now()}
	u.mu.Unlock()
	queue.Update(u.taskID, func(t *queue.Task) error { t.Progress = p; return nil })
}

// RunTask is the entry point of a task process.
func RunTask(id, specName string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	t, err := queue.Read(id)
	if err != nil {
		return err
	}
	spec, ok := cfg.Spec(specName)
	if !ok {
		spec = config.ModelSpec{Name: specName, Model: specName, Strength: 1, Ctx: 32768}
	}
	if err := os.MkdirAll(queue.TaskDir(id), 0755); err != nil {
		return err
	}
	logf, err := os.OpenFile(queue.TaskLog(id), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	defer logf.Close()
	fu := &fileUI{f: logf, taskID: id}
	ui.Current = fu
	llm.CurrentTaskID = id
	fu.write(fmt.Sprintf("\n===== attempt with %s (%s) at %s =====\n", spec.Name, spec.Model, time.Now().Format(time.RFC3339)))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, time.Duration(cfg.Worker.TaskMinutes)*time.Minute)
	defer cancel()

	attempt := queue.Attempt{Model: spec.Name, Started: time.Now()}
	if _, err := queue.Update(id, func(t *queue.Task) error {
		if t.Control == "cancel" || t.Finished() || (t.Status != queue.StatusRunning && t.Status != queue.StatusQueued) {
			return fmt.Errorf("task %s is %s; not starting", id, t.Status)
		}
		t.Status, t.Note, t.PID = queue.StatusRunning, "", os.Getpid()
		t.Attempts = append(t.Attempts, attempt)
		return nil
	}); err != nil {
		return err
	}
	var usage struct {
		sync.Mutex
		in, out int
		cost    float64
	}
	onStats := func(st llm.Stats) {
		usage.Lock()
		usage.in += st.PromptTokens
		usage.out += st.OutputTokens
		usage.cost += st.Cost
		usage.Unlock()
	}

	var outcome, summary string
	switch t.Kind {
	case queue.KindChat:
		outcome, summary = runChatTask(ctx, t, spec, onStats)
	case queue.KindCommand:
		outcome, summary = runCommandTask(ctx, t, fu)
	default:
		outcome, summary = runAgentTask(ctx, t, spec, cfg, onStats)
	}
	fu.write(fmt.Sprintf("\n===== outcome: %s: %s =====\n", outcome, summary))
	if outcome == "unavailable" {
		markUnavailable(spec.Name, ui.TruncRunes(summary, 200))
	}

	final, err := queue.Update(id, func(t *queue.Task) error {
		switch {
		case t.Control == "cancel":
			// A cancel wins over whatever the attempt was doing.
			outcome, summary = "cancelled", "cancelled"
		case outcome == "cancelled":
			// Stopped by a signal (logout, shutdown) without a cancel: that is
			// an interruption, not a decision to drop the task.
			outcome, summary = "paused", "interrupted; will resume"
		}
		if a := t.LastAttempt(); a != nil {
			a.Ended, a.Outcome, a.Summary = time.Now(), outcome, summary
			a.InTok, a.OutTok, a.Cost = usage.in, usage.out, usage.cost
		}
		t.PID, t.Control = 0, ""
		applyOutcome(t, outcome, summary, spec, cfg)
		return nil
	})
	if final != nil {
		switch final.Status {
		case queue.StatusCancelled, queue.StatusFailed, queue.StatusBlocked:
			RemoveWorktree(final)
		}
	}
	return err
}

// applyOutcome turns an attempt's outcome into the task's next state.
func applyOutcome(t *queue.Task, outcome, summary string, spec config.ModelSpec, cfg config.Config) {
	switch outcome {
	case "review", "done":
		t.Status, t.Result = outcome, summary
	case "split":
		t.Status, t.Note = queue.StatusSplit, summary
	case "clarify":
		t.Status, t.Note = queue.StatusNeedsInput, summary
	case "paused":
		t.Status, t.Note = queue.StatusQueued, "paused: "+summary
	case "cancelled":
		t.Status = queue.StatusCancelled
	case "budget":
		// Don't try the cloud again today: the scheduler checks CloudAfter.
		t.Status, t.Note = queue.StatusQueued, "cloud budget reached; local only until tomorrow"
		t.CloudAfter = llm.StartOfDay().Add(24 * time.Hour)
	case "unavailable":
		// The model can't be used now; another one gets the task.
		t.Status, t.Note = queue.StatusQueued, spec.Name+" unavailable: "+ui.TruncRunes(summary, 160)
	case "escalate", "stuck", "timeout":
		// Needs a stronger model. If there is none, a person has to look.
		t.MinStrength = max(t.MinStrength, spec.Strength+1)
		t.Assessed = false
		if t.MinStrength > cfg.MaxStrength() {
			t.Status, t.Note = queue.StatusBlocked, "no model strong enough is configured: "+summary
		} else {
			t.Status, t.Note = queue.StatusQueued, fmt.Sprintf("needs strength %d+: %s", t.MinStrength, summary)
		}
	default: // failed, crashed
		failures := 0
		for _, a := range t.Attempts {
			if a.Outcome == "failed" || a.Outcome == "crashed" {
				failures++
			}
		}
		if failures >= cfg.Worker.MaxAttempts {
			t.Status, t.Note = queue.StatusFailed, summary
		} else {
			t.Status, t.Note = queue.StatusQueued, "retrying after: "+summary
		}
	}
}

func runChatTask(ctx context.Context, t *queue.Task, spec config.ModelSpec, onStats func(llm.Stats)) (string, string) {
	a := agentFor(spec, 1)
	a.OnStats = onStats
	ui.Current.SlotBegin(a.Name, agent.Header(a), t.Prompt)
	reply, err := a.Call(ctx, []llm.Message{{Role: "user", Content: t.Prompt}}, nil, true)
	if err != nil {
		return errorOutcome(ctx, err)
	}
	return "done", strings.TrimSpace(agent.ReThink.ReplaceAllString(reply.Content, ""))
}

func runCommandTask(ctx context.Context, t *queue.Task, fu *fileUI) (string, string) {
	if len(t.Command) == 0 {
		return "failed", "no command given"
	}
	cmd := exec.CommandContext(ctx, t.Command[0], t.Command[1:]...)
	cmd.Dir = t.Project
	cmd.Stdout, cmd.Stderr = fu.f, fu.f
	tools.SetProcessGroup(cmd)
	cmd.WaitDelay = 5 * time.Second
	done := make(chan struct{})
	go func() { // the worker may ask us to stop between its checks
		tick := time.NewTicker(2 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				if cur, err := queue.Read(t.ID); err == nil && cur.Control == "cancel" && cmd.Process != nil {
					syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
				}
			}
		}
	}()
	fu.progress("running "+strings.Join(t.Command, " "), 0)
	err := cmd.Run()
	close(done)
	if ctx.Err() != nil {
		return errorOutcome(ctx, ctx.Err())
	}
	if err != nil {
		return "failed", err.Error()
	}
	return "done", "command finished"
}

// agentFor makes an unattended slot for a model spec.
func agentFor(spec config.ModelSpec, maxTurns int) *agent.Agent {
	a := agent.NewAgent(spec.Model, spec.Ctx)
	a.Name = spec.Name
	a.MaxTurns = maxTurns
	a.Stream = true
	a.Unattended = true
	for k, v := range spec.Options {
		a.Options[k] = v
	}
	if a.NumCtx == 0 {
		a.NumCtx = 32768
	}
	return a
}

func errorOutcome(ctx context.Context, err error) (string, string) {
	switch {
	case errors.Is(err, errPaused):
		return "paused", "machine busy"
	case errors.Is(err, errCancelled), errors.Is(err, context.Canceled):
		return "cancelled", "stopped"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout", "ran out of time"
	case errors.Is(err, llm.ErrBudget):
		return "budget", err.Error()
	case isUnavailableError(err):
		return "unavailable", err.Error()
	}
	return "failed", err.Error()
}

func runAgentTask(ctx context.Context, t *queue.Task, spec config.ModelSpec, cfg config.Config, onStats func(llm.Stats)) (string, string) {
	wt, err := PrepareWorktree(t)
	if err != nil {
		return "failed", err.Error()
	}
	if err := os.Chdir(wt); err != nil {
		return "failed", err.Error()
	}
	startTip, _ := tools.RunGit(wt, "rev-parse", "HEAD")
	startTip = strings.TrimSpace(startTip)

	if !t.Assessed {
		decision, err := assess(ctx, t, spec, cfg, onStats)
		if err != nil {
			return errorOutcome(ctx, err)
		}
		switch decision.Decision {
		case "split":
			if depth(t) < 2 && len(decision.Subtasks) >= 2 {
				ids, err := splitTask(t, decision.Subtasks)
				if err != nil {
					return "failed", err.Error()
				}
				RemoveWorktree(t)
				return "split", fmt.Sprintf("split into %d tasks: %s", len(ids), strings.Join(ids, ", "))
			}
		case "escalate":
			RemoveWorktree(t)
			return "escalate", decision.Reason
		case "clarify":
			RemoveWorktree(t)
			q := decision.Question
			if q == "" {
				q = decision.Reason
			}
			return "clarify", q
		}
		queue.Update(t.ID, func(t *queue.Task) error { t.Assessed = true; return nil })
	}

	a := agentFor(spec, cfg.Worker.MaxTurns)
	a.OnStats = onStats
	a.Extra = unattendedPrompt(t, cfg)
	pc := queue.LoadProjectConfig(t.Project)
	a.ExecArgv = true // no shell: arguments are never expanded
	a.AllowExec = func(cmd string) (bool, string) {
		if _, why := tools.UnattendedCommand(cmd, allowedCommands(cfg, pc)); why != "" {
			return false, why + ". Allowed: " + strings.Join(allowedCommands(cfg, pc), ", ")
		}
		return true, ""
	}
	if test := pc.TestCommand(t.Project); test != "" {
		a.Verify = func(ctx context.Context) (string, bool) {
			ui.Say("  [check] %s\n", test)
			r := tools.Exec(ctx, test)
			if r.OK {
				ui.Say("  %s✓ checks pass%s\n", ui.ColorGreen, ui.ColorReset)
			} else {
				ui.Say("  %s✗ checks fail%s\n", ui.ColorRed, ui.ColorReset)
			}
			return "$ " + test + "\n" + r.Output, r.OK
		}
	}
	a.BeforeTurn = func() error {
		cur, err := queue.Read(t.ID)
		if err != nil {
			return err
		}
		switch cur.Control {
		case "pause":
			return errPaused
		case "cancel":
			return errCancelled
		}
		return nil
	}

	// Resume a paused conversation, or start a new one.
	convPath := filepath.Join(queue.TaskDir(t.ID), "conversation.json")
	instruction := t.Prompt
	if data, err := os.ReadFile(convPath); err == nil && json.Unmarshal(data, &a.Messages) == nil && len(a.Messages) > 1 {
		instruction = "You were paused and are now resuming, possibly as a different model. Check the current state of the files, then continue the task."
		for _, m := range a.Messages {
			if m.Role == "user" || m.Role == "assistant" {
				for _, act := range func() []agent.Action { acts, _ := agent.ParseActions(m.Content); return acts }() {
					if act.Kind == "read" || act.Kind == "write" || act.Kind == "edit" {
						a.MarkSeen(act.Path)
					}
				}
			}
		}
	}
	ui.Current.SlotBegin(a.Name, agent.Header(a), t.Prompt)
	runErr := a.Run(ctx, instruction)

	var escalate *agent.EscalateError
	switch {
	case errors.As(runErr, &escalate):
		resetWorktree(t, startTip)
		os.Remove(convPath)
		return "escalate", escalate.Reason
	case errors.Is(runErr, errPaused):
		data, _ := json.Marshal(a.Messages)
		os.WriteFile(convPath, data, 0644)
		return "paused", "machine busy; the conversation is saved and will resume"
	case errors.Is(runErr, agent.ErrMaxTurns), errors.Is(runErr, agent.ErrNoProgress):
		resetWorktree(t, startTip)
		os.Remove(convPath)
		return "stuck", runErr.Error()
	case runErr != nil:
		out, sum := errorOutcome(ctx, runErr)
		switch out {
		case "timeout":
			resetWorktree(t, startTip)
			os.Remove(convPath)
		case "cancelled", "budget", "unavailable":
			// Keep the work so far: a signal is treated as a pause, and the
			// next model continues after a budget or availability problem.
			data, _ := json.Marshal(a.Messages)
			os.WriteFile(convPath, data, 0644)
		}
		return out, sum
	}
	os.Remove(convPath)

	committed, err := commitWork(t, spec, a.DoneSummary)
	RemoveWorktree(t)
	if err != nil {
		return "failed", "could not commit the work: " + err.Error()
	}
	if !committed {
		return "done", a.DoneSummary + " (no file changes)"
	}
	return "review", a.DoneSummary
}

func unattendedPrompt(t *queue.Task, cfg config.Config) string {
	pc := queue.LoadProjectConfig(t.Project)
	var b strings.Builder
	b.WriteString("UNATTENDED TASK\n")
	b.WriteString("You are working alone on a queued task; nobody can answer questions until you finish. ")
	b.WriteString("You are in a separate git worktree (a copy of the project on its own branch), so nothing you do affects anyone until a person reviews it.\n")
	b.WriteString("- Commands you may run: " + strings.Join(allowedCommands(cfg, pc), ", ") + ". They run without a shell: one command per <exec>, no &&, |, > or globs, and only paths inside the project. Others are refused.\n")
	b.WriteString("- If the task turns out too big, unclear, or beyond what you can do reliably, stop with <escalate>why</escalate> instead of guessing. That is a good outcome, not a failure.\n")
	b.WriteString("- Do not commit; your changes are committed for review when you finish with <done>.\n")
	if test := pc.TestCommand(t.Project); test != "" {
		b.WriteString("- <done> only counts once `" + test + "` passes; it is run for you when you finish.\n")
	}
	if t.Parent != "" {
		if p, err := queue.Read(t.Parent); err == nil {
			b.WriteString("- This is one part of a larger task. Do only this part. The larger task: " + p.Prompt + "\n")
		}
	}
	return b.String()
}

func allowedCommands(cfg config.Config, pc queue.ProjectConfig) []string {
	return append(append(append([]string(nil), tools.SafeCommands...), cfg.ExecAllow...), pc.Exec...)
}

// --- assessment ---

type assessment struct {
	Decision   string   `json:"decision"`
	Confidence float64  `json:"confidence"`
	Reason     string   `json:"reason"`
	Subtasks   []string `json:"subtasks"`
	Question   string   `json:"question"`
}

var reJSONObject = regexp.MustCompile(`(?s)\{.*\}`)

// assess asks the model whether it should take the task on. Models tend to
// be over-eager, so the prompt makes declining a respectable answer and a
// low-confidence accept counts as an escalation.
func assess(ctx context.Context, t *queue.Task, spec config.ModelSpec, cfg config.Config, onStats func(llm.Stats)) (assessment, error) {
	var b strings.Builder
	b.WriteString("You are deciding whether to take on a coding task. Do NOT do the task now.\n\n")
	fmt.Fprintf(&b, "You are %q, capability %d on a scale of 1 to %d. Stronger models are available for harder work", spec.Name, spec.Strength, cfg.MaxStrength())
	b.WriteString(", so handing a task up is a good, normal outcome.\n\n")
	b.WriteString(agent.EnvironmentInfo() + "\n")
	if data, err := os.ReadFile(agent.AgentsFile); err == nil {
		b.WriteString("\nAGENTS.md (start):\n" + tools.TruncateMiddle(string(data), 1500) + "\n")
	}
	if t.Parent != "" {
		if p, err := queue.Read(t.Parent); err == nil {
			b.WriteString("\nThis task is one part of a larger one: " + p.Prompt + "\n")
		}
	}
	b.WriteString("\nTASK:\n" + t.Prompt + "\n\n")
	b.WriteString(`Reply with JSON only:
{"decision": "accept" | "split" | "escalate" | "clarify",
 "confidence": 0.0 to 1.0,
 "reason": "one sentence",
 "subtasks": ["..."],
 "question": "..."}

- accept: you are confident you can finish it in about 20 tool steps and check it works.
- split: it has several separable parts. Give 2 to 6 subtasks, in order; together they must do the whole task, each must make sense on its own.
- escalate: it needs more knowledge, care or reasoning than you can reliably give.
- clarify: a sensible developer could not start without an answer. Put it in "question".`)

	a := agentFor(spec, 1)
	a.OnStats = onStats
	ui.Current.SlotBegin(a.Name, "assessment by "+spec.Name, t.Prompt)
	reply, err := a.Call(ctx, []llm.Message{{Role: "user", Content: b.String()}}, nil, true)
	if err != nil {
		return assessment{}, err
	}
	d := parseAssessment(reply.Content)
	ui.Current.Print(fmt.Sprintf("\nassessment: %s (confidence %.2f): %s\n", d.Decision, d.Confidence, d.Reason))
	return d, nil
}

func parseAssessment(reply string) assessment {
	reply = agent.ReThink.ReplaceAllString(reply, "")
	var d assessment
	if m := reJSONObject.FindString(reply); m == "" || json.Unmarshal([]byte(m), &d) != nil {
		return assessment{Decision: "accept", Confidence: 0.5, Reason: "the model's assessment could not be read"}
	}
	d.Decision = strings.ToLower(strings.TrimSpace(d.Decision))
	switch d.Decision {
	case "accept", "split", "escalate", "clarify":
	default:
		d.Decision = "accept"
	}
	if d.Decision == "accept" && d.Confidence > 0 && d.Confidence < 0.4 {
		d.Decision = "escalate"
		d.Reason = fmt.Sprintf("low confidence (%.2f): %s", d.Confidence, d.Reason)
	}
	return d
}

func depth(t *queue.Task) int {
	n := 0
	for id := t.Parent; id != "" && n < 10; n++ {
		p, err := queue.Read(id)
		if err != nil {
			break
		}
		id = p.Parent
	}
	return n
}

// splitTask queues the subtasks as a chain: each starts from the previous
// one's branch, so the last branch holds all of the work.
func splitTask(t *queue.Task, parts []string) ([]string, error) {
	var ids []string
	prev := t.After
	for i, p := range parts {
		child := &queue.Task{
			Prompt: p, Title: fmt.Sprintf("%s (%d/%d)", queue.TitleFrom(p), i+1, len(parts)),
			Project: t.Project, Kind: queue.KindAgent, Priority: t.Priority, Cloud: t.Cloud,
			Model: t.Model, Parent: t.ID, After: prev,
		}
		if err := queue.Add(child); err != nil {
			return ids, err
		}
		ids = append(ids, child.ID)
		prev = child.ID
	}
	_, err := queue.Update(t.ID, func(t *queue.Task) error { t.Children = ids; return nil })
	return ids, err
}

// --- worktrees ---

// PrepareWorktree creates (or reuses) the task's worktree on branch
// mf/<id>, based on the task it waits for or the project's HEAD.
func PrepareWorktree(t *queue.Task) (string, error) {
	wt := queue.WorktreeDir(t.ID)
	if _, err := os.Stat(filepath.Join(wt, ".git")); err == nil {
		return wt, nil
	}
	root, err := queue.GitRoot(t.Project)
	if err != nil {
		return "", fmt.Errorf("%s: %w", t.Project, err)
	}
	base := "HEAD"
	if t.After != "" {
		if dep, err := queue.Read(t.After); err == nil && dep.Branch != "" {
			if _, err := tools.RunGit(root, "rev-parse", "--verify", "--quiet", dep.Branch); err == nil {
				base = dep.Branch // even a part with no changes carries the earlier parts' work
			}
		}
	}
	branch := "mf/" + t.ID
	if _, err := tools.RunGit(root, "rev-parse", "--verify", "--quiet", branch); err == nil {
		// The branch exists from an earlier attempt: start from it again.
		if _, err := tools.RunGit(root, "worktree", "add", wt, branch); err != nil {
			return "", err
		}
	} else if _, err := tools.RunGit(root, "worktree", "add", "-b", branch, wt, base); err != nil {
		return "", err
	}
	baseCommit, _ := tools.RunGit(wt, "rev-parse", "HEAD")
	_, err = queue.Update(t.ID, func(t *queue.Task) error {
		t.Branch = branch
		if t.Base == "" {
			t.Base = strings.TrimSpace(baseCommit)
		}
		return nil
	})
	t.Branch = branch
	if t.Base == "" {
		t.Base = strings.TrimSpace(baseCommit)
	}
	return wt, err
}

// resetWorktree throws away a failed attempt's changes, back to where this
// attempt started (a re-run of a reviewed task keeps the reviewed commit).
func resetWorktree(t *queue.Task, tip string) {
	wt := queue.WorktreeDir(t.ID)
	if tip == "" {
		tip = t.Base
	}
	if tip != "" {
		tools.RunGit(wt, "reset", "--hard", tip)
	}
	tools.RunGit(wt, "clean", "-fdq", "-e", config.StateDir)
}

func RemoveWorktree(t *queue.Task) {
	root, err := queue.GitRoot(t.Project)
	if err != nil {
		return
	}
	os.Chdir(t.Project)
	tools.RunGit(root, "worktree", "remove", "--force", queue.WorktreeDir(t.ID))
	tools.RunGit(root, "worktree", "prune")
}

// commitWork commits the worktree's changes to the task's branch. It
// returns false when there was nothing to commit.
func commitWork(t *queue.Task, spec config.ModelSpec, summary string) (bool, error) {
	wt := queue.WorktreeDir(t.ID)
	if _, err := tools.RunGit(wt, "add", "-A", "--", ".", ":!"+config.StateDir); err != nil {
		return false, err
	}
	if out, _ := tools.RunGit(wt, "diff", "--cached", "--name-only"); strings.TrimSpace(out) == "" {
		return false, nil
	}
	msg := fmt.Sprintf("mf: %s\n\n%s\n\nTask: %s\nModel: %s (%s)", t.Title, summary, t.ID, spec.Name, spec.Model)
	if _, err := tools.RunGit(wt, "-c", "user.name=MachineFriends", "-c", "user.email=machinefriends@localhost",
		"commit", "-q", "-m", msg); err != nil {
		return false, err
	}
	return true, nil
}
