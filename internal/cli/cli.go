package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mattn/go-isatty"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/llm"
	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/tools"
	"github.com/baldur/machinefriends/internal/ui"
	"github.com/baldur/machinefriends/internal/worker"
)

// Subcommands for the work queue. Any project on the machine can hand work
// to MachineFriends with `machinefriends submit`.

var Subcommands = map[string]func(args []string) error{
	"submit":       Submit,
	"queue":        Queue,
	"ls":           Queue,
	"show":         Show,
	"mark":         Mark,
	"calibration":  Calibration,
	"wait":         Wait,
	"cancel":       Cancel,
	"retry":        Retry,
	"answer":       Answer,
	"apply":        Apply,
	"discard":      Discard,
	"status":       Status,
	"spend":        Spend,
	"usage":        UsageCmd,
	"chore":        Chore,
	"capabilities": CapabilitiesCmd,
	"lease":        Lease,
	"worker":       cliWorker,
	"run-task":     cliRunTask,
}

const QueueHelp = `work queue:
  machinefriends submit [flags] "task"   queue a task for the current project
      --project DIR      project folder (default: current directory)
      --title TEXT       short title (default: from the task)
      --priority N       higher runs first (default 0)
      --local-only       never send this task to a cloud model
      --cloud-ok         may use cloud models even if the project says no
      --model NAME       pin a model (a name from config.json, or a model id)
      --compare A,B      send the same task to several models, one task each
      --kind KIND        agent (default: changes code), chat (an answer),
                         data (works on --input files) or command (run what
                         follows --, when the machine is free)
      --input PATH       a file or folder for a data task (copied; repeatable)
      --schema S         per-item result fields for a data task, e.g.
                         'label=cat|dog|bird|none,people=number' or JSON
      --after ID         start from the branch of an earlier task
      --rigor LEVEL      standard (default: understand, confirm, execute, evaluate),
                         quick (no confirm step) or thorough (a second evaluator
                         must agree; data tasks get a second model's pass)
      --set ROLE.K=V     a sampling setting for one role, e.g. --set execute.temp=0.9
                         (roles: understand, confirm, execute, evaluate; repeatable)
      --wait             wait for the verdict, then print the task (exit code below)
      --json             print the task as JSON on stdout, at once (with --wait: the
                         result); messages go to stderr. See docs/clients.md
      --timeout MIN      with --wait: give up waiting after this many minutes
      a task of "-" reads it from stdin
  machinefriends wait ID [--json] [--timeout MIN]   wait for a task's verdict
      exit codes: 0 accepted, 3 rejected, 4 uncertain, 5 needs input (answer it),
      6 failed/blocked/cancelled, 7 timed out
  machinefriends queue [--all|--done] [--since 7d]
                                         list tasks (finished ones from the last day;
                                         --all everything, --done finished results only)
  machinefriends show ID [--log|--json]  contract, verdict and evidence, attempts, result
  machinefriends mark ID good|bad        say whether a result was right (apply and
                                         discard count as good and bad by themselves)
  machinefriends calibration             how well verdicts and confidence matched
                                         those decisions, per confidence and model
  machinefriends cancel ID               stop a task
  machinefriends retry ID [--stronger|--strength N]  run it again, optionally with a stronger model
  machinefriends answer ID "text"        answer a task's question and queue it again
  machinefriends apply ID                apply a reviewed task's changes to the project (uncommitted);
                                         for a data task, run the project's "apply" command on its results
  machinefriends discard ID              throw a task's branch away
  machinefriends status                  worker, machine, budget and queue at a glance
  machinefriends spend                   cloud spending
  machinefriends usage [--since 24h]     how well the Mac was used: free time worked, GPU,
                                         memory, tokens, estimated memory bandwidth
  machinefriends worker install          run the worker in the background from now on and at login
  machinefriends worker [--once]         run the worker in this terminal instead
  machinefriends worker restart|uninstall
  machinefriends chore add PATH          run a chore (a project with a "chore" block in its
                                         .machinefriends.json) as a standing order
  machinefriends chore [list|on|off|remove NAME]

for other programs (docs/clients.md):
  machinefriends capabilities [--json]   what this installation offers, and whether the worker runs
  machinefriends lease [flags] -- CMD    wait for a turn on the machine, run CMD, end the turn on exit
      --memory 8G        memory CMD needs (models are unloaded to make room)
      --minutes N        stop CMD after this long (default 30)
      --now              don't wait for you to step away, only for the running local task
      --priority N       higher goes first (default $MF_PRIORITY or 0)
      --source NAME      who it counts against in fair shares (default $MF_SOURCE or lease:CMD)
      --wait-max MIN     give up (exit 7) if no turn comes within this long
      --report FILE      write the outcome as JSON
      exit code: CMD's own; 8 no worker running (CMD not run), 6 ended before its
      turn, 7 no turn within --wait-max or CMD hit --minutes
`

