package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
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

// A task process: `machinefriends run-task ID --model SPEC` runs one stage of
// one task (see pipeline.go) and records the outcome in the queue. The worker
// starts it in its own process group so it can be cancelled as a unit.
//
// Agent tasks work in a git worktree of the project on branch mf/<id>, so
// the person's own checkout is never touched.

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
	if al := queue.AllowanceOf(t, cfg); al.USD > 0 {
		llm.CurrentAllowanceID, llm.CurrentAllowanceUSD = al.ID, al.USD
	}
	stage := t.CurrentStage()
	opts := roleOptions(spec, cfg, t, stage)
	fu.write(fmt.Sprintf("\n===== %s with %s (%s) at %s =====\n", stage, spec.Name, spec.Model, time.Now().Format(time.RFC3339)))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, time.Duration(cfg.Worker.TaskMinutes)*time.Minute)
	defer cancel()

	attempt := queue.Attempt{Model: spec.Name, Role: stage, Started: time.Now()}
	if t.Kind != queue.KindCommand {
		attempt.Options = opts
	}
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

	if t.Kind == queue.KindAgent && stage != queue.StageExecute {
		os.Chdir(t.Project) // read-only stages see the project as it is
	}
	var res stageResult
	switch {
	case t.Kind == queue.KindCommand:
		res = runCommandTask(ctx, t, fu)
	case stage == queue.StageUnderstand:
		res = runUnderstand(ctx, t, spec, cfg, opts, onStats)
	case stage == queue.StageConfirm:
		res = runConfirm(ctx, t, spec, cfg, opts, onStats)
	case stage == queue.StageEvaluate && t.Kind == queue.KindData && t.Contract != nil && t.Contract.Mode == "per_item":
		res = runEvaluateItems(ctx, t, spec, cfg, opts, onStats)
	case stage == queue.StageEvaluate:
		res = runEvaluate(ctx, t, spec, cfg, opts, onStats)
	case t.Kind == queue.KindData:
		res = runDataTask(ctx, t, spec, opts, onStats, fu)
	case t.Kind == queue.KindChat:
		res = runChatTask(ctx, t, spec, opts, onStats)
	default:
		res = runAgentTask(ctx, t, spec, cfg, opts, onStats)
	}
	outcome, summary := res.outcome, res.summary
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
		apply := res.apply
		if outcome != res.outcome {
			apply = nil // overridden: cancel or pause
		}
		if a := t.LastAttempt(); a != nil {
			a.Ended, a.Outcome, a.Summary = time.Now(), outcome, summary
			a.InTok, a.OutTok, a.Cost = usage.in, usage.out, usage.cost
			a.Options = llm.SentOptions(spec.Model, a.Options) // what the model really got
		}
		t.PID, t.Control = 0, ""
		if apply != nil {
			apply(t)
		} else {
			applyOutcome(t, outcome, summary, spec, cfg)
		}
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
		if t.MayAssume() && len(t.Assumptions) < 2 {
			assume(t, summary) // understood again, on the most cautious reading
			return
		}
		t.Status, t.Note = queue.StatusNeedsInput, summary
	case "paused":
		t.Status, t.Note = queue.StatusQueued, "paused: "+summary
	case "cancelled":
		t.Status = queue.StatusCancelled
	case "blocked":
		// Something only the person can fix; retrying wouldn't help.
		t.Status, t.Note = queue.StatusBlocked, summary
	case "budget":
		if cfg, _ := config.Load(); queue.AllowanceOf(t, cfg).USD > 0 {
			// Its own allowance is spent: the scheduler sees that, and more
			// allowance (machinefriends ok) lets it use the cloud again.
			t.Status, t.Note = queue.StatusQueued, "its cloud allowance is spent; local only"
			break
		}
		// Don't try the cloud again today: the scheduler checks CloudAfter.
		t.Status, t.Note = queue.StatusQueued, "cloud budget reached; local only until tomorrow"
		t.CloudAfter = llm.StartOfDay().Add(24 * time.Hour)
	case "unavailable":
		// The model can't be used now; another one gets the task.
		t.Status, t.Note = queue.StatusQueued, spec.Name+" unavailable: "+ui.TruncRunes(summary, 160)
	case "timeout":
		// A task that keeps running out of time shouldn't run forever, and a
		// command has no stronger model to move to.
		switch {
		case tooManyFailures(t, cfg):
			t.Status, t.Note = queue.StatusFailed, fmt.Sprintf("%s (%d attempts)", summary, failedAttempts(t))
			return
		case t.Kind == queue.KindCommand:
			t.Status, t.Note = queue.StatusQueued, "retrying after: "+summary
			return
		}
		fallthrough
	case "escalate", "stuck":
		// Needs a stronger model. If there is none, a person has to look.
		t.MinStrength = max(t.MinStrength, spec.Strength+1)
		if t.MinStrength > MaxStrengthFor(cfg, t) {
			t.Status, t.Note = queue.StatusBlocked, "no model this task may use is strong enough: "+summary
		} else {
			t.Status, t.Note = queue.StatusQueued, fmt.Sprintf("needs strength %d+: %s", t.MinStrength, summary)
		}
	default: // failed, crashed
		if tooManyFailures(t, cfg) {
			t.Status, t.Note = queue.StatusFailed, summary
		} else {
			t.Status, t.Note = queue.StatusQueued, "retrying after: "+summary
		}
	}
}

