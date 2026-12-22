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

const guideOverview = `MachineFriends keeps a Mac busy with useful work while its owner isn't using it: a queue of tasks run by local models (Ollama) when the Mac is free, with Amazon Bedrock (model names starting "bedrock:") as an optional overflow. It is for macOS on Apple Silicon only: it reads the Mac's state with macOS tools (ioreg, pmset, vm_stat, sysctl), runs task commands under sandbox-exec and starts the worker with launchd.

The worker is the main part: a background process (` + "`machinefriends worker install`" + ` starts it now and at every login through a LaunchAgent; worker restart/uninstall) that keeps the Mac busy with queued work whenever the person isn't using it. Any project on the Mac can queue a task (machinefriends submit). Every task except a command goes through four stages, each run by a model the worker picks for it: understand (a model writes a contract: goal, output, success criteria, needs; or splits the task, hands it to a stronger model, or asks a question: status needs-input, reply with /answer), confirm (a different model checks the contract matches the task; on disagreement a stronger model rewrites it, then the person is asked; --rigor quick skips this), execute (a model does it against the contract; code runs in a git worktree on branch mf/<id> and counts as done only when the project's checks pass: go test ./..., or "test" in .machinefriends.json) and evaluate (a model at least as strong, preferably another family, judges the result against the success criteria, with automatic warnings about deleted/skipped tests or placeholders; it accepts, sends it back to revise up to twice, or rejects it so a stronger model starts over). The task ends with a verdict (accepted, uncertain, rejected), a confidence worked out from the evidence (second-model agreement, independent evaluator, checks, revisions, warnings) and that evidence. Each role has its own sampling settings (config "roles", e.g. low temperature to understand and evaluate; per task with submit --set execute.temp=0.9) and may prefer models ("prefer"; by default Amazon Ergo, cloud-ergo, is the final evaluator whenever the task may use the cloud and Ergo didn't do the work). Models that refuse a setting (Ergo refuses temperature) are retried without it. submit --wait --json and wait ID --json return the result as JSON with exit codes (0 accepted, 3 rejected, 4 uncertain, 5 needs input, 6 failed/blocked/cancelled, 7 timeout), for scripts and agents. Data tasks (submit --input FILE_OR_FOLDER, optionally --schema 'label=a|b|c,count=number') work on attached files (copied into the task): per item (one result per file, images go to vision models (models with "vision": true); results in out/results.csv) or as a whole (out/result.md); per-item results are checked mechanically and a sample is checked by another model. --rigor quick skips confirm, thorough needs two evaluators to accept and gives data tasks a second model's pass with an agreement rate. A task's commands run in a macOS sandbox (writes only to its worktree and its own build caches, reads in the home folder only the worktree and toolchains (readable/writable in .machinefriends.json add folders), no credentials, a short list of environment variables (pass_env adds more), no network or Unix sockets unless the project's .machinefriends.json says "network": true, and never Ollama's port or those in sandbox_deny_ports/deny_ports); without sandbox-exec a code task is blocked rather than run unconfined, and the worker's own git and file tools never follow a task's .git file or symlinks out of the worktree. apply counts as a good result, discard as bad, and /mark ID good|bad records others; /calibration shows how well confidence matched those decisions. Finished code waits in review for /apply (copies the change into the working tree, uncommitted) or /discard, unless the project's .machinefriends.json has "auto_apply" ({"min_confidence": 0.8, "branch": "main"}): then an accepted change with passing checks and enough confidence is committed to the checked-out branch by the worker (never pushed, never with uncommitted changes in the way, never a change to .machinefriends.json), and machinefriends revert ID undoes it. Nothing waits needlessly: data tasks are checked item by item (items judged wrong are redone alone with the checker's reason, items judged correct are kept, results.jsonl/_check and results.csv/check mark each), data tasks and chore work go ahead on the most cautious reading instead of asking (Assumptions; answer ID afterwards reruns with the answer; code tasks ask unless the project sets question_hours), a chore's task stuck for worker.unblock_hours (6) is cancelled so the chore carries on, and standing orders whose runs fail or make no progress (same backlog, or "progress": false in $MF_REPORT) wait twice as long each time up to 6 h. machinefriends inbox lists what needs the person (questions, reviews with why they weren't auto-applied, blocked tasks, recurring work whose latest run failed, recent one-off failures) and what auto-apply committed in the last week; the worker shows a macOS notification when something new lands there (worker.no_notifications turns it off). A chore whose batches fail twice in a row backs off and stops chaining, and its failing batches get their own inbox line; status shows each order's batches done and failed in the last 24 h and "no change since" when its backlog stalls. A model Ollama can't load is benched (30 min, doubling to a day while it keeps failing) and listed in the inbox. Once a day (worker.summary_at, default 08:00, "off") a notification summarises what each standing order got done and what is stuck; machinefriends summary shows it in full. Local models run only when the Mac is free (no heavy apps like video editors, no keyboard/mouse use for a few minutes, on power, no memory pressure); running local tasks pause when it gets busy. Waiting work overflows to the cloud when the queue is deep or a task has waited long, within a daily budget; submit --ok 5 (or machinefriends ok ID 5, retry ID --ok 5) gives one task its own allowance apart from that budget, and it uses the cloud rather than wait; machinefriends ok NAME 50 does the same for all of a standing order's tasks, chore set NAME model=cloud-ergo picks the model that does their work while it lasts, and chore set NAME light lets its own command run while the person uses the Mac. Models have a strength 1-5; escalation moves a task to a stronger model. Projects can forbid the cloud ("cloud": "never" in .machinefriends.json) and allow extra commands ("exec"). Standing orders queue recurring work, every interval_minutes or daily "at": "05:00": either inline in config.json (name, project, command) or a chore, a project whose own .machinefriends.json has a "chore" block (name, command, interval_minutes or at, priority, goal, share) and which is added with machinefriends chore add PATH (chore list/on/off/remove NAME); a command reports what it did by writing $MF_REPORT (otherwise exit 0 is only "uncertain"), optionally with remaining/done/unit (progress towards the order's "goal", shown in status) and next (a task ID or "now": queue the next run straight away, starting once that task has finished, instead of waiting for the interval); timeouts count toward max_attempts. Every task has a source (its standing order, or its project); within a priority the source with the least machine time in the last 24 h goes next (weighted by the order's "share"), so no one kind of work takes over, and a task that has waited over 6 h for its turn goes ahead of higher priorities; chore set NAME share=3|share=auto|background|every=MIN|at=HH:MM|priority=N overrides how an order shares the Mac (share=auto follows the machine time a chore with remaining work still needs, so such chores finish together; background runs only when nothing else waits; status shows each order's actual part of the time next to its aim and the time left), and machinefriends focus NAME... [--until done|--for 8h] (focus off) runs only those standing orders, holding the others' tasks while hand-submitted work still runs; tasks a command submits inherit its source and priority (MF_SOURCE, MF_PRIORITY). status shows goals, last runs and each source's machine time. The worker samples the Mac every 30 s (free or busy and why, local tasks running, GPU and CPU load, memory, models loaded) and logs every local model call's tokens and timings under ~/.machinefriends/metrics; machinefriends usage [--since 7d] (/usage) reports how much of the Mac's free time was used, why it sat idle (nothing queued, or tasks stuck), GPU/CPU/memory while working, tokens and tok/s per model, and estimated memory bandwidth while generating (tokens/s × weights size, against the chip's peak or worker.memory_bandwidth_gbs). /queue --done and --since 7d list finished work. Chores (docs/chores.md) are recurring work on the person's own things (mail, files, photos, feeds), kept in their own projects, never in MachineFriends: each tick gathers items (one file each), submits a data task with a fixed vocabulary and exits, and collects the result on a later tick; for results that change things, machinefriends apply ID runs the project's "apply" command (.machinefriends.json) after the person reviews. examples/chores/folder-labels in the source is a complete small chore. Other programs on the Mac use MachineFriends through a versioned client contract (docs/clients.md): machinefriends capabilities --json says what it offers and whether the worker runs (also in ~/.machinefriends/capabilities.json, rewritten with every heartbeat), submit --json returns the task at once, and machinefriends lease [--memory 8G] [--minutes 30] [--now] -- CMD waits for a turn on the machine for a program's own GPU work (embeddings, transcription), runs CMD and ends the turn when it exits; leases count toward fair shares and are never paused. Clients must work without MachineFriends and use it only for what it advertises; there is no network port.

The REPL (started with ` + "`machinefriends`" + `, this program) is for trying models and learning how MachineFriends works. A session has slots; each slot is a model with its own settings (sampling options, context size, system prompt), mode and conversation. A message goes to the target slots (/use) or to the slots named with @name / @all at its start, and replies appear side by side. Modes: chat (just talks; good for comparing models or settings), guide (you: answers questions about MachineFriends and can read files) and agent (a message becomes a task on the worklist, pinned to the slot's model). The REPL itself never changes files. /share on gives all slots one shared transcript. The session is saved in .mf/session.json; --resume restores it. In the full-screen view ctrl-w shows the worklist, esc the console, ctrl-c cancels; the mouse wheel scrolls the column under it (or the console or worklist), pgup/pgdn and shift-up/down scroll every column, home/end (with nothing typed) go to the top or the latest, a column scrolled back says how many lines are below and keeps its place while replies stream in, f2 hands the mouse to the terminal for selecting text (and back), /copy [SLOT] [N|all] copies a reply exactly as written (or the whole conversation) to the clipboard, f3 or /view single|split switches between all slots side by side and one window with the slot you talk to (f4: the next slot), and a resumed session (--resume) shows its earlier conversations.`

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
