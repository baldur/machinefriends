package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/baldur/machinefriends/internal/agent"
	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/llm"
	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/tools"
	"github.com/baldur/machinefriends/internal/ui"
)

// The pipeline every task except a command goes through, one stage per task
// process (see queue.Task.CurrentStage):
//
//	understand: a model writes a contract (goal, output, success criteria),
//	            or splits the task, asks for a stronger model, or asks a question
//	confirm:    a different model checks the contract describes the task;
//	            on disagreement a stronger model writes it again, then a person is asked
//	execute:    a model does the task against the contract
//	evaluate:   a different model, at least as strong, judges the result
//	            against the contract; it may send it back (revise) or reject it
//	            (a stronger executor starts over)
//
// The task ends with a verdict (accepted, rejected, uncertain), a confidence
// worked out from the evidence, and that evidence, so whoever submitted it
// (a person or an agent) can decide what to do.

// stageResult is what a stage reports. apply sets the task's next state
// under the queue lock; without it, applyOutcome handles the outcome
// (paused, budget, escalate, failed...).
type stageResult struct {
	outcome, summary string
	apply            func(t *queue.Task)
}

func plain(outcome, summary string) stageResult {
	return stageResult{outcome: outcome, summary: summary}
}

// roleOptions are the sampling options a role uses with a model: the
// model's own, then the role's from the config, then the task's settings.
func roleOptions(spec config.ModelSpec, cfg config.Config, t *queue.Task, role string) map[string]any {
	out := map[string]any{}
	for k, v := range spec.Options {
		out[k] = v
	}
	for k, v := range cfg.RoleOptions(role, t.Kind) {
		out[k] = v
	}
	for k, v := range t.Settings[role] {
		out[k] = v
	}
	return out
}

// roleAgent makes an unattended slot for a model in a role. A "think"
// among the options (from the role's config or the task's --set, e.g.
// "roles": {"understand": {"options": {"think": "low"}}}) sets the
// model's thinking for that role instead of being sent as an option; it
// wins over the model entry's own think, as role options win over the
// model's.
func roleAgent(spec config.ModelSpec, opts map[string]any, maxTurns int) *agent.Agent {
	a := agentFor(spec, maxTurns)
	for k, v := range opts {
		if k == "think" {
			a.Think = thinkSetting(v)
			delete(a.Options, k) // a model entry's options may carry it too
			continue
		}
		a.Options[k] = v
	}
	return a
}

// thinkSetting reads a think option: false/true or "off", "on", a level.
func thinkSetting(v any) string {
	switch v := v.(type) {
	case bool:
		if v {
			return "on"
		}
		return "off"
	case string:
		switch s := strings.ToLower(strings.TrimSpace(v)); s {
		case "false", "no":
			return "off"
		case "true", "yes":
			return "on"
		case "default", "auto":
			return ""
		default:
			return s
		}
	}
	return ""
}

func strengthOf(cfg config.Config, name string) int {
	if s, ok := cfg.Spec(name); ok {
		return s.Strength
	}
	return 0
}

func familyOf(cfg config.Config, name string) string {
	if s, ok := cfg.Spec(name); ok {
		return s.ModelFamily()
	}
	return config.ModelSpec{Model: name}.ModelFamily()
}