func Submit(args []string) error {
	t := &queue.Task{}
	var compare []string
	project := "."
	var words []string
	needsValue := map[string]bool{"--project": true, "--title": true, "--priority": true, "--model": true,
		"--compare": true, "--kind": true, "--after": true, "--rigor": true, "--set": true, "--timeout": true,
		"--input": true, "--schema": true}
	var inputs []string
	wait, asJSON, timeout := false, false, time.Duration(0)
	priorityGiven := false
	for i := 0; i < len(args); i++ {
		if needsValue[args[i]] && i+1 >= len(args) {
			return fmt.Errorf("%s needs a value", args[i])
		}
		next := func() string {
			i++
			return args[i]
		}
		switch args[i] {
		case "--project":
			project = next()
		case "--title":
			t.Title = next()
		case "--priority":
			n, err := strconv.Atoi(next())
			if err != nil {
				return errors.New("--priority needs a number")
			}
			t.Priority, priorityGiven = n, true
		case "--local-only":
			t.Cloud = "never"
		case "--cloud-ok":
			t.Cloud = "allow"
		case "--model":
			t.Model = next()
		case "--compare":
			compare = strings.Split(next(), ",")
		case "--kind":
			t.Kind = next()
		case "--rigor":
			t.Rigor = next()
			if t.Rigor != "quick" && t.Rigor != "standard" && t.Rigor != "thorough" {
				return fmt.Errorf("--rigor is quick, standard or thorough, got %q", t.Rigor)
			}
		case "--input":
			inputs = append(inputs, next())
		case "--schema":
			schema, err := parseSchema(next())
			if err != nil {
				return err
			}
			t.Schema = schema
		case "--set":
			if err := parseRoleSetting(t, next()); err != nil {
				return err
			}
		case "--wait":
			wait = true
		case "--json":
			asJSON = true
		case "--timeout":
			d, err := time.ParseDuration(next() + "m")
			if err != nil {
				return errors.New("--timeout needs minutes")
			}
			timeout = d
		case "--after":
			ref, err := queue.Find(next())
			if err != nil {
				return err
			}
			t.After = ref.ID
		case "--":
			t.Command = args[i+1:]
			i = len(args)
		default:
			if strings.HasPrefix(args[i], "--") {
				return fmt.Errorf("unknown flag %s", args[i])
			}
			words = append(words, args[i])
		}
	}
	// Submitted from a running command (a chore's tick): the task is that
	// command's work, with its priority and its share of machine time.
	t.Source = os.Getenv("MF_SOURCE")
	if p, err := strconv.Atoi(os.Getenv("MF_PRIORITY")); err == nil && !priorityGiven {
		t.Priority = p
	}
	prompt := strings.Join(words, " ")
	if prompt == "-" || (prompt == "" && len(t.Command) == 0 && !isatty.IsTerminal(os.Stdin.Fd())) {
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
		prompt = strings.TrimSpace(string(data))
	}
	abs, err := filepath.Abs(project)
	if err != nil {
		return err
	}
	if t.Kind == "" && (len(inputs) > 0 || len(t.Schema) > 0) {
		t.Kind = queue.KindData
	}
	switch t.Kind {
	case queue.KindData:
		if len(inputs) == 0 {
			return errors.New("data tasks need files: --input FILE_OR_FOLDER (repeatable)")
		}
	case "", queue.KindAgent:
		t.Kind = queue.KindAgent
		root, err := queue.GitRoot(abs)
		if err != nil {
			return fmt.Errorf("agent tasks need a git repository: %w", err)
		}
		abs = root
	case queue.KindChat:
	case queue.KindCommand:
		if len(t.Command) == 0 {
			return errors.New("command tasks need the command after --")
		}
		if prompt == "" {
			prompt = strings.Join(t.Command, " ")
		}
	default:
		return fmt.Errorf("unknown kind %q (agent, chat, data or command)", t.Kind)
	}
	if prompt == "" {
		return errors.New("what should be done? give the task as an argument or on stdin")
	}
	t.Prompt, t.Project = prompt, abs
	if t.Model == "" {
		t.Model = queue.LoadProjectConfig(abs).Model
	}
	cfg, _ := config.Load()
	for _, name := range append(compare, t.Model) {
		if name != "" {
			if _, ok := cfg.Spec(name); !ok && !strings.Contains(name, ":") {
				return fmt.Errorf("unknown model %q (see %s)", name, config.Path())
			}
		}
	}

	say := func(format string, args ...any) {
		if asJSON {
			fmt.Fprintf(os.Stderr, format, args...)
		} else {
			ui.Say(format, args...)
		}
	}
	if len(inputs) > 0 {
		if t.Kind != queue.KindData {
			return errors.New("--input is for data tasks (--kind data)")
		}
		if len(compare) > 0 {
			return errors.New("--compare doesn't take --input yet; use --rigor thorough for a second model's pass")
		}
		t.ID = queue.NewTaskID()
		n, err := copyInputs(t, inputs)
		if err != nil {
			os.RemoveAll(queue.TaskDir(t.ID))
			return err
		}
		say("copied %d input file(s)\n", n)
	}
	var ids []string
	if len(compare) > 0 {
		group := queue.NewTaskID()
		for _, m := range compare {
			c := *t
			c.ID, c.Model, c.Group, c.Assessed = "", strings.TrimSpace(m), group, true
			c.Title = queue.TitleFrom(prompt) + " [" + c.Model + "]"
			if err := queue.Add(&c); err != nil {
				return err
			}
			say("queued %s on %s\n", c.ID, c.Model)
			ids = append(ids, c.ID)
		}
	} else {
		if err := queue.Add(t); err != nil {
			return err
		}
		say("queued %s: %s\n", t.ID, t.Title)
		ids = append(ids, t.ID)
	}
	if _, alive := worker.ReadWorkerState(); !alive {
		say("%s\n", "note: no worker is running; start one with `machinefriends worker`")
	}
	if !wait {
		if asJSON {
			for _, id := range ids {
				if t, err := queue.Read(id); err == nil {
					printJSON(t)
				}
			}
		}
		return nil
	}
	worst := 0
	for _, id := range ids {
		err := finishWait(id, asJSON, timeout)
		var ee ExitError
		switch {
		case errors.As(err, &ee):
			worst = max(worst, ee.Code)
		case err != nil:
			return err
		}
	}
	if worst > 0 {
		return ExitError{worst}
	}
	return nil
}