// failedAttempts counts the attempts that failed, crashed or ran out of time.
func failedAttempts(t *queue.Task) int {
	n := 0
	for _, a := range t.Attempts {
		switch a.Outcome {
		case "failed", "crashed", "timeout":
			n++
		}
	}
	return n
}

func tooManyFailures(t *queue.Task, cfg config.Config) bool {
	return failedAttempts(t) >= max(1, cfg.Worker.MaxAttempts)
}

func runChatTask(ctx context.Context, t *queue.Task, spec config.ModelSpec, opts map[string]any, onStats func(llm.Stats)) stageResult {
	a := roleAgent(spec, opts, 1)
	a.OnStats = onStats
	ui.Current.SlotBegin(a.Name, "execute · "+agent.Header(a), t.Prompt)
	reply, err := a.Call(ctx, []llm.Message{{Role: "user", Content: executeInstruction(t)}}, nil, true)
	if err != nil {
		return plain(errorOutcome(ctx, err))
	}
	answer := strings.TrimSpace(agent.ReThink.ReplaceAllString(reply.Content, ""))
	return stageResult{"executed", ui.TruncRunes(answer, 200), func(t *queue.Task) {
		t.Result, t.Executor = answer, spec.Name
		t.Stage, t.Status, t.Note = queue.StageEvaluate, queue.StatusQueued, "answered by "+spec.Name+"; next: evaluate"
	}}
}

func runCommandTask(ctx context.Context, t *queue.Task, fu *fileUI) stageResult {
	if len(t.Command) == 0 {
		return plain("failed", "no command given")
	}
	report := filepath.Join(queue.TaskDir(t.ID), "report.json")
	os.Remove(report) // a report from an earlier attempt says nothing about this one
	cmd := exec.CommandContext(ctx, t.Command[0], t.Command[1:]...)
	cmd.Dir = t.Project
	// MF_SOURCE and MF_PRIORITY make the tasks it submits count as its own
	// work: same priority, same fair share.
	cmd.Env = append(os.Environ(), "MF_TASK_ID="+t.ID, "MF_TASK_DIR="+queue.TaskDir(t.ID), "MF_REPORT="+report,
		"MF_SOURCE="+queue.SourceOf(t), "MF_PRIORITY="+strconv.Itoa(t.Priority))
	// MF_CLOUD_OK: the person gave its standing order money for cloud models
	// (machinefriends ok NAME USD), so a chore that keeps its data local by
	// default may let its tasks use the cloud.
	if cfg, err := config.Load(); err == nil {
		if al := queue.AllowanceOf(t, cfg); al.USD > 0 && strings.HasPrefix(al.ID, "standing:") {
			cmd.Env = append(cmd.Env, fmt.Sprintf("MF_CLOUD_OK=%.2f", al.USD))
		}
	}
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
		return plain(errorOutcome(ctx, ctx.Err()))
	}
	if err != nil {
		return plain("failed", err.Error())
	}
	r, ok := readReport(report)
	if !ok {
		return stageResult{"done", "command finished", func(t *queue.Task) {
			t.Status, t.Note, t.Result = queue.StatusDone, "", "command finished"
			// Exiting 0 only says the command didn't crash: it may have done
			// nothing (paused, nothing to do). Commands that can tell say so
			// in $MF_REPORT.
			t.Verdict, t.Confidence = queue.VerdictUncertain, 0.5
			t.Evidence = []string{"exit status 0: " + strings.Join(t.Command, " "),
				"the command did not report what it did (it can write $MF_REPORT)"}
		}}
	}
	return stageResult{"done", ui.TruncRunes(r.Summary, 200), func(t *queue.Task) {
		t.Status, t.Note, t.Result = queue.StatusDone, "", r.Summary
		t.Verdict, t.Confidence = r.Verdict, r.Confidence
		t.Evidence = append([]string{"reported by the command"}, r.Evidence...)
		if r.Remaining != nil {
			t.Backlog = &queue.Backlog{Remaining: max(0, *r.Remaining), Done: r.Done, Unit: r.Unit}
		}
		t.Next = r.Next
		t.NoProgress = r.Progress != nil && !*r.Progress
		if r.Verdict == queue.VerdictRejected {
			t.Status, t.Note = queue.StatusFailed, r.Summary
		}
	}}
}