func contractText(c *queue.Contract) string {
	if c == nil {
		return "(none)"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Goal: %s\n", c.Goal)
	if c.Output != "" {
		fmt.Fprintf(&b, "Output: %s\n", c.Output)
	}
	if len(c.Success) > 0 {
		b.WriteString("Success criteria:\n")
		for _, s := range c.Success {
			b.WriteString("- " + s + "\n")
		}
	}
	if len(c.Needs) > 0 {
		fmt.Fprintf(&b, "Needs: %s\n", strings.Join(c.Needs, ", "))
	}
	if c.Mode != "" {
		fmt.Fprintf(&b, "Mode: %s\n", c.Mode)
	}
	if len(c.Fields) > 0 {
		data, _ := json.Marshal(c.Fields)
		fmt.Fprintf(&b, "Fields per item: %s\n", data)
	}
	return b.String()
}

// kindContext tells a model what form the work takes.
func kindContext(t *queue.Task) string {
	var b strings.Builder
	switch t.Kind {
	case queue.KindChat:
		b.WriteString("The result will be a written reply (text) to the task.\n")
	case queue.KindData:
		b.WriteString(dataContext(t))
	default:
		b.WriteString("The work will be done as changes to the files of this project, in a separate git worktree, and reviewed by a person.\n")
		b.WriteString(agent.EnvironmentInfo() + "\n")
		if data, err := os.ReadFile(agent.AgentsFile); err == nil {
			b.WriteString("\nAGENTS.md (start):\n" + tools.TruncateMiddle(string(data), 1500) + "\n")
		}
		if test := queue.LoadProjectConfig(t.Project).TestCommand(t.Project); test != "" {
			b.WriteString("The project's checks (`" + test + "`) must pass before the work counts as done.\n")
		}
	}
	if t.Parent != "" {
		if p, err := queue.Read(t.Parent); err == nil {
			b.WriteString("This task is one part of a larger one: " + p.Prompt + "\n")
		}
	}
	return b.String()
}

var reJSONObject = regexp.MustCompile(`(?s)\{.*\}`)

func parseJSONReply(reply string, v any) bool {
	reply = agent.ReThink.ReplaceAllString(reply, "")
	m := reJSONObject.FindString(reply)
	return m != "" && json.Unmarshal([]byte(m), v) == nil
}

// ask sends one prompt to a model in a role and returns the reply text.
func ask(ctx context.Context, spec config.ModelSpec, opts map[string]any, onStats func(llm.Stats), title, prompt string) (string, error) {
	a := roleAgent(spec, opts, 1)
	a.OnStats = onStats
	ui.Current.SlotBegin(a.Name, title, prompt)
	reply, err := a.Call(ctx, []llm.Message{{Role: "user", Content: prompt}}, nil, true)
	if err != nil {
		return "", err
	}
	return reply.Content, nil
}

// --- understand ---

type understanding struct {
	Decision   string          `json:"decision"`
	Confidence float64         `json:"confidence"`
	Reason     string          `json:"reason"`
	Contract   *queue.Contract `json:"contract"`
	Subtasks   []string        `json:"subtasks"`
	Question   string          `json:"question"`
}

func understandPrompt(t *queue.Task, spec config.ModelSpec, cfg config.Config) string {
	var b strings.Builder
	b.WriteString("You are the first step of a task pipeline. Do NOT do the task now. Decide whether you understand it well enough to say exactly what a correct result is, and write that down as a contract. Other models will do the task against your contract and check the result against its success criteria.\n\n")
	if top := MaxStrengthFor(cfg, t); spec.Strength < top {
		fmt.Fprintf(&b, "You are %q, capability %d on a scale of 1 to %d. Stronger models are available, so handing a task up is a good, normal outcome.\n\n", spec.Name, spec.Strength, top)
	} else {
		fmt.Fprintf(&b, "You are %q, the strongest model this task may use, so do not hand it up: understand it as well as you can, and ask a question if you must.\n\n", spec.Name)
	}
	b.WriteString(kindContext(t))
	if t.Objection != "" {
		b.WriteString("\nAn earlier contract for this task was turned down by a reviewer: " + t.Objection + "\nTake that into account.\n")
	}
	b.WriteString("\nTASK:\n" + t.Prompt + "\n\n")
	b.WriteString(assumeText(t))
	b.WriteString(`Reply with JSON only:
{"decision": "accept" | "split" | "escalate" | "clarify",
 "confidence": 0.0 to 1.0,
 "reason": "one sentence",
 "contract": {"goal": "what must be achieved, in one or two sentences",
              "output": "what the result is: files changed, an answer, a table...",
              "success": ["criteria a reviewer can check against the result"],
              "needs": ["capabilities beyond reading and writing text, such as vision; empty if none"]},
 "subtasks": ["..."],
 "question": "..."}

- accept: you understand the task and could tell someone else exactly what a correct result is. Fill in the contract.
- split: it has several separable parts. Give 2 to 6 subtasks, in order; together they must do the whole task, each must make sense on its own.
- escalate: understanding it needs more knowledge or reasoning than you can reliably give.
- clarify: a sensible person could not start without an answer. Put it in "question".`)
	return b.String()
}

func parseUnderstanding(reply, prompt string) understanding {
	var d understanding
	if !parseJSONReply(reply, &d) {
		return understanding{Decision: "accept", Confidence: 0.5, Reason: "the model's reply could not be read; the task text is the contract",
			Contract: &queue.Contract{Goal: prompt}}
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
	if d.Contract == nil || strings.TrimSpace(d.Contract.Goal) == "" {
		if d.Contract == nil {
			d.Contract = &queue.Contract{}
		}
		d.Contract.Goal = prompt
	}
	return d
}

func runUnderstand(ctx context.Context, t *queue.Task, spec config.ModelSpec, cfg config.Config, opts map[string]any, onStats func(llm.Stats)) stageResult {
	reply, err := ask(ctx, spec, opts, onStats, "understand · "+spec.Name, understandPrompt(t, spec, cfg))
	if err != nil {
		return plain(errorOutcome(ctx, err))
	}
	d := parseUnderstanding(reply, t.Prompt)
	if t.Kind == queue.KindData {
		if len(t.Schema) > 0 {
			d.Contract.Mode, d.Contract.Fields = "per_item", t.Schema
		}
		if d.Contract.Mode != "per_item" || len(d.Contract.Fields) == 0 {
			d.Contract.Mode, d.Contract.Fields = "whole", nil
		}
	}
	ui.Current.Print(fmt.Sprintf("\nunderstanding: %s (confidence %.2f): %s\n%s", d.Decision, d.Confidence, d.Reason, contractText(d.Contract)))
	switch d.Decision {
	case "split":
		if depth(t) < 2 && len(d.Subtasks) >= 2 {
			ids, err := splitTask(t, d.Subtasks)
			if err != nil {
				return plain("failed", err.Error())
			}
			return plain("split", fmt.Sprintf("split into %d tasks: %s", len(ids), strings.Join(ids, ", ")))
		}
	case "escalate":
		return stageResult{"escalate", d.Reason, func(t *queue.Task) {
			t.UnderstandMin = max(t.UnderstandMin, spec.Strength+1)
			if t.UnderstandMin > MaxStrengthFor(cfg, t) {
				t.Status, t.Note = queue.StatusBlocked, "no model this task may use is strong enough to understand it: "+d.Reason
				return
			}
			t.Status, t.Note = queue.StatusQueued, fmt.Sprintf("needs strength %d+ to understand: %s", t.UnderstandMin, d.Reason)
		}}
	case "clarify":
		q := d.Question
		if q == "" {
			q = d.Reason
		}
		return plain("clarify", q)
	}
	next := queue.StageConfirm
	if t.Rigor == "quick" {
		next = queue.StageExecute
	}
	return stageResult{"understood", d.Reason, func(t *queue.Task) {
		t.Contract, t.Understood, t.Confirmed = d.Contract, spec.Name, ""
		t.Stage, t.Status, t.Note = next, queue.StatusQueued, "understood by "+spec.Name+"; next: "+next
	}}
}

// assumeText tells a model that a question it raised won't be answered
// now: it goes ahead on the most cautious reading, and says so.
func assumeText(t *queue.Task) string {
	if len(t.Assumptions) == 0 {
		return ""
	}
	return "Nobody can answer questions about this task now. Already asked, and not to be asked again:\n- " +
		strings.Join(t.Assumptions, "\n- ") +
		"\nDo not choose clarify. Choose the most cautious reasonable reading: never anything destructive or hard to undo; " +
		"where unsure, the choice that keeps things or says you can't tell (e.g. \"maybe\", \"keep\"). " +
		"Start the contract's goal with \"Assumed: ...\" saying what you assumed.\n\n"
}

// assume records a question the task goes ahead without asking.
func assume(t *queue.Task, question string) {
	t.Assumptions = append(t.Assumptions, question)
	t.Status, t.Note = queue.StatusQueued, "went ahead without asking: "+question
}

// --- confirm ---

type confirmation struct {
	Agree    *bool    `json:"agree"`
	Reason   string   `json:"reason"`
	Problems []string `json:"problems"`
	Question string   `json:"question"`
}

func confirmPrompt(t *queue.Task) string {
	var b strings.Builder
	b.WriteString("Another model wrote a contract for a task: what a correct result is. Check that it describes what was asked: nothing important missing, nothing added that wasn't asked for, and success criteria that would really show the task is done. Do NOT do the task.\n\n")
	b.WriteString(kindContext(t))
	b.WriteString("\nTASK (as submitted):\n" + t.Prompt + "\n\nCONTRACT:\n" + contractText(t.Contract) + "\n")
	b.WriteString(`Reply with JSON only:
{"agree": true | false,
 "reason": "one sentence",
 "problems": ["what is wrong with the contract, if anything"],
 "question": "a question for the person, only if the task itself is ambiguous"}`)
	return b.String()
}

func runConfirm(ctx context.Context, t *queue.Task, spec config.ModelSpec, cfg config.Config, opts map[string]any, onStats func(llm.Stats)) stageResult {
	reply, err := ask(ctx, spec, opts, onStats, "confirm · "+spec.Name, confirmPrompt(t))
	if err != nil {
		return plain(errorOutcome(ctx, err))
	}
	var c confirmation
	readable := parseJSONReply(reply, &c) && c.Agree != nil
	if !readable || *c.Agree {
		why := c.Reason
		if !readable {
			why = "the reply could not be read; going ahead"
		}
		ui.Current.Print("\nconfirmed: " + why + "\n")
		return stageResult{"confirmed", why, func(t *queue.Task) {
			if readable {
				t.Confirmed = spec.Name
			}
			t.Objection = ""
			t.Stage, t.Status, t.Note = queue.StageExecute, queue.StatusQueued, "contract confirmed by "+spec.Name+"; next: execute"
		}}
	}
	objection := strings.TrimSpace(c.Reason + " " + strings.Join(c.Problems, "; "))
	ui.Current.Print("\ndisagrees: " + objection + "\n")
	return stageResult{"disagree", objection, func(t *queue.Task) {
		if t.Rounds == nil {
			t.Rounds = map[string]int{}
		}
		t.Rounds[queue.StageConfirm]++
		stronger := max(t.UnderstandMin, strengthOf(cfg, t.Understood)+1)
		if t.Rounds[queue.StageConfirm] >= 2 || stronger > MaxStrengthFor(cfg, t) {
			q := c.Question
			if q == "" {
				q = "The models disagree about what this task is: " + objection + ". What exactly should the result be?"
			}
			if t.MayAssume() && len(t.Assumptions) < 2 {
				// Go ahead with the contract as written; the objection is on record.
				assume(t, q)
				t.Stage, t.Objection = queue.StageExecute, ""
				return
			}
			t.Status, t.Note = queue.StatusNeedsInput, q
			return
		}
		t.UnderstandMin, t.Objection = stronger, objection
		t.Stage, t.Status, t.Note = queue.StageUnderstand, queue.StatusQueued, "contract disputed by "+spec.Name+"; a stronger model writes it again"
	}}
}

// executeInstruction is the task as the executor gets it.
func executeInstruction(t *queue.Task) string {
	s := t.Prompt
	if t.Contract != nil {
		s += "\n\nCONTRACT (a reviewer will check your result against this):\n" + contractText(t.Contract)
	}
	if t.Feedback != "" {
		s += "\nA reviewer sent the previous result back. Fix these problems (the previous work is already in place):\n" + t.Feedback + "\n"
	}
	return s
}

// --- evaluate ---

type evaluation struct {
	Verdict  string `json:"verdict"`
	Criteria []struct {
		Criterion string `json:"criterion"`
		Met       bool   `json:"met"`
	} `json:"criteria"`
	Problems []string `json:"problems"`
	Summary  string   `json:"summary"`
}

func parseEvaluation(reply string) (evaluation, bool) {
	var e evaluation
	if !parseJSONReply(reply, &e) {
		return e, false
	}
	e.Verdict = strings.ToLower(strings.TrimSpace(e.Verdict))
	switch e.Verdict {
	case "accept", "revise", "reject":
	default:
		return e, false
	}
	if e.Verdict == "accept" {
		for _, c := range e.Criteria {
			if !c.Met { // an accept with unmet criteria is a revise
				e.Verdict = "revise"
				e.Problems = append(e.Problems, "criterion not met: "+c.Criterion)
			}
		}
	}
	return e, true
}

// diffOf returns the task branch's changes and their file list.
func diffOf(t *queue.Task) (diff, names string) {
	if t.Branch == "" || t.Base == "" {
		return "", ""
	}
	diff, _ = tools.RunGit(t.Project, "diff", t.Base+".."+t.Branch)
	names, _ = tools.RunGit(t.Project, "diff", "--name-status", t.Base+".."+t.Branch)
	return diff, names
}

var (
	reTestFile    = regexp.MustCompile(`(^|/)(test_[^/]*|[^/]*_test\.[a-z]+|[^/]*\.(test|spec)\.[a-z]+)$|(^|/)tests?/`)
	reSkip        = regexp.MustCompile(`t\.Skip\(|\.skip\(|@pytest\.mark\.skip|\bxit\(|\bxdescribe\(`)
	rePlaceholder = regexp.MustCompile(`(?i)\bTODO\b|rest (of the file )?unchanged|existing code here|not implemented`)
	reTestFunc    = regexp.MustCompile(`func Test\w*\(|\bdef test_\w*|\b(it|test)\(\s*["'` + "`" + `]`)
)

// inspectDiff looks for the usual ways a result games its checks or is
// unfinished. Each finding is a warning for the evaluator and the submitter.
func inspectDiff(diff, names string) []string {
	var flags []string
	for _, line := range strings.Split(names, "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && f[0] == "D" && reTestFile.MatchString(f[1]) {
			flags = append(flags, "deletes test file "+f[1])
		}
	}
	removedTests, addedTests, skips, placeholders, changed := 0, 0, 0, 0, 0
	for _, line := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(line, "+++"), strings.HasPrefix(line, "---"):
		case strings.HasPrefix(line, "+"):
			changed++
			if reTestFunc.MatchString(line) {
				addedTests++
			}
			if reSkip.MatchString(line) {
				skips++
			}
			if rePlaceholder.MatchString(line) {
				placeholders++
			}
		case strings.HasPrefix(line, "-"):
			changed++
			if reTestFunc.MatchString(line) {
				removedTests++
			}
		}
	}
	if removedTests > addedTests {
		flags = append(flags, fmt.Sprintf("removes %d test(s) and adds %d", removedTests, addedTests))
	}
	if skips > 0 {
		flags = append(flags, fmt.Sprintf("adds %d skipped test(s)", skips))
	}
	if placeholders > 0 {
		flags = append(flags, fmt.Sprintf("adds %d placeholder line(s) (TODO, \"rest unchanged\"...)", placeholders))
	}
	if changed > 800 {
		flags = append(flags, fmt.Sprintf("a large change: %d lines", changed))
	}
	return flags
}

