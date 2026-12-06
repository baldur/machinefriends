package repl

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/baldur/machinefriends/internal/agent"
	"github.com/baldur/machinefriends/internal/cli"
	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/session"
	"github.com/baldur/machinefriends/internal/ui"
)

const guideSlot = "guide"

const guideOverview = `MachineFriends is a workbench for local models (Ollama) and cloud models (Amazon Bedrock, names starting "bedrock:"). It has two halves.

The REPL (started with ` + "`machinefriends`" + `, this program) is for talking to models. A session has slots; each slot is a model with its own settings (sampling options, context size, system prompt), mode and conversation. A message goes to the target slots (/use) or to the slots named with @name / @all at its start, and replies appear side by side. Modes: chat (just talks; good for comparing models or settings), guide (you: answers questions about MachineFriends and can read files) and agent (a message becomes a task on the worklist, pinned to the slot's model). The REPL itself never changes files. /share on gives all slots one shared transcript. The session is saved in .mf/session.json; --resume restores it. In the full-screen view ctrl-w shows the worklist, esc the console, ctrl-c cancels.

The worklist is a queue of tasks from any project on the Mac, run by a background worker (` + "`machinefriends worker`" + `, often started at login by a LaunchAgent). Every task except a command goes through four stages, each run by a model the worker picks for it: understand (a model writes a contract: goal, output, success criteria, needs; or splits the task, hands it to a stronger model, or asks a question: status needs-input, reply with /answer), confirm (a different model checks the contract matches the task; on disagreement a stronger model rewrites it, then the person is asked; --rigor quick skips this), execute (a model does it against the contract; code runs in a git worktree on branch mf/<id> and counts as done only when the project's checks pass: go test ./..., or "test" in .machinefriends.json) and evaluate (a model at least as strong, preferably another family, judges the result against the success criteria, with automatic warnings about deleted/skipped tests or placeholders; it accepts, sends it back to revise up to twice, or rejects it so a stronger model starts over). The task ends with a verdict (accepted, uncertain, rejected), a confidence worked out from the evidence (second-model agreement, independent evaluator, checks, revisions, warnings) and that evidence. Each role has its own sampling settings (config "roles", e.g. low temperature to understand and evaluate; per task with submit --set execute.temp=0.9) and may prefer models ("prefer"; by default Amazon Ergo, cloud-ergo, is the final evaluator whenever the task may use the cloud and Ergo didn't do the work). Models that refuse a setting (Ergo refuses temperature) are retried without it. submit --wait --json and wait ID --json return the result as JSON with exit codes (0 accepted, 3 rejected, 4 uncertain, 5 needs input, 6 failed/blocked/cancelled, 7 timeout), for scripts and agents. Data tasks (submit --input FILE_OR_FOLDER, optionally --schema 'label=a|b|c,count=number') work on attached files (copied into the task): per item (one result per file, images go to vision models such as local-vision qwen2.5vl, cloud-gemma, cloud-ministral; results in out/results.csv) or as a whole (out/result.md); per-item results are checked mechanically and a sample is checked by another model. --rigor quick skips confirm, thorough needs two evaluators to accept and gives data tasks a second model's pass with an agreement rate. A task's commands run in a macOS sandbox (writes only to its worktree, no credentials, no network unless the project's .machinefriends.json says "network": true). apply counts as a good result, discard as bad, and /mark ID good|bad records others; /calibration shows how well confidence matched those decisions. Finished code waits in review for /apply (copies the change into the working tree, uncommitted) or /discard. Local models run only when the Mac is free (no heavy apps like video editors, no keyboard/mouse use for a few minutes, on power, no memory pressure); running local tasks pause when it gets busy. Waiting work overflows to the cloud when the queue is deep or a task has waited long, within a daily budget. Models have a strength 1-5; escalation moves a task to a stronger model. Projects can forbid the cloud ("cloud": "never" in .machinefriends.json) and allow extra commands ("exec"). Standing orders in the config queue recurring work (e.g. nightshift), every interval_minutes or daily "at": "05:00"; a command reports what it did by writing $MF_REPORT (otherwise exit 0 is only "uncertain"), optionally with remaining/done/unit (progress towards the order's "goal", shown in status) and next (a task ID or "now": queue the next run straight away, starting once that task has finished, instead of waiting for the interval); timeouts count toward max_attempts. Every task has a source (its standing order, or its project); within a priority the source with the least machine time in the last 24 h goes next (weighted by the order's "share"), so no one kind of work takes over; tasks a command submits inherit its source and priority (MF_SOURCE, MF_PRIORITY). status shows goals, last runs and each source's machine time. /queue --done and --since 7d list finished work. Chores (docs/chores.md) are recurring work on the person's own things: a separate project gathers items (one file each) and submits a data task with a fixed vocabulary; the person reviews; machinefriends apply ID runs the project's "apply" command (.machinefriends.json) on the results. The first chore is ~/Documents/Code/chores/gmail: a local model adds MF/ labels to inbox mail (a category plus MF/Probably-trash, MF/Can-archive or MF/Review), and the person acts in Gmail; each tick it learns from what they did (deleted, archived, relabelled, took off a suggestion, marked spam or not important) as sender history in each new email and corrections in its instructions, and marks settled batches good or bad for calibration. It reaches Gmail through Mail.app (Google's own sign-in, which works with Advanced Protection; no password in the chore) and only adds labels (never deletes, archives or sends); chore.py status shows what it learned, and the labels come off in Gmail (Remove label on each MF/ label).`

