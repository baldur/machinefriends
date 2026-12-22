package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/baldur/machinefriends/internal/agent"
	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/llm"
	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/tools"
	"github.com/baldur/machinefriends/internal/ui"
)

// A code session is a slot in code mode in the REPL: a coding agent you
// talk to live, working in its own git worktree on branch mf/<id>. Each
// message runs in a child process (machinefriends code-turn), because the
// file tools work in the process's folder and the sandbox is per process:
// the REPL itself stays where it is and never changes files.

// CodeSession is what a code session keeps in TaskDir(ID)/code.json.
type CodeSession struct {
	ID      string `json:"id"`
	Slot    string `json:"slot"`
	Project string `json:"project"` // the repository's root
	Branch  string `json:"branch"`
	Base    string `json:"base"`              // the commit it started from
	Applied string `json:"applied,omitempty"` // the last commit copied into the project with /apply
}

// CodeTurnSpec is one message for a code session: the model and settings
// of the slot that sends it.
type CodeTurnSpec struct {
	ID       string         `json:"id"`
	Slot     string         `json:"slot"`
	Model    string         `json:"model"`
	NumCtx   int            `json:"num_ctx"`
	Options  map[string]any `json:"options,omitempty"`
	Native   bool           `json:"native"`
	MaxTurns int            `json:"max_turns"`
	Think    string         `json:"think,omitempty"`
}

// CodeEvent is one line of a code turn's output, read by the REPL.
type CodeEvent struct {
	Type    string     `json:"t"`           // text, status, stats, end
	Text    string     `json:"s,omitempty"` // text and status
	Stats   *llm.Stats `json:"stats,omitempty"`
	Summary string     `json:"summary,omitempty"` // end: how the turn went
	Commit  string     `json:"commit,omitempty"`  // end: the turn's commit, if it changed files
}

func codeSessionPath(id string) string { return filepath.Join(queue.TaskDir(id), "code.json") }

// CodeConversationPath is where a code session's conversation is kept.
func CodeConversationPath(id string) string {
	return filepath.Join(queue.TaskDir(id), "conversation.json")
}

func ReadCodeSession(id string) (CodeSession, error) {
	var cs CodeSession
	data, err := os.ReadFile(codeSessionPath(id))
	if err != nil {
		return cs, err
	}
	return cs, json.Unmarshal(data, &cs)
}

func WriteCodeSession(cs CodeSession) error {
	data, err := json.MarshalIndent(cs, "", "  ")
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(codeSessionPath(cs.ID), data)
}

// NotAProject explains why code mode can't start in dir.
func NotAProject(dir string) error {
	return fmt.Errorf("code mode needs a project kept in git, and %s isn't one. It works on its own copy of the project "+
		"(a git worktree) and you take its changes with /apply, so it has to start from a git repository. "+
		"Quit (ctrl-d) and start machinefriends in your project's folder, or run `git init` here first", tools.ShortHome(dir))
}

// StartCodeSession makes a worktree for a slot's code session on a new
// branch from the project's HEAD.
func StartCodeSession(project, slot string) (CodeSession, error) {
	root, err := queue.GitRoot(project)
	if err != nil {
		return CodeSession{}, NotAProject(project)
	}
	cs := CodeSession{ID: "code-" + queue.NewTaskID(), Slot: slot, Project: root}
	cs.Branch = "mf/" + cs.ID
	if err := os.MkdirAll(queue.TaskDir(cs.ID), 0755); err != nil {
		return cs, err
	}
	if _, err := tools.RunGit(root, "worktree", "add", "-q", "-b", cs.Branch, queue.WorktreeDir(cs.ID), "HEAD"); err != nil {
		return cs, err
	}
	base, err := tools.RunGit(root, "rev-parse", cs.Branch)
	if err != nil {
		return cs, err
	}
	cs.Base = strings.TrimSpace(base)
	return cs, WriteCodeSession(cs)
}

// EndCodeSession removes a code session's worktree, branch and files.
func EndCodeSession(cs CodeSession) error {
	RemoveWorktree(&queue.Task{ID: cs.ID, Project: cs.Project})
	if _, err := tools.RunGit(cs.Project, "branch", "-D", cs.Branch); err != nil {
		return err
	}
	return os.RemoveAll(queue.TaskDir(cs.ID))
}

// eventUI is the child's UI: every line of output becomes a JSON event.
type eventUI struct {
	mu sync.Mutex
	w  io.Writer
}

func (u *eventUI) emit(e CodeEvent) {
	u.mu.Lock()
	defer u.mu.Unlock()
	data, _ := json.Marshal(e)
	u.w.Write(append(data, '\n'))
}