// commandReport is what a command may write to $MF_REPORT about its own
// work, so its verdict says more than "it exited 0".
type commandReport struct {
	Verdict    string   `json:"verdict"`    // accepted, uncertain or rejected
	Confidence float64  `json:"confidence"` // 0 to 1
	Summary    string   `json:"summary"`
	Evidence   []string `json:"evidence"`
	// How much is left: a standing order's progress towards its goal.
	Remaining *int   `json:"remaining"`
	Done      int    `json:"done"`
	Unit      string `json:"unit"`
	// "now" or a task ID: queue the standing order's next run straight
	// away (after that task has finished) instead of after its interval.
	Next string `json:"next"`
	// false: this run made no progress (stuck, or nothing to do), so the
	// standing order waits longer before the next one.
	Progress *bool `json:"progress"`
}

func readReport(path string) (commandReport, bool) {
	var r commandReport
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &r) != nil {
		return r, false
	}
	switch r.Verdict {
	case queue.VerdictAccepted, queue.VerdictUncertain, queue.VerdictRejected:
	default:
		r.Verdict = queue.VerdictUncertain
	}
	r.Confidence = clampConfidence(r.Confidence)
	if r.Summary == "" {
		r.Summary = "command finished"
	}
	return r, true
}

// agentFor makes an unattended slot for a model spec.
func agentFor(spec config.ModelSpec, maxTurns int) *agent.Agent {
	a := agent.NewAgent(spec.Model, spec.Ctx)
	a.Name = spec.Name
	a.MaxTurns = maxTurns
	a.Stream = true
	a.Unattended = true
	a.Think = spec.Think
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

func runAgentTask(ctx context.Context, t *queue.Task, spec config.ModelSpec, cfg config.Config, opts map[string]any, onStats func(llm.Stats)) stageResult {
	wt, err := PrepareWorktree(t)
	if err != nil {
		return plain("failed", err.Error())
	}
	if err := os.Chdir(wt); err != nil {
		return plain("failed", err.Error())
	}
	w, err := tools.OpenWorktree(t.Project, wt)
	if err != nil {
		return plain("failed", err.Error())
	}
	startTip, _ := w.Git("rev-parse", "HEAD")
	startTip = strings.TrimSpace(startTip)
	pc := queue.LoadProjectConfig(t.Project)
	if cfg.Sandbox {
		switch tools.SandboxState() {
		case tools.SandboxMissing:
			return plain("blocked", "the sandbox is on but sandbox-exec can't be used on this Mac, so the task's commands would run unconfined; "+
				"nothing was run. Fix sandbox-exec, or set \"sandbox\": false in "+config.Path()+" to run tasks without one")
		case tools.SandboxNested:
			ui.Say("  already inside a sandbox: commands run confined by it, without a second one\n")
		default:
			sb, err := taskSandbox(t, wt, w, cfg, pc)
			if err != nil {
				return plain("failed", err.Error())
			}
			sb.DenyPorts = sandboxDenyPorts(cfg, pc)
			sb.PassEnv = pc.PassEnv
			tools.Current = sb
			defer func() { tools.Current = nil }()
			ui.Say("  commands run in a sandbox (writes only to the worktree, network %s)\n",
				map[bool]string{true: "allowed by the project", false: "only to this machine"}[tools.Current.Network])
		}
	}

	if err := projectSetup(ctx, wt, pc); err != nil {
		return plain("failed", err.Error())
	}

	a := roleAgent(spec, opts, cfg.Worker.MaxTurns)
	a.OnStats = onStats
	a.Extra = unattendedPrompt(t, cfg)
	test := pc.TestCommand(t.Project)
	a.ExecArgv = true // no shell: arguments are never expanded
	a.AllowExec = func(cmd string) (bool, string) {
		if _, why := tools.UnattendedCommand(cmd, allowedCommands(cfg, pc)); why != "" {
			return false, why + ". Allowed: " + strings.Join(allowedCommands(cfg, pc), ", ")
		}
		return true, ""
	}
	if test != "" {
		a.Verify = func(ctx context.Context) (string, bool) {
			ui.Say("  [check] %s\n", test)
			r := tools.ExecTimeout(ctx, test, pc.CheckTimeout())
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
	instruction := executeInstruction(t)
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
		return plain("escalate", escalate.Reason)
	case errors.Is(runErr, errPaused):
		data, _ := json.Marshal(a.Messages)
		os.WriteFile(convPath, data, 0644)
		return plain("paused", "machine busy; the conversation is saved and will resume")
	case errors.Is(runErr, agent.ErrMaxTurns), errors.Is(runErr, agent.ErrNoProgress):
		resetWorktree(t, startTip)
		os.Remove(convPath)
		return plain("stuck", runErr.Error())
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
		return plain(out, sum)
	}
	os.Remove(convPath)

	committed, err := commitWork(t, spec, a.DoneSummary)
	RemoveWorktree(t)
	if err != nil {
		return plain("failed", "could not commit the work: "+err.Error())
	}
	summary := a.DoneSummary
	if !committed && t.Rounds["revise"] == 0 {
		summary += " (no file changes)"
	}
	checks := "none"
	if test != "" {
		checks = "passed" // Run only finishes once Verify passes
	}
	return stageResult{"executed", summary, func(t *queue.Task) {
		t.Result, t.Executor, t.Checks = summary, spec.Name, checks
		t.Stage, t.Status, t.Note = queue.StageEvaluate, queue.StatusQueued, "done by "+spec.Name+"; next: evaluate"
	}}
}

// projectSetup runs the project's setup command once per worktree (e.g. to
// install dependencies), before any model is called, in the task's sandbox
// plus the project's setup_writable folders. A marker under the
// worktree's state folder, which is never committed and survives
// resetWorktree, records that it has run.
func projectSetup(ctx context.Context, wt string, pc queue.ProjectConfig) error {
	if pc.Setup == "" {
		return nil
	}
	// The marker is in the worktree, which the task's code can change: go
	// through a root, so a symlink can't make the worker write elsewhere.
	root, err := os.OpenRoot(wt)
	if err != nil {
		return err
	}
	defer root.Close()
	marker := filepath.Join(config.StateDir, "setup-done")
	if _, err := root.Stat(marker); err == nil {
		return nil
	}
	extra, err := pc.SetupWritablePaths()
	if err != nil {
		return err
	}
	ui.Say("  [setup] %s\n", pc.Setup)
	// Only setup gets the extra folders: a copy of the task's sandbox, so the
	// model's commands and the check that follow keep the narrower one.
	r := tools.ExecIn(ctx, tools.Current.WithWritable(extra...), pc.Setup, pc.SetupTimeout())
	if !r.OK {
		ui.Say("%s\n", r.Output)
		return fmt.Errorf("setup failed (%s): %s", pc.Setup, lastLines(r.Output, 5))
	}
	if err := root.MkdirAll(config.StateDir, 0755); err != nil {
		return err
	}
	return root.WriteFile(marker, []byte(pc.Setup+"\n"), 0644)
}

// lastLines keeps the end of a command's output, where errors usually are.
func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " / ")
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
	baseCommit, _ := tools.RunGit(root, "rev-parse", branch)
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
	w, err := tools.OpenWorktree(t.Project, queue.WorktreeDir(t.ID))
	if err != nil {
		ui.Say("  can't reset the worktree: %v\n", err)
		return
	}
	if tip == "" {
		tip = t.Base
	}
	if tip != "" {
		w.Git("reset", "--hard", tip)
	}
	w.Git("clean", "-fdq", "-e", config.StateDir)
}

