package session

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/baldur/machinefriends/internal/agent"
	"github.com/baldur/machinefriends/internal/llm"
	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/tools"
	"github.com/baldur/machinefriends/internal/ui"
	"github.com/baldur/machinefriends/internal/worker"
)

// Code mode: a slot that codes with you live, in its own worktree on
// branch mf/code-<id>. See worker/code.go for the turn itself; the REPL
// only starts it and shows what it does.

// runCodeTurn runs one turn in a child process and hands each event to
// onEvent (a variable so tests can fake the child).
var runCodeTurn = func(ctx context.Context, spec worker.CodeTurnSpec, message string, onEvent func(worker.CodeEvent)) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	specJSON, _ := json.Marshal(spec)
	cmd := exec.CommandContext(ctx, exe, "code-turn", string(specJSON))
	cmd.Stdin = strings.NewReader(message)
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) } // it stops and commits what it has
	cmd.WaitDelay = 20 * time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
	for sc.Scan() {
		var e worker.CodeEvent
		if json.Unmarshal(sc.Bytes(), &e) == nil {
			onEvent(e)
		}
	}
	if err := cmd.Wait(); err != nil && ctx.Err() == nil {
		return fmt.Errorf("the coding turn failed: %v %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// CodeSessionOf is a code slot's session, starting one (a new worktree
// from the project's HEAD) when it has none yet.
func CodeSessionOf(a *agent.Agent, start bool) (worker.CodeSession, error) {
	if a.Code != "" {
		if cs, err := worker.ReadCodeSession(a.Code); err == nil {
			return cs, nil
		}
	}
	if !start {
		return worker.CodeSession{}, fmt.Errorf("%s has no code session yet: send it a message in code mode", a.Name)
	}
	cwd, _ := os.Getwd()
	cs, err := worker.StartCodeSession(cwd, a.Name)
	if err != nil {
		return cs, err
	}
	a.Code = cs.ID
	a.Reset() // a new worktree: the conversation starts again too
	note := fmt.Sprintf("working in its own worktree, on branch %s from your last commit", cs.Branch)
	if st, _ := tools.RunGit(cs.Project, "status", "--porcelain"); strings.TrimSpace(st) != "" {
		note += " (your uncommitted changes aren't in it)"
	}
	ui.Current.SlotText(a.Name, ui.ColorDim+note+ui.ColorReset+"\n\n")
	return cs, nil
}

// codeTurn sends one message to a code slot. The reply is what the model
// said (without its tool calls); the summary says what changed.
func (s *Session) codeTurn(ctx context.Context, a *agent.Agent, text string) (reply, summary string, err error) {
	cs, err := CodeSessionOf(a, true)
	if err != nil {
		return "", "", err
	}
	saveCodeConversation(cs.ID, a) // the slot's conversation is the one that counts (/clear, --resume)
	spec := worker.CodeTurnSpec{ID: cs.ID, Slot: a.Name, Model: a.Model, NumCtx: a.NumCtx, Options: a.Options,
		Native: a.Native, MaxTurns: a.MaxTurns, Think: a.Think}
	var end worker.CodeEvent
	err = runCodeTurn(ctx, spec, text, func(e worker.CodeEvent) {
		switch e.Type {
		case "text":
			ui.Current.SlotText(a.Name, e.Text)
		case "status":
			ui.Current.SlotStatus(a.Name, e.Text)
		case "stats":
			if e.Stats != nil {
				a.LastStats = *e.Stats
				ui.Current.SlotStats(a.Name, *e.Stats)
			}
		case "end":
			end = e
		}
	})
	ui.Current.SlotStatus(a.Name, "")
	if data, rerr := os.ReadFile(worker.CodeConversationPath(cs.ID)); rerr == nil {
		json.Unmarshal(data, &a.Messages)
	}
	for i := len(a.Messages) - 1; i >= 0; i-- {
		if m := a.Messages[i]; m.Role == "assistant" {
			_, said := agent.ParseActions(m.Content)
			reply = strings.TrimSpace(agent.ReThink.ReplaceAllString(said, ""))
			break
		}
	}
	var parts []string
	if end.Commit != "" {
		stat, _ := tools.RunGit(cs.Project, "diff", "--shortstat", end.Commit+"^", end.Commit)
		parts = append(parts, ui.ColorGreen+"✓ "+strings.TrimSpace(stat)+ui.ColorReset+ui.ColorDim+" · /changes · /apply · /undo"+ui.ColorReset)
	}
	if end.Summary != "" {
		parts = append(parts, ui.ColorYellow+end.Summary+ui.ColorReset)
	}
	if len(parts) == 0 && err == nil {
		parts = append(parts, endSummary(a.LastStats, nil))
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	return reply, strings.Join(parts, " · "), err
}

// codeRange is the commits /changes shows and /apply takes: everything
// since the last /apply (or since it started).
func codeRange(cs worker.CodeSession) string {
	from := cs.Base
	if cs.Applied != "" {
		from = cs.Applied
	}
	return from + ".." + cs.Branch
}

// CodeChanges shows what a code slot changed that isn't applied yet.
func CodeChanges(a *agent.Agent) error {
	cs, err := CodeSessionOf(a, false)
	if err != nil {
		return err
	}
	stat, err := tools.RunGit(cs.Project, "diff", "--stat", codeRange(cs))
	if err != nil {
		return err
	}
	if strings.TrimSpace(stat) == "" {
		ui.Say("  %s has no changes to apply (branch %s)\n", a.Name, cs.Branch)
		return nil
	}
	diff, _ := tools.RunGit(cs.Project, "diff", "--no-color", codeRange(cs))
	ui.Say("  %s on %s, not applied yet:\n%s\n%s", a.Name, cs.Branch, tools.Indent(stat, "  "), tools.ColorizeDiff(diff))
	return nil
}

// CodeApply copies what a code slot changed since the last /apply into the
// project's working tree (not committed, as /apply does for a task).
func CodeApply(a *agent.Agent) error {
	cs, err := CodeSessionOf(a, false)
	if err != nil {
		return err
	}
	diff, err := tools.RunGit(cs.Project, "diff", "--binary", codeRange(cs))
	if err != nil {
		return err
	}
	if strings.TrimSpace(diff) == "" {
		ui.Say("  nothing new to apply from %s\n", a.Name)
		return nil
	}
	if out, err := tools.GitApply(cs.Project, diff).CombinedOutput(); err != nil {
		return fmt.Errorf("git apply failed (your working tree may have conflicting changes): %s", strings.TrimSpace(string(out)))
	}
	tip, _ := tools.RunGit(cs.Project, "rev-parse", cs.Branch)
	cs.Applied = strings.TrimSpace(tip)
	if err := worker.WriteCodeSession(cs); err != nil {
		return err
	}
	stat, _ := tools.RunGit(cs.Project, "diff", "--shortstat")
	ui.Say("  applied %s's changes to your working tree (not committed): %s\n", a.Name, strings.TrimSpace(stat))
	return nil
}

// CodeUndo takes back a code slot's last turn that changed files (not one
// already applied) and tells the model so.
func CodeUndo(a *agent.Agent) error {
	cs, err := CodeSessionOf(a, false)
	if err != nil {
		return err
	}
	w, err := tools.OpenWorktree(cs.Project, worktreeOf(cs))
	if err != nil {
		return err
	}
	head, _ := w.Git("rev-parse", "HEAD")
	head = strings.TrimSpace(head)
	if head == cs.Base || head == cs.Applied {
		return errors.New("nothing to undo: no turn since it started or since your last /apply changed files")
	}
	msg, _ := w.Git("log", "-1", "--format=%s", "HEAD")
	if _, err := w.Git("reset", "-q", "--hard", "HEAD^"); err != nil {
		return err
	}
	w.Git("clean", "-fdq", "-e", ".mf")
	a.Add(llmUser(agent.ToolResultPrefix + "The user undid your last change (" + strings.TrimSpace(msg) + "): the files are back as before it. Read them again before editing."))
	a.Seen = map[string]bool{}
	saveCodeConversation(cs.ID, a)
	ui.Say("  undid %s's last change: %s\n", a.Name, strings.TrimSpace(msg))
	return nil
}

// CodeDiscard throws a code slot's worktree, branch and conversation away;
// its next message starts a new session.
func CodeDiscard(a *agent.Agent) error {
	cs, err := CodeSessionOf(a, false)
	if err != nil {
		return err
	}
	if err := worker.EndCodeSession(cs); err != nil {
		return err
	}
	a.Code = ""
	a.Reset()
	ui.Say("  discarded %s's worktree and branch %s; its next message starts afresh\n", a.Name, cs.Branch)
	return nil
}

func worktreeOf(cs worker.CodeSession) string { return queueWorktree(cs.ID) }

func queueWorktree(id string) string { return queue.WorktreeDir(id) }

func llmUser(s string) llm.Message { return llm.Message{Role: "user", Content: s} }

func saveCodeConversation(id string, a *agent.Agent) {
	if data, err := json.Marshal(a.Messages); err == nil {
		os.WriteFile(worker.CodeConversationPath(id), data, 0644)
	}
}
