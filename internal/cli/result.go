package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/baldur/machinefriends/internal/agent"
	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/tools"
	"github.com/baldur/machinefriends/internal/ui"
)

// What a submitter (a person, a script or another agent) gets back: one
// JSON document per task, and an exit code that says what to do next.

// Exit codes of `submit --wait` and `wait`.
const (
	ExitAccepted   = 0 // the result passed evaluation
	ExitRejected   = 3 // the evaluators rejected it and no stronger model it may use was left
	ExitUncertain  = 4 // a result, but evaluation didn't settle (see evidence)
	ExitNeedsInput = 5 // a question for you: answer ID "..."
	ExitNotDone    = 6 // failed, blocked or cancelled without a verdict
	ExitTimeout    = 7 // --timeout passed while waiting
)

// ExitError makes the program exit with a code, after printing nothing.
type ExitError struct{ Code int }

func (e ExitError) Error() string { return fmt.Sprintf("exit %d", e.Code) }

// Envelope is a task as JSON for whoever submitted it.
type Envelope struct {
	ContractVersion string          `json:"contract_version"`
	ID              string          `json:"id"`
	Title           string          `json:"title"`
	Kind            string          `json:"kind"`
	Project         string          `json:"project"`
	State           string          `json:"state"`
	Stage           string          `json:"stage,omitempty"`
	Note            string          `json:"note,omitempty"`
	Question        string          `json:"question,omitempty"`
	Verdict         string          `json:"verdict,omitempty"`
	Confidence      float64         `json:"confidence,omitempty"`
	Evidence        []string        `json:"evidence,omitempty"`
	Result          string          `json:"result,omitempty"`
	Artifacts       []string        `json:"artifacts,omitempty"` // result files
	Decision        string          `json:"decision,omitempty"`  // good or bad, once someone decided
	Inputs          []string        `json:"inputs,omitempty"`
	Branch          string          `json:"branch,omitempty"`
	Base            string          `json:"base,omitempty"`
	DiffStat        string          `json:"diff_stat,omitempty"`
	Contract        *queue.Contract `json:"contract,omitempty"`
	Reviews         []queue.Review  `json:"reviews,omitempty"`
	Attempts        []queue.Attempt `json:"attempts,omitempty"`
	Parts           []string        `json:"parts,omitempty"`
	CostUSD         float64         `json:"cost_usd"`
	Log             string          `json:"log"`
	ExitCode        int             `json:"exit_code"`
	Lease           *queue.Lease    `json:"lease,omitempty"`
	Assumptions     []string        `json:"assumptions,omitempty"` // questions it went ahead without asking (1.1)
}

func envelope(t *queue.Task) Envelope {
	e := Envelope{ContractVersion: config.ContractVersion, Lease: t.Lease, ID: t.ID, Title: t.Title, Kind: t.Kind, Project: t.Project, State: t.Status, Note: t.Note,
		Verdict: t.Verdict, Confidence: t.Confidence, Evidence: t.Evidence, Result: t.Result, Assumptions: t.Assumptions,
		Artifacts: t.Artifacts, Decision: t.Decision, Inputs: t.Inputs, Branch: t.Branch, Base: t.Base, Contract: t.Contract, Reviews: t.Reviews, Attempts: t.Attempts,
		Parts: t.Children, CostUSD: t.Cost(), Log: queue.TaskLog(t.ID), ExitCode: exitCode(t)}
	if !t.Finished() && t.Status != queue.StatusNeedsInput {
		e.Stage = t.CurrentStage()
	}
	if t.Status == queue.StatusNeedsInput {
		e.Question = t.Note
	}
	if t.Branch != "" && t.Base != "" {
		if out, err := tools.RunGit(t.Project, "diff", "--stat", t.Base+".."+t.Branch); err == nil {
			e.DiffStat = strings.TrimSpace(out)
		}
	}
	return e
}

// settled reports whether a task needs nothing more from the pipeline.
func settled(t *queue.Task) bool {
	return t.Finished() || t.Status == queue.StatusNeedsInput || t.Status == queue.StatusBlocked
}

func exitCode(t *queue.Task) int {
	switch {
	case !settled(t):
		return -1
	case t.Status == queue.StatusNeedsInput:
		return ExitNeedsInput
	case t.Verdict == queue.VerdictAccepted:
		return ExitAccepted
	case t.Verdict == queue.VerdictRejected:
		return ExitRejected
	case t.Verdict == queue.VerdictUncertain:
		return ExitUncertain
	case t.Status == queue.StatusReview || t.Status == queue.StatusDone:
		return ExitUncertain // finished without an evaluation
	}
	return ExitNotDone
}