func RemoveWorktree(t *queue.Task) {
	defer removeCache(t.ID)
	root, err := queue.GitRoot(t.Project)
	if err != nil {
		return
	}
	os.Chdir(t.Project)
	tools.RunGit(root, "worktree", "remove", "--force", queue.WorktreeDir(t.ID))
	tools.RunGit(root, "worktree", "prune")
}

// taskSandbox is the sandbox for the task's commands in worktree w.
func taskSandbox(t *queue.Task, wt string, w *tools.Worktree, cfg config.Config, pc queue.ProjectConfig) (*tools.Sandbox, error) {
	cache := queue.CacheDir(t.ID)
	if err := os.MkdirAll(cache, 0755); err != nil {
		return nil, err
	}
	sb := tools.TaskSandbox(wt, cache, config.Home(), pc.Network)
	sb.DenyWrite = []string{w.CommonDir} // even when the project is somewhere writable, like /tmp
	// git status and diff read the repository; setup's folders (a package
	// store) are read by the installed packages' links.
	sb.Readable = append(sb.Readable, w.CommonDir)
	global, err := config.ExpandFolders("sandbox_readable", cfg.SandboxReadable)
	if err != nil {
		return nil, err
	}
	sb.Readable = append(sb.Readable, global...)
	for _, f := range []func() ([]string, error){pc.ReadablePaths, pc.SetupWritablePaths} {
		dirs, err := f()
		if err != nil {
			return nil, fmt.Errorf(".machinefriends.json: %w", err)
		}
		sb.Readable = append(sb.Readable, dirs...)
	}
	writable, err := pc.WritablePaths()
	if err != nil {
		return nil, fmt.Errorf(".machinefriends.json: %w", err)
	}
	sb.Writable = append(sb.Writable, writable...)
	return sb, nil
}