func evaluatePrompt(t *queue.Task, result string, flags []string) string {
	var b strings.Builder
	b.WriteString("You are reviewing the result of a task against its contract. Judge the result strictly but fairly; do NOT redo the task.\n\n")
	b.WriteString("TASK:\n" + t.Prompt + "\n\nCONTRACT:\n" + contractText(t.Contract) + "\n")
	b.WriteString("RESULT:\n" + result + "\n")
	switch t.Checks {
	case "passed":
		test := queue.LoadProjectConfig(t.Project).TestCommand(t.Project)
		b.WriteString("\nAUTOMATIC CHECKS: `" + test + "` passed.\n")
	case "none":
		b.WriteString("\nAUTOMATIC CHECKS: this project has none.\n")
	}
	if len(flags) > 0 {
		b.WriteString("\nWARNINGS from inspecting the change automatically (look at these):\n- " + strings.Join(flags, "\n- ") + "\n")
	}
	b.WriteString(`
Reply with JSON only:
{"verdict": "accept" | "revise" | "reject",
 "criteria": [{"criterion": "...", "met": true | false}],
 "problems": ["specific problems another model could fix; empty if none"],
 "summary": "one or two sentences: what the result does and how well"}

- accept: every success criterion is met and nothing important is wrong.
- revise: close, but specific problems must be fixed first; list them.
- reject: the wrong approach, or it does not do the task; starting over is better.`)
	return b.String()
}