// QueueHeader is the column header for TaskLine.
func QueueHeader() string {
	return fmt.Sprintf("%s%-16s %-11s %-13s %-9s %-12s %4s %7s  %s%s", ui.ColorDim, "ID", "STATUS", "MODEL", "PROJECT", "CREATED", "AGE", "COST", "TITLE / NOTE", ui.ColorReset)
}

// When is a date and time short enough for a listing: "Dec  7 19:39" this
// year, "2025-12-07" before.
func When(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	if t.Year() != time.Now().Year() {
		return t.Format("2006-01-02")
	}
	return t.Format("Jan _2 15:04")
}

func age(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

func statusColor(s string) string {
	switch s {
	case queue.StatusRunning:
		return ui.ColorCyan
	case queue.StatusReview, queue.StatusDone:
		return ui.ColorGreen
	case queue.StatusFailed, queue.StatusBlocked:
		return ui.ColorRed
	case queue.StatusNeedsInput, queue.StatusSplit:
		return ui.ColorYellow
	}
	return ui.ColorDim
}

// TaskLine is one row of the queue listing.
func TaskLine(t *queue.Task) string {
	model := t.Model
	if a := t.LastAttempt(); a != nil {
		model = a.Model
	}
	if model == "" {
		model = "-"
	}
	detail := t.Note
	if !settled(t) && t.Kind != queue.KindCommand {
		detail = t.CurrentStage() + " · " + detail
	}
	if t.Status == queue.StatusRunning && t.Progress.Action != "" {
		detail = fmt.Sprintf("%s · turn %d · %s", t.CurrentStage(), t.Progress.Turn, t.Progress.Action)
	}
	if (t.Status == queue.StatusReview || t.Status == queue.StatusDone) && t.Result != "" {
		detail = t.Result
	}
	if t.Verdict != "" {
		detail = fmt.Sprintf("%s%s %.2f%s%s · %s", verdictColor(t.Verdict), t.Verdict, t.Confidence, ui.ColorReset, ui.ColorDim, detail)
	}
	cost := ""
	if c := t.Cost(); c > 0 {
		cost = llm.FormatUSD(c)
	}
	indent := ""
	if t.Parent != "" {
		indent = "↳ "
	}
	return fmt.Sprintf("%-16s %s%-11s%s %-13s %-9s %-12s %4s %7s  %s%s %s%s%s",
		t.ID, statusColor(t.Status), t.Status, ui.ColorReset, ui.TruncRunes(model, 13), ui.TruncRunes(filepath.Base(t.Project), 9),
		When(t.Created), age(t.Created), cost, indent, ui.TruncRunes(t.Title, 40), ui.ColorDim, ui.TruncRunes(detail, 70), ui.ColorReset)
}

// VisibleTasks returns unfinished tasks and ones finished in the last day.
func VisibleTasks(all bool) []*queue.Task {
	tasks, _ := queue.List()
	var out []*queue.Task
	for _, t := range tasks {
		if all || !t.Finished() || time.Since(t.Updated) < 24*time.Hour {
			out = append(out, t)
		}
	}
	return out
}

func Queue(args []string) error {
	var all, done bool
	var since time.Duration
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--all":
			all = true
		case "--done":
			done, all = true, true
		case "--since":
			if i+1 >= len(args) {
				return errors.New("--since needs a duration, e.g. 7d or 12h")
			}
			i++
			d, err := parseSince(args[i])
			if err != nil {
				return err
			}
			since, all = d, true
		default:
			return fmt.Errorf("unknown flag %s (queue [--all] [--done] [--since 7d])", args[i])
		}
	}
	tasks := filterTasks(VisibleTasks(all), done, since, time.Now())
	if len(tasks) == 0 {
		ui.Say("%s\n", "no tasks to show")
		return nil
	}
	ui.Say("%s\n", QueueHeader())
	for _, t := range tasks {
		ui.Say("%s\n", TaskLine(t))
	}
	return nil
}