// removeCache removes a task's cache folder. Go leaves module files
// read-only; make the folders writable first (not following symlinks).
func removeCache(id string) {
	dir := queue.CacheDir(id)
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			os.Chmod(p, 0755)
		}
		return nil
	})
	os.RemoveAll(dir)
}

// sandboxDenyPorts are the ports a task's commands may not connect to:
// Ollama's (its API can pull and push models, a way to the internet even
// without network access), the config's and the project's.
func sandboxDenyPorts(cfg config.Config, pc queue.ProjectConfig) []int {
	ports := []int{11434}
	if u, err := url.Parse(llm.OllamaURL()); err == nil {
		if p, err := strconv.Atoi(u.Port()); err == nil && p != 11434 {
			ports = append(ports, p)
		}
	}
	return append(append(ports, cfg.SandboxDenyPorts...), pc.DenyPorts...)
}

// gitlinkIn returns the first path in `git diff --raw -z` output whose new
// mode is a gitlink (a submodule), or "".
func gitlinkIn(raw string) string {
	fields := strings.Split(raw, "\x00")
	for i := 0; i+1 < len(fields); i++ {
		if !strings.HasPrefix(fields[i], ":") {
			continue
		}
		meta := strings.Fields(fields[i]) // :old new sha sha status
		if len(meta) >= 5 && meta[1] == "160000" {
			return fields[i+1]
		}
		if len(meta) >= 5 && (meta[4][0] == 'R' || meta[4][0] == 'C') {
			i++ // two paths
		}
		i++
	}
	return ""
}

// commitWork commits the worktree's changes to the task's branch. It
// returns false when there was nothing to commit.
func commitWork(t *queue.Task, spec config.ModelSpec, summary string) (bool, error) {
	w, err := tools.OpenWorktree(t.Project, queue.WorktreeDir(t.ID))
	if err != nil {
		return false, err
	}
	if _, err := w.Git("add", "-A", "--", ".", ":!"+config.StateDir); err != nil {
		return false, err
	}
	// A nested repository would be committed as a submodule, and git would
	// read its config: refuse it.
	if raw, err := w.Git("diff", "--cached", "--raw", "-z", "--ignore-submodules=none"); err != nil {
		return false, err
	} else if path := gitlinkIn(raw); path != "" {
		w.Git("reset", "-q")
		return false, fmt.Errorf("the change adds a nested git repository (%s); not committed", path)
	}
	if out, _ := w.Git("diff", "--cached", "--name-only"); strings.TrimSpace(out) == "" {
		return false, nil
	}
	msg := fmt.Sprintf("mf: %s\n\n%s\n\nTask: %s\nModel: %s (%s)", t.Title, summary, t.ID, spec.Name, spec.Model)
	if _, err := w.Git("-c", "user.name=MachineFriends", "-c", "user.email=machinefriends@localhost",
		"commit", "-q", "-m", msg); err != nil {
		return false, err
	}
	return true, nil
}