func runEvaluate(ctx context.Context, t *queue.Task, spec config.ModelSpec, cfg config.Config, opts map[string]any, onStats func(llm.Stats)) stageResult {
	result := t.Result
	var flags []string
	changes := false
	if t.Kind == queue.KindAgent {
		diff, names := diffOf(t)
		changes = strings.TrimSpace(diff) != ""
		flags = inspectDiff(diff, names)
		result = "Summary from the model that did it: " + t.Result + "\n\nCHANGES (git diff):\n" + tools.TruncateMiddle(diff, 16000)
		if !changes {
			result = "Summary from the model that did it: " + t.Result + "\n\n(no files were changed)"
		}
	}
	reply, err := ask(ctx, spec, opts, onStats, "evaluate · "+spec.Name, evaluatePrompt(t, result, flags))
	if err != nil {
		return plain(errorOutcome(ctx, err))
	}
	e, ok := parseEvaluation(reply)
	review := queue.Review{Model: spec.Name, Verdict: e.Verdict, Summary: e.Summary, Problems: e.Problems}
	if !ok {
		review = queue.Review{Model: spec.Name, Verdict: "unreadable", Summary: "the evaluation could not be read"}
	}
	ui.Current.Print(fmt.Sprintf("\nevaluation by %s: %s: %s\n", spec.Name, review.Verdict, review.Summary))
	for _, p := range review.Problems {
		ui.Current.Print("  - " + p + "\n")
	}
	finish := func(t *queue.Task, verdict string) {
		second := len(t.Judged) > 0 && verdict == queue.VerdictAccepted
		finalize(t, verdict, flags, changes, cfg)
		if second {
			t.Confidence = clampConfidence(t.Confidence + 0.1)
			t.Evidence = append(t.Evidence, "a second evaluator ("+strings.Join(t.Judged, ", ")+") also accepted it")
		}
		t.Judged = nil
	}
	addReview := func(t *queue.Task) {
		t.Reviews = append(t.Reviews, review)
		if t.Rounds == nil {
			t.Rounds = map[string]int{}
		}
	}
	switch {
	case !ok:
		return stageResult{"uncertain", review.Summary, func(t *queue.Task) { addReview(t); finish(t, queue.VerdictUncertain) }}
	case e.Verdict == "accept" && t.Rigor == "thorough" && len(t.Judged) == 0:
		// Thorough: an acceptance needs a second, independent evaluator.
		return stageResult{"accepted", e.Summary, func(t *queue.Task) {
			addReview(t)
			t.Judged = append(t.Judged, spec.Name)
			t.Status, t.Note = queue.StatusQueued, "accepted by "+spec.Name+"; a second evaluator checks"
		}}
	case e.Verdict == "accept":
		return stageResult{"accepted", e.Summary, func(t *queue.Task) { addReview(t); finish(t, queue.VerdictAccepted) }}
	case e.Verdict == "revise":
		return stageResult{"revise", strings.Join(e.Problems, "; "), func(t *queue.Task) {
			addReview(t)
			if t.Rounds["revise"] >= cfg.Worker.MaxRevisions {
				finish(t, queue.VerdictUncertain)
				return
			}
			t.Rounds["revise"]++
			t.Judged = nil
			t.Feedback = "- " + strings.Join(e.Problems, "\n- ")
			t.Stage, t.Status, t.Note = queue.StageExecute, queue.StatusQueued, fmt.Sprintf("sent back by %s (revision %d of %d)", spec.Name, t.Rounds["revise"], cfg.Worker.MaxRevisions)
		}}
	}
	// reject: a stronger executor starts over, if the task may use one;
	// otherwise the rejection is final and the result stays for the
	// submitter to see.
	stronger := strengthOf(cfg, t.Executor) + 1
	top := MaxStrengthFor(cfg, t)
	if stronger <= top && t.Kind == queue.KindAgent && t.Branch != "" && t.Base != "" {
		RemoveWorktree(t)
		tools.RunGit(t.Project, "branch", "-f", t.Branch, t.Base)
	}
	return stageResult{"rejected", e.Summary, func(t *queue.Task) {
		addReview(t)
		if stronger > top {
			finish(t, queue.VerdictRejected)
			return
		}
		t.MinStrength = max(t.MinStrength, stronger)
		t.Judged = nil
		t.Feedback = "An earlier attempt was rejected: " + e.Summary
		if len(e.Problems) > 0 {
			t.Feedback += "\n- " + strings.Join(e.Problems, "\n- ")
		}
		t.Result = ""
		t.Stage, t.Status, t.Note = queue.StageExecute, queue.StatusQueued, fmt.Sprintf("rejected by %s; a model of strength %d+ starts over", spec.Name, stronger)
	}}
}