func (u *eventUI) Print(s string)                   { u.emit(CodeEvent{Type: "text", Text: s}) }
func (u *eventUI) Route(string)                     {}
func (u *eventUI) SlotBegin(string, string, string) {}
func (u *eventUI) SlotText(_ string, s string)      { u.emit(CodeEvent{Type: "text", Text: s}) }
func (u *eventUI) SlotStatus(_ string, s string)    { u.emit(CodeEvent{Type: "status", Text: s}) }
func (u *eventUI) SlotStats(_ string, st llm.Stats) { u.emit(CodeEvent{Type: "stats", Stats: &st}) }
func (u *eventUI) SlotEnd(string, string)           {}

// RunCodeTurn runs one message of a code session in its worktree, in the
// same sandbox as a queued task, and commits what it changed as one commit
// on the session's branch, so /undo can take it back. Events go to out.
func RunCodeTurn(spec CodeTurnSpec, message string, out io.Writer) error {
	eu := &eventUI{w: out}
	ui.Current = eu
	end := func(summary, commit string) error {
		eu.emit(CodeEvent{Type: "end", Summary: summary, Commit: commit})
		return nil
	}
	cs, err := ReadCodeSession(spec.ID)
	if err != nil {
		return end("this code session is gone ("+err.Error()+"); /discard starts a new one", "")
	}
	cfg, err := config.Load()
	if err != nil {
		return end(err.Error(), "")
	}
	wt := queue.WorktreeDir(cs.ID)
	if err := os.Chdir(wt); err != nil {
		return end("the worktree is gone: "+err.Error()+"; /discard starts a new session", "")
	}
	w, err := tools.OpenWorktree(cs.Project, wt)
	if err != nil {
		return end(err.Error(), "")
	}
	pc := queue.LoadProjectConfig(cs.Project)
	pseudo := &queue.Task{ID: cs.ID, Project: cs.Project, Title: agent.FirstLine(message)}
	if cfg.Sandbox {
		switch tools.SandboxState() {
		case tools.SandboxMissing:
			return end("the sandbox is on but sandbox-exec can't be used on this Mac, so commands would run unconfined; nothing was run", "")
		case tools.SandboxNested:
		default:
			sb, err := taskSandbox(pseudo, wt, w, cfg, pc)
			if err != nil {
				return end(err.Error(), "")
			}
			sb.DenyPorts = sandboxDenyPorts(cfg, pc)
			sb.PassEnv = pc.PassEnv
			tools.Current = sb
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := projectSetup(ctx, wt, pc); err != nil {
		return end("the project's setup failed: "+err.Error(), "")
	}

	a := agent.NewAgent(spec.Model, spec.NumCtx)
	a.Name, a.Stream, a.Native, a.Think = spec.Slot, true, spec.Native, spec.Think
	if spec.MaxTurns > 0 {
		a.MaxTurns = spec.MaxTurns
	}
	for k, v := range spec.Options {
		a.Options[k] = v
	}
	network := "no network (only this Mac)"
	if pc.Network {
		network = "network allowed by the project"
	}
	a.Extra = fmt.Sprintf("You work live with the user, who reads along and replies. You are in a separate git worktree of "+
		"the project %s, on branch %s: nothing you do touches the user's own working copy until they apply it. Commands run in a "+
		"sandbox (writes only inside this worktree, %s). When the work is done, or you need the user's view, stop and say "+
		"so briefly: they can answer, see the changes with /changes, take them with /apply or undo your last turn with /undo.",
		cs.Project, cs.Branch, network)
	conv := CodeConversationPath(cs.ID)
	if data, err := os.ReadFile(conv); err == nil {
		json.Unmarshal(data, &a.Messages)
	}
	if len(a.Messages) == 0 {
		a.Reset()
	}
	for _, m := range a.Messages { // files read in earlier turns can be edited without reading again
		if m.Role == "assistant" {
			acts, _ := agent.ParseActions(m.Content)
			for _, act := range acts {
				if act.Kind == "read" || act.Kind == "write" || act.Kind == "edit" {
					a.MarkSeen(act.Path)
				}
			}
			for _, tc := range m.ToolCalls {
				if p, ok := tc.Function.Arguments["path"].(string); ok {
					a.MarkSeen(p)
				}
			}
		}
	}

	runErr := a.Run(ctx, message)
	data, _ := json.Marshal(a.Messages)
	os.WriteFile(conv, data, 0644)

	summary := ""
	switch {
	case runErr == nil:
	case errors.Is(runErr, context.Canceled):
		summary = "stopped"
	case errors.Is(runErr, agent.ErrMaxTurns):
		summary = fmt.Sprintf("used its %d steps; say \"continue\" to go on", a.MaxTurns)
	default:
		summary = runErr.Error()
	}
	committed, err := commitWork(pseudo, config.ModelSpec{Name: spec.Slot, Model: spec.Model}, a.DoneSummary)
	if err != nil {
		return end(strings.TrimSpace(summary+"; could not commit the changes: "+err.Error()), "")
	}
	commit := ""
	if committed {
		c, _ := w.Git("rev-parse", "HEAD")
		commit = strings.TrimSpace(c)
	}
	return end(summary, commit)
}