// filterTasks keeps finished tasks only (done) and tasks updated within
// since (0: any time).
func filterTasks(tasks []*queue.Task, done bool, since time.Duration, now time.Time) []*queue.Task {
	var out []*queue.Task
	for _, t := range tasks {
		if done && t.Status != queue.StatusDone && t.Status != queue.StatusReview {
			continue
		}
		if since > 0 && now.Sub(t.Updated) > since {
			continue
		}
		out = append(out, t)
	}
	return out
}

// parseSince reads 7d, 12h or 30m.
func parseSince(s string) (time.Duration, error) {
	if n, ok := strings.CutSuffix(s, "d"); ok {
		days, err := strconv.Atoi(n)
		if err != nil || days <= 0 {
			return 0, fmt.Errorf("--since %q: use e.g. 7d, 12h or 30m", s)
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("--since %q: use e.g. 7d, 12h or 30m", s)
	}
	return d, nil
}

func Show(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: machinefriends show ID [--log|--json]")
	}
	t, err := queue.Find(args[0])
	if err != nil {
		return err
	}
	if len(args) > 1 && args[1] == "--json" {
		printJSON(t)
		return nil
	}
	ui.Say("%s", describeTask(t))
	if len(args) > 1 && args[1] == "--log" {
		data, _ := os.ReadFile(queue.TaskLog(t.ID))
		ui.Say("\n%s── log ──%s\n%s", ui.ColorDim, ui.ColorReset, data)
	} else if data, err := os.ReadFile(queue.TaskLog(t.ID)); err == nil {
		lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
		ui.Say("\n%s── last lines of the log (show %s --log for all) ──%s\n%s\n", ui.ColorDim, t.ID, ui.ColorReset,
			strings.Join(lines[max(0, len(lines)-15):], "\n"))
	}
	return nil
}