// guideInfo is the reference a guide slot gets with every message: what
// MachineFriends is, its commands, the current state and the config.
func guideInfo(s *session.Session) string {
	var b strings.Builder
	b.WriteString(guideOverview + "\n\n")
	b.WriteString("## REPL commands\n" + ui.StripANSI(commandHelp()) + "\n")
	b.WriteString("## Command line\n" + cli.QueueHelp + "\n")
	b.WriteString("## Slot settings (/set NAME=VALUE; /params shows values and model defaults)\n")
	b.WriteString("- model, ctx (context window, e.g. 32k), mode (chat, guide, agent)\n")
	for _, p := range agent.KnownParams {
		fmt.Fprintf(&b, "- %s: %s\n", p.Name, p.Help)
	}
	b.WriteString("\n## Slots in this session\n")
	for _, a := range s.Slots {
		fmt.Fprintf(&b, "- %s\n", ui.StripANSI(agent.Header(a)))
	}
	b.WriteString("\n## Current state (machinefriends status)\n" + ui.StripANSI(cli.StatusText()) + "\n")
	if cfg, err := config.Load(); err == nil {
		if data, err := json.MarshalIndent(cfg, "", " "); err == nil {
			b.WriteString("## Config (" + config.Path() + ")\n```json\n" + string(data) + "\n```\n")
		}
	}
	return b.String()
}

// ask sends a question to the first slot in guide mode, adding a guide slot
// (with the first slot's model) if there is none.
func ask(ctx context.Context, s *session.Session, question string) error {
	if strings.TrimSpace(question) == "" {
		errorf("usage: /ask QUESTION, e.g. /ask how do I compare two models?")
		return nil
	}
	for _, a := range s.Slots {
		if a.Mode == "guide" {
			return s.Send(ctx, "@"+a.Name+" "+question)
		}
	}
	if s.Slot(guideSlot) == nil {
		a, err := s.AddSlot(guideSlot, s.Slots[0].Model, s.Slots[0], nil)
		if err != nil {
			return err
		}
		a.Mode = "guide"
		ui.Say("  added slot %s (%s, guide mode); /model or /rm %s to change it\n", guideSlot, a.Model, guideSlot)
	}
	return s.Send(ctx, "@"+guideSlot+" "+question)
}