func printJSON(t *queue.Task) {
	data, _ := json.MarshalIndent(envelope(t), "", "  ")
	fmt.Println(string(data))
}

// waitFor follows a task until it settles, printing stage changes (to
// stderr when the result is JSON), and returns it.
func waitFor(id string, asJSON bool, timeout time.Duration) (*queue.Task, error) {
	progress := func(format string, args ...any) {
		if asJSON {
			fmt.Fprint(os.Stderr, ui.StripANSI(fmt.Sprintf(format, args...)))
		} else {
			ui.Say(format, args...)
		}
	}
	deadline := time.Now().Add(timeout)
	last := ""
	for {
		t, err := queue.Read(id)
		if err != nil {
			return nil, err
		}
		state := t.Status
		if !settled(t) {
			state = t.CurrentStage() + " · " + t.Status
		}
		if line := state + " " + t.Note; line != last {
			progress("  %s  %s%s%s\n", state, ui.ColorDim, t.Note, ui.ColorReset)
			last = line
		}
		if settled(t) {
			return t, nil
		}
		if timeout > 0 && time.Now().After(deadline) {
			return t, ExitError{ExitTimeout}
		}
		time.Sleep(2 * time.Second)
	}
}

// Wait is `machinefriends wait ID [--json] [--timeout MIN]`.
func Wait(args []string) error {
	var id string
	asJSON, timeout := false, time.Duration(0)
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--json":
			asJSON = true
		case "--timeout":
			if i+1 >= len(args) {
				return errors.New("--timeout needs minutes")
			}
			d, err := time.ParseDuration(args[i+1] + "m")
			if err != nil {
				return errors.New("--timeout needs minutes")
			}
			timeout, i = d, i+1
		default:
			id = args[i]
		}
	}
	if id == "" {
		return errors.New("usage: machinefriends wait ID [--json] [--timeout MINUTES]")
	}
	t, err := queue.Find(id)
	if err != nil {
		return err
	}
	return finishWait(t.ID, asJSON, timeout)
}

func finishWait(id string, asJSON bool, timeout time.Duration) error {
	t, err := waitFor(id, asJSON, timeout)
	if t == nil {
		return err
	}
	if asJSON {
		printJSON(t)
	} else {
		ui.Say("%s", describeTask(t))
	}
	if err != nil {
		return err
	}
	if code := exitCode(t); code > 0 {
		return ExitError{code}
	}
	return nil
}

// parseRoleSetting reads --set ROLE.KEY=VALUE into the task's settings.
func parseRoleSetting(t *queue.Task, arg string) error {
	role, kv, ok := strings.Cut(arg, ".")
	switch role {
	case queue.StageUnderstand, queue.StageConfirm, queue.StageExecute, queue.StageEvaluate:
	default:
		ok = false
	}
	if !ok {
		return fmt.Errorf("--set needs ROLE.KEY=VALUE with ROLE understand, confirm, execute or evaluate, got %q", arg)
	}
	settings, err := agent.ParseSettings([]string{kv})
	if err != nil {
		return err
	}
	if t.Settings == nil {
		t.Settings = map[string]map[string]any{}
	}
	if t.Settings[role] == nil {
		t.Settings[role] = map[string]any{}
	}
	if settings[0].Key == "think" { // a reasoning model's thinking: off, on or a level
		t.Settings[role]["think"] = settings[0].Value
		return nil
	}
	if _, known := agent.LookupParam(settings[0].Key); !known {
		return fmt.Errorf("--set: %q is not a sampling setting (temperature, top_p, top_k, seed..., or think)", settings[0].Key)
	}
	a := agent.NewAgent("x", 1)
	if err := agent.ApplySettings(a, settings); err != nil {
		return err
	}
	for k, v := range a.Options {
		t.Settings[role][k] = v
	}
	return nil
}