// describeTask is the full text view of a task, used by `show` and /task.
func describeTask(t *queue.Task) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s%s%s  %s%s%s\n", ui.ColorBold, t.Title, ui.ColorReset, statusColor(t.Status), t.Status, ui.ColorReset)
	fmt.Fprintf(&b, "  id %s · %s · project %s · priority %d\n", t.ID, t.Kind, t.Project, t.Priority)
	fmt.Fprintf(&b, "  created %s (%s ago) · last changed %s\n", When(t.Created), age(t.Created), When(t.Updated))
	if t.Note != "" {
		fmt.Fprintf(&b, "  note: %s\n", t.Note)
	}
	if t.MinStrength > 0 || t.Model != "" || t.Cloud != "" {
		fmt.Fprintf(&b, "  needs strength %d · model %q · cloud %q\n", t.MinStrength, t.Model, t.Cloud)
	}
	if t.Parent != "" {
		fmt.Fprintf(&b, "  part of %s\n", t.Parent)
	}
	if t.After != "" {
		fmt.Fprintf(&b, "  builds on %s\n", t.After)
	}
	if len(t.Children) > 0 {
		fmt.Fprintf(&b, "  parts: %s\n", strings.Join(t.Children, ", "))
	}
	fmt.Fprintf(&b, "\n%s\n", tools.Indent(t.Prompt, "  "))
	b.WriteString(pipelineText(t))
	if len(t.Attempts) > 0 {
		b.WriteString("\n  attempts:\n")
		for i, a := range t.Attempts {
			dur := ""
			if !a.Ended.IsZero() {
				dur = a.Ended.Sub(a.Started).Round(time.Second).String()
			}
			fmt.Fprintf(&b, "  %d. %-10s %-13s %-10s %6s %6d in %6d out %s  %s\n", i+1, a.Role, a.Model, a.Outcome, dur, a.InTok, a.OutTok,
				llm.FormatUSD(a.Cost), ui.TruncRunes(a.Summary, 70))
		}
	}
	if t.Result != "" {
		fmt.Fprintf(&b, "\n  result:\n%s\n", tools.Indent(t.Result, "    "))
	}
	if t.Branch != "" && t.Base != "" {
		if out, err := tools.RunGit(t.Project, "diff", "--stat", t.Base+".."+t.Branch); err == nil && strings.TrimSpace(out) != "" {
			fmt.Fprintf(&b, "\n  branch %s:\n%s", t.Branch, tools.Indent(out, "    "))
			fmt.Fprintf(&b, "  see the diff: git -C %s diff %s..%s\n", t.Project, short(t.Base), t.Branch)
		}
	}
	return b.String()
}

func short(sha string) string {
	if len(sha) > 10 {
		return sha[:10]
	}
	return sha
}

func Cancel(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: machinefriends cancel ID")
	}
	t, err := queue.Find(args[0])
	if err != nil {
		return err
	}
	msg, err := cancelTask(t)
	ui.Say("%s\n", msg)
	return err
}

func cancelTask(t *queue.Task) (string, error) {
	for _, c := range t.Children {
		if ct, err := queue.Read(c); err == nil && !ct.Finished() {
			cancelTask(ct)
		}
	}
	cur, err := queue.Update(t.ID, func(t *queue.Task) error {
		if t.Finished() {
			return nil
		}
		// Control also stops a run the worker is just starting.
		t.Control = "cancel"
		if t.Status != queue.StatusRunning {
			t.Status, t.Note = queue.StatusCancelled, "cancelled"
		}
		return nil
	})
	if cur != nil && cur.Status == queue.StatusRunning {
		return "asked " + t.ID + " to stop (the worker stops it within a few seconds)", err
	}
	return "cancelled " + t.ID, err
}

func Retry(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: machinefriends retry ID [--stronger]")
	}
	t, err := queue.Find(args[0])
	if err != nil {
		return err
	}
	if t.Kind == queue.KindLease {
		return errors.New("a lease belongs to the program that asked for it; it can't be retried")
	}
	stronger, strength := false, 0
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "--stronger":
			stronger = true
		case "--strength":
			if i+1 >= len(args) {
				return errors.New("--strength needs a number")
			}
			n, err := strconv.Atoi(args[i+1])
			if err != nil || n < 1 {
				return errors.New("--strength needs a number from 1")
			}
			strength = n
			i++
		default:
			return fmt.Errorf("unknown option %s", args[i])
		}
	}
	t, err = retryTask(t, stronger)
	if err == nil && strength > 0 {
		t, err = queue.Update(t.ID, func(t *queue.Task) error { t.MinStrength, t.Assessed = strength, false; return nil })
	}
	if err == nil {
		ui.Say("queued %s again (needs strength %d)\n", t.ID, max(1, t.MinStrength))
	}
	return err
}

func retryTask(t *queue.Task, stronger bool) (*queue.Task, error) {
	return queue.Update(t.ID, func(t *queue.Task) error {
		if t.Status == queue.StatusRunning || t.Status == queue.StatusSplit {
			return fmt.Errorf("it is %s; cancel it first", t.Status)
		}
		t.Status, t.Note, t.Control = queue.StatusQueued, "retry requested", ""
		// Do the task again against the same contract (or understand it
		// first if there is none), and judge it afresh.
		t.Stage = queue.StageExecute
		if t.Contract == nil && !t.Assessed && t.Kind != queue.KindCommand {
			t.Stage = ""
		}
		t.Verdict, t.Confidence, t.Evidence, t.Feedback = "", 0, nil, ""
		delete(t.Rounds, "revise")
		if stronger {
			t.MinStrength = max(t.MinStrength, strongestWorked(t)+1)
			t.Assessed = false
		}
		return nil
	})
}

