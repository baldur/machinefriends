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

// NotAProject explains why code mode can't start in dir, and what to do.
func NotAProject(dir string) error {
	return fmt.Errorf("code mode can't work in %s yet: it isn't a git project.\n\n"+
		"Why it matters: in code mode the model edits files and runs commands. To keep that safe it never works in your "+
		"folder itself: it works on a separate copy (a git worktree), in a sandbox that can only write to that copy, and "+
		"nothing reaches your files until you take it with /apply (and /undo takes a step back). That copy is made with "+
		"git, so the folder needs to be a git project.\n\n"+
		"/init sets this folder up for you: it makes it a git project and saves what's in it now as the first version "+
		"(nothing is sent anywhere). Or quit (ctrl-d) and start machinefriends in a project folder that already uses git.",
		tools.ShortHome(dir))
}

// InitProject makes dir a git project for code mode: git init, a .gitignore
// for the usual clutter and secrets when there is none, and a first commit
// of what is there. It refuses the home folder and the top of the disk,
// and folders too big to be one project, and undoes itself on failure.
func InitProject(dir string) (string, error) {
	if _, err := queue.GitRoot(dir); err == nil {
		return "", fmt.Errorf("%s is a git project already", tools.ShortHome(dir))
	}
	home, _ := os.UserHomeDir()
	if dir == home || dir == "/" || filepath.Dir(dir) == "/" {
		return "", fmt.Errorf("%s is too broad to be one project: start machinefriends in the project's own folder", tools.ShortHome(dir))
	}
	notes := []string{}
	ignore := filepath.Join(dir, ".gitignore")
	madeIgnore := false
	if _, err := os.Stat(ignore); os.IsNotExist(err) {
		if err := os.WriteFile(ignore, []byte(defaultGitignore), 0644); err != nil {
			return "", err
		}
		madeIgnore = true
		notes = append(notes, "a .gitignore that leaves out clutter and secrets (.env, node_modules, .venv, build output, .DS_Store)")
	}
	undo := func() {
		os.RemoveAll(filepath.Join(dir, ".git"))
		if madeIgnore {
			os.Remove(ignore)
		}
	}
	if _, err := tools.RunGit(dir, "init", "-q"); err != nil {
		undo()
		return "", err
	}
	list, err := tools.RunGit(dir, "add", "-A", "--dry-run")
	if err != nil {
		undo()
		return "", err
	}
	files := 0
	var bytes int64
	for _, line := range strings.Split(strings.TrimSpace(list), "\n") {
		name, ok := strings.CutPrefix(line, "add '")
		if !ok {
			continue
		}
		files++
		if fi, err := os.Stat(filepath.Join(dir, strings.TrimSuffix(name, "'"))); err == nil {
			bytes += fi.Size()
		}
	}
	if files > 5000 || bytes > 500<<20 {
		undo()
		return "", fmt.Errorf("%s has %d files (%d MB): too much for one project, or it holds data that shouldn't be in git. "+
			"Start machinefriends in the project's own folder, or add a .gitignore first", tools.ShortHome(dir), files, bytes>>20)
	}
	if _, err := tools.RunGit(dir, "add", "-A"); err != nil {
		undo()
		return "", err
	}
	args := []string{"commit", "-q", "--allow-empty", "-m", "First version (set up by MachineFriends for code mode)"}
	if name, _ := tools.RunGit(dir, "config", "user.name"); strings.TrimSpace(name) == "" {
		args = append([]string{"-c", "user.name=MachineFriends", "-c", "user.email=machinefriends@localhost"}, args...)
	}
	if _, err := tools.RunGit(dir, args...); err != nil {
		undo()
		return "", err
	}
	notes = append([]string{fmt.Sprintf("made it a git project and saved its %d files as the first version", files)}, notes...)
	return strings.Join(notes, "; and "), nil
}

const defaultGitignore = `# Left out of git (written by MachineFriends; change as you like)
.DS_Store
.env
.env.*
*.pem
*.key
node_modules/
.venv/
venv/
__pycache__/
*.pyc
dist/
build/
target/
*.log
.mf/
`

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