// pipelineText is the pipeline part of describeTask.
func pipelineText(t *queue.Task) string {
	var b strings.Builder
	if t.Verdict != "" {
		fmt.Fprintf(&b, "\n  %sverdict: %s, confidence %.2f%s\n", verdictColor(t.Verdict), t.Verdict, t.Confidence, ui.ColorReset)
		for _, e := range t.Evidence {
			b.WriteString("    · " + e + "\n")
		}
	} else if !settled(t) {
		fmt.Fprintf(&b, "  stage: %s\n", t.CurrentStage())
	}
	if t.Contract != nil {
		b.WriteString("\n  contract")
		if t.Understood != "" {
			b.WriteString(" (by " + t.Understood)
			if t.Confirmed != "" {
				b.WriteString(", confirmed by " + t.Confirmed)
			}
			b.WriteString(")")
		}
		b.WriteString(":\n")
		fmt.Fprintf(&b, "    goal: %s\n", t.Contract.Goal)
		if t.Contract.Output != "" {
			fmt.Fprintf(&b, "    output: %s\n", t.Contract.Output)
		}
		for _, s := range t.Contract.Success {
			b.WriteString("    ✓? " + s + "\n")
		}
	}
	if t.Contract != nil && len(t.Contract.Fields) > 0 {
		fmt.Fprintf(&b, "    per item: %v\n", t.Contract.Fields)
	}
	if len(t.Inputs) > 0 {
		fmt.Fprintf(&b, "  inputs: %d file(s) from %s\n", len(queue.InputFiles(t.ID)), strings.Join(t.Inputs, ", "))
	}
	for _, a := range t.Artifacts {
		b.WriteString("  result file: " + a + "\n")
	}
	if len(t.Settings) > 0 {
		for role, opts := range t.Settings {
			fmt.Fprintf(&b, "  %s settings: %v\n", role, opts)
		}
	}
	if len(t.Reviews) > 0 {
		b.WriteString("\n  reviews:\n")
		for _, r := range t.Reviews {
			fmt.Fprintf(&b, "    %s: %s: %s\n", r.Model, r.Verdict, r.Summary)
			for _, p := range r.Problems {
				b.WriteString("      - " + p + "\n")
			}
		}
	}
	return b.String()
}

func verdictColor(v string) string {
	switch v {
	case queue.VerdictAccepted:
		return ui.ColorGreen
	case queue.VerdictRejected:
		return ui.ColorRed
	}
	return ui.ColorYellow
}

// copyInputs copies the given files and folders into the task's inputs
// folder (hidden files skipped), so the task works on a fixed snapshot.
func copyInputs(t *queue.Task, paths []string) (int, error) {
	dst := queue.InputsDir(t.ID)
	var total int64
	n := 0
	for _, p := range paths {
		abs, err := filepath.Abs(p)
		if err != nil {
			return n, err
		}
		info, err := os.Stat(abs)
		if err != nil {
			return n, err
		}
		base := filepath.Dir(abs)
		if info.IsDir() {
			base = abs
			if len(paths) > 1 {
				base = filepath.Dir(abs) // keep folder names apart
			}
		}
		err = filepath.WalkDir(abs, func(src string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if strings.HasPrefix(d.Name(), ".") && src != abs {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() || !d.Type().IsRegular() {
				return nil
			}
			fi, err := d.Info()
			if err != nil {
				return err
			}
			if total += fi.Size(); total > queue.MaxInputBytes {
				return fmt.Errorf("the inputs are over %d GB", queue.MaxInputBytes>>30)
			}
			rel, _ := filepath.Rel(base, src)
			out := filepath.Join(dst, rel)
			if err := os.MkdirAll(filepath.Dir(out), 0755); err != nil {
				return err
			}
			data, err := os.ReadFile(src)
			if err != nil {
				return err
			}
			n++
			return os.WriteFile(out, data, 0644)
		})
		if err != nil {
			return n, err
		}
		t.Inputs = append(t.Inputs, abs)
	}
	if n == 0 {
		return 0, errors.New("no input files found")
	}
	return n, nil
}

// parseSchema reads --schema: JSON ({"label": "cat|dog|none"}) or
// name=spec pairs separated by commas (label=cat|dog|none,count=number).
func parseSchema(s string) (map[string]string, error) {
	out := map[string]string{}
	if strings.HasPrefix(strings.TrimSpace(s), "{") {
		if err := json.Unmarshal([]byte(s), &out); err != nil {
			return nil, fmt.Errorf("--schema: %v", err)
		}
	} else {
		for _, part := range strings.Split(s, ",") {
			name, spec, ok := strings.Cut(part, "=")
			if !ok || strings.TrimSpace(name) == "" {
				return nil, fmt.Errorf("--schema needs JSON or name=spec pairs, got %q", part)
			}
			out[strings.TrimSpace(name)] = strings.TrimSpace(spec)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("--schema is empty")
	}
	return out, nil
}