// strongestWorked is the strength of the strongest model that actually
// worked on the task (attempts that failed to start don't count).
func strongestWorked(t *queue.Task) int {
	cfg, _ := config.Load()
	s := 1
	for _, a := range t.Attempts {
		switch a.Outcome {
		case "review", "done", "stuck", "escalate", "timeout", "paused":
			if spec, ok := cfg.Spec(a.Model); ok {
				s = max(s, spec.Strength)
			}
		}
	}
	return s
}

func Answer(args []string) error {
	if len(args) < 2 {
		return errors.New(`usage: machinefriends answer ID "your answer"`)
	}
	t, err := queue.Find(args[0])
	if err != nil {
		return err
	}
	answer := strings.Join(args[1:], " ")
	_, err = queue.Update(t.ID, func(t *queue.Task) error {
		if t.Status != queue.StatusNeedsInput {
			return fmt.Errorf("task %s has no open question (it is %s)", t.ID, t.Status)
		}
		t.Prompt += "\n\nQuestion: " + t.Note + "\nAnswer: " + answer
		t.Status, t.Note, t.Assessed = queue.StatusQueued, "answered", false
		// Understand the task again with the answer.
		t.Stage, t.Contract, t.Objection = "", nil, ""
		delete(t.Rounds, queue.StageConfirm)
		return nil
	})
	if err == nil {
		ui.Say("queued %s again with your answer\n", t.ID)
	}
	return err
}

// Apply puts a reviewed task's changes into the project's working tree
// as uncommitted changes, so the person reviews and commits them.
func Apply(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: machinefriends apply ID")
	}
	t, err := queue.Find(args[0])
	if err != nil {
		return err
	}
	if t.Kind == queue.KindData {
		return applyData(t)
	}
	if t.Status != queue.StatusReview || t.Branch == "" {
		return fmt.Errorf("task %s has no changes to apply (status %s)", t.ID, t.Status)
	}
	base := t.Base
	if base == "" { // a split task: apply from the first part's base
		for _, id := range t.Children {
			if c, err := queue.Read(id); err == nil && c.Base != "" {
				base = c.Base
				break
			}
		}
	}
	diff, err := tools.RunGit(t.Project, "diff", "--binary", base+".."+t.Branch)
	if err != nil {
		return err
	}
	cmd := tools.GitApply(t.Project, diff)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git apply failed (your working tree may have conflicting changes): %s", strings.TrimSpace(string(out)))
	}
	queue.Update(t.ID, func(t *queue.Task) error {
		t.Status, t.Note = queue.StatusDone, "applied to the working tree"
		t.Decision = "good" // applying is a vote for the result (see calibration)
		return nil
	})
	ui.Say("applied %s to %s as uncommitted changes; review with git diff, then commit\n", t.ID, t.Project)
	return nil
}

// applyData hands a finished data task's results to the project's apply
// command (.machinefriends.json "apply"), which does whatever the results
// call for: label mail, move files. MachineFriends itself changes nothing.
func applyData(t *queue.Task) error {
	if t.Status != queue.StatusDone && t.Status != queue.StatusReview {
		return fmt.Errorf("task %s is %s; only finished results can be applied", t.ID, t.Status)
	}
	if t.Verdict == queue.VerdictRejected {
		return fmt.Errorf("task %s was rejected; retry it instead", t.ID)
	}
	if !t.Applied.IsZero() {
		return fmt.Errorf("task %s was already applied at %s", t.ID, t.Applied.Format("2006-01-02 15:04"))
	}
	pc := queue.LoadProjectConfig(t.Project)
	if len(pc.Apply) == 0 {
		return fmt.Errorf("the project %s has no \"apply\" command in .machinefriends.json; the results are in %s", t.Project, queue.OutDir(t.ID))
	}
	cmd := exec.Command(pc.Apply[0], pc.Apply[1:]...)
	cmd.Dir = t.Project
	cmd.Env = append(os.Environ(), "MF_TASK_ID="+t.ID, "MF_TASK_DIR="+queue.TaskDir(t.ID),
		"MF_RESULTS="+filepath.Join(queue.OutDir(t.ID), "results.jsonl"),
		"MF_RESULT_MD="+filepath.Join(queue.OutDir(t.ID), "result.md"),
		"MF_INPUTS="+queue.InputsDir(t.ID),
		"MF_VERDICT="+t.Verdict, fmt.Sprintf("MF_CONFIDENCE=%.2f", t.Confidence))
	out, err := cmd.CombinedOutput()
	ui.Say("%s", out)
	if err != nil {
		return fmt.Errorf("%s failed: %v", strings.Join(pc.Apply, " "), err)
	}
	queue.Update(t.ID, func(t *queue.Task) error {
		t.Status, t.Note, t.Applied = queue.StatusDone, "applied by "+strings.Join(pc.Apply, " "), time.Now()
		t.Decision = "good" // applying is a vote for the result (see calibration)
		return nil
	})
	ui.Say("applied %s with %s\n", t.ID, strings.Join(pc.Apply, " "))
	return nil
}