// finalize ends the pipeline with a verdict, a confidence and the evidence.
func finalize(t *queue.Task, verdict string, flags []string, changes bool, cfg config.Config) {
	t.Verdict = verdict
	t.Confidence, t.Evidence = confidence(t, flags, cfg)
	for _, q := range t.Assumptions {
		// Nobody answered: the result rests on a guess, however cautious.
		t.Evidence = append(t.Evidence, "went ahead without asking, on the most cautious reading: "+q)
		t.Confidence = clampConfidence(t.Confidence - 0.1)
	}
	t.Stage, t.Feedback = "", ""
	switch {
	case verdict == queue.VerdictRejected:
		t.Status, t.Note = queue.StatusFailed, "rejected: "+lastReviewSummary(t)
	case changes:
		t.Status, t.Note = queue.StatusReview, ""
	default:
		t.Status, t.Note = queue.StatusDone, ""
	}
}

func lastReviewSummary(t *queue.Task) string {
	if len(t.Reviews) == 0 {
		return ""
	}
	return t.Reviews[len(t.Reviews)-1].Summary
}

// confidence works out how far to trust a result from what happened, not
// from what the models say about themselves: the verdict, whether a second
// model agreed on the task, how independent the evaluator was, the checks,
// the warnings and how many rounds it took. The evidence lists each signal.
func confidence(t *queue.Task, flags []string, cfg config.Config) (float64, []string) {
	var ev []string
	c := 0.75
	switch t.Verdict {
	case queue.VerdictRejected:
		c = 0.1
	case queue.VerdictUncertain:
		c = 0.4
	}
	if r := lastReviewSummary(t); r != "" {
		ev = append(ev, fmt.Sprintf("evaluator (%s): %s", t.Reviews[len(t.Reviews)-1].Model, r))
	}
	if n := len(t.Reviews); n > 0 && t.Reviews[n-1].Verdict == "unreadable" {
		ev = append(ev, "the evaluation could not be read")
	}
	if t.Confirmed != "" {
		c += 0.05
		ev = append(ev, fmt.Sprintf("contract by %s, confirmed by %s", t.Understood, t.Confirmed))
	} else if t.Understood != "" {
		ev = append(ev, "contract by "+t.Understood+", not confirmed by a second model")
	}
	if n := len(t.Reviews); n > 0 && t.Executor != "" {
		judge := t.Reviews[n-1].Model
		switch {
		case judge == t.Executor:
			c -= 0.1
			ev = append(ev, "judged by the same model that did the work ("+judge+")")
		case familyOf(cfg, judge) != familyOf(cfg, t.Executor):
			c += 0.05
			ev = append(ev, fmt.Sprintf("done by %s, judged by %s (a different model family)", t.Executor, judge))
		default:
			ev = append(ev, fmt.Sprintf("done by %s, judged by %s (same model family)", t.Executor, judge))
		}
	}
	switch t.Checks {
	case "passed":
		c += 0.1
		ev = append(ev, "the project's checks passed")
	case "none":
		c -= 0.05
		ev = append(ev, "the project has no automated checks")
	}
	if n := t.Rounds["revise"]; n > 0 {
		c -= 0.1 * float64(n)
		ev = append(ev, fmt.Sprintf("needed %d revision(s)", n))
	}
	for _, f := range flags {
		c -= 0.1
		ev = append(ev, "warning: "+f)
	}
	if t.Verdict == queue.VerdictRejected {
		c = 0.1 // the evidence explains the rejection; it isn't a result to use
	}
	return clampConfidence(c), ev
}

// sortByIndependence orders candidates for a checking role: a different
// family from the models being checked first, then a different model of the
// same family, then those models themselves; otherwise keeping the order.
func sortByIndependence(specs []config.ModelSpec, avoid []string, cfg config.Config) {
	if len(avoid) == 0 {
		return
	}
	fams := map[string]bool{}
	for _, a := range avoid {
		if a != "" {
			fams[familyOf(cfg, a)] = true
		}
	}
	rank := func(s config.ModelSpec) int {
		switch {
		case slices.Contains(avoid, s.Name):
			return 2
		case fams[s.ModelFamily()]:
			return 1
		}
		return 0
	}
	sort.SliceStable(specs, func(i, j int) bool { return rank(specs[i]) < rank(specs[j]) })
}