func Discard(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: machinefriends discard ID")
	}
	t, err := queue.Find(args[0])
	if err != nil {
		return err
	}
	if _, err := queue.Update(t.ID, func(t *queue.Task) error {
		if t.Status == queue.StatusRunning {
			return errors.New("it is running; cancel it first")
		}
		t.Status, t.Note, t.Control = queue.StatusCancelled, "discarded", "cancel"
		if t.Verdict != "" {
			t.Decision = "bad" // throwing a finished result away is a vote against it
		}
		return nil
	}); err != nil {
		return err
	}
	worker.RemoveWorktree(t)
	if t.Branch != "" {
		if _, err := tools.RunGit(t.Project, "rev-parse", "--verify", "--quiet", t.Branch); err == nil {
			if _, err := tools.RunGit(t.Project, "branch", "-D", t.Branch); err != nil {
				return fmt.Errorf("task discarded, but its branch is still there: %w", err)
			}
		}
	}
	ui.Say("discarded %s\n", t.ID)
	return nil
}

func Status(args []string) error {
	ui.Say("%s", StatusText())
	return nil
}

// StatusText is the at-a-glance view of the worker, machine, budget and queue.
func StatusText() string {
	var b strings.Builder
	cfg, _ := config.Load()
	st, alive := worker.ReadWorkerState()
	if alive {
		fmt.Fprintf(&b, "worker: %srunning%s (pid %d, since %s), %d task(s) in progress\n", ui.ColorGreen, ui.ColorReset, st.PID, st.Started.Format("15:04"), len(st.Running))
	} else {
		fmt.Fprintf(&b, "worker: %snot running%s — start it with `machinefriends worker install`\n", ui.ColorYellow, ui.ColorReset)
	}
	m := worker.SampleMachine(cfg.Busy)
	color := ui.ColorGreen
	if m.Busy {
		color = ui.ColorYellow
	}
	fmt.Fprintf(&b, "machine: %s%s%s\n", color, m, ui.ColorReset)
	fmt.Fprintf(&b, "cloud budget: %s of %s spent today\n", llm.FormatUSD(llm.SpentToday()), llm.FormatUSD(cfg.Bedrock.DailyBudgetUSD))
	counts := map[string]int{}
	tasks, _ := queue.List()
	for _, t := range tasks {
		counts[t.Status]++
	}
	var parts []string
	for _, s := range []string{queue.StatusRunning, queue.StatusQueued, queue.StatusNeedsInput, queue.StatusReview, queue.StatusSplit, queue.StatusBlocked, queue.StatusFailed} {
		if counts[s] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", counts[s], s))
		}
	}
	if len(parts) == 0 {
		parts = []string{"empty"}
	}
	fmt.Fprintf(&b, "queue: %s\n", strings.Join(parts, ", "))
	b.WriteString(standingText(cfg, tasks, time.Now()))
	now := time.Now()
	b.WriteString(worker.UsageLine(usageSince(now.Add(-24*time.Hour), now)) + "\n")
	return b.String()
}

func usageSince(from, to time.Time) worker.Usage {
	mem, _ := strconv.ParseInt(strings.TrimSpace(sysctl("hw.memsize")), 10, 64)
	return worker.ComputeUsage(worker.ReadSamples(from, to), llm.ReadTokens(from, to), llm.WeightSizes(), from, to, mem)
}

func sysctl(name string) string {
	out, _ := exec.Command("sysctl", "-n", name).Output()
	return string(out)
}

// UsageCmd reports how well MachineFriends used the Mac: of the time it was
// free, how much was spent working and how hard (GPU, memory, tokens).
func UsageCmd(args []string) error {
	since := 24 * time.Hour
	for i := 0; i < len(args); i++ {
		if args[i] == "--since" && i+1 < len(args) {
			d, err := parseSince(args[i+1])
			if err != nil {
				return err
			}
			since = d
			i++
		}
	}
	cfg, _ := config.Load()
	now := time.Now()
	ui.Say("%s", worker.UsageReport(cfg, usageSince(now.Add(-since), now), strings.TrimSpace(sysctl("machdep.cpu.brand_string"))))
	return nil
}

// standingText shows each standing order's goal and progress, how its last
// run went, and who had the Mac's time over the last day.
func standingText(cfg config.Config, tasks []*queue.Task, now time.Time) string {
	var b strings.Builder
	used := worker.MachineTime(cfg, tasks, now.Add(-24*time.Hour), now)
	var total time.Duration
	for _, d := range used {
		total += d
	}
	for _, o := range cfg.Orders() {
		state := "off"
		if o.Enabled {
			state = fmt.Sprintf("every %.0f min", o.IntervalMinutes)
			if o.At != "" {
				state = "daily at " + o.At
			}
		}
		fmt.Fprintf(&b, "standing order %s: %s (%s)\n", o.Name, state, o.Project)
		if o.Problem != "" {
			fmt.Fprintf(&b, "  can't run: %s\n", o.Problem)
		}
		group := "standing:" + o.Name
		var last, backlog *queue.Task
		for _, t := range tasks {
			if t.Group != group || !t.Finished() {
				continue
			}
			if last == nil || t.Updated.After(last.Updated) {
				last = t
			}
			if t.Backlog != nil && (backlog == nil || t.Updated.After(backlog.Updated)) {
				backlog = t
			}
		}
		if backlog != nil {
			bl := backlog.Backlog
			goal := o.Goal
			if goal == "" {
				goal = "backlog"
			}
			line := fmt.Sprintf("%s: %d %s left", goal, bl.Remaining, bl.Unit)
			if bl.Remaining == 0 {
				line = goal + ": reached"
			}
			if bl.Done > 0 && bl.Done+bl.Remaining > 0 {
				line += fmt.Sprintf(" (%d%% done)", 100*bl.Done/(bl.Done+bl.Remaining))
			}
			fmt.Fprintf(&b, "  %s\n", line)
		} else if o.Goal != "" {
			fmt.Fprintf(&b, "  %s: no progress reported yet\n", o.Goal)
		}
		if last != nil {
			what := last.Result
			if what == "" {
				what = last.Note
			}
			fmt.Fprintf(&b, "  last run %s: %s %s\n", last.Updated.Format("Jan 2 15:04"), last.Status, ui.TruncRunes(what, 90))
		}
	}
	if total > 0 {
		type share struct {
			src string
			d   time.Duration
		}
		var list []share
		for s, d := range used {
			list = append(list, share{s, d})
		}
		sort.Slice(list, func(i, j int) bool { return list[i].d > list[j].d })
		var parts []string
		for _, x := range list {
			name := strings.TrimPrefix(strings.TrimPrefix(x.src, "standing:"), "project:")
			parts = append(parts, fmt.Sprintf("%s %s (%d%%)", filepath.Base(name), x.d.Round(time.Minute), int(100*x.d/total)))
		}
		fmt.Fprintf(&b, "machine time, last 24 h: %s\n", strings.Join(parts, ", "))
	}
	return b.String()
}

func Spend(args []string) error {
	today, byModel := llm.SpendSince(llm.StartOfDay())
	week, _ := llm.SpendSince(llm.StartOfDay().AddDate(0, 0, -6))
	cfg, _ := config.Load()
	ui.Say("today: %s of %s budget · last 7 days: %s\n", llm.FormatUSD(today), llm.FormatUSD(cfg.Bedrock.DailyBudgetUSD), llm.FormatUSD(week))
	for m, c := range byModel {
		est := ""
		if cfg.Price(m).Estimate {
			est = " (price is an estimate)"
		}
		ui.Say("  %-46s %s%s\n", m, llm.FormatUSD(c), est)
	}
	return nil
}

func cliRunTask(args []string) error {
	if len(args) != 3 || args[1] != "--model" {
		return errors.New("usage: machinefriends run-task ID --model NAME (started by the worker)")
	}
	return worker.RunTask(args[0], args[2])
}
