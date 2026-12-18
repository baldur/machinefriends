package worker

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/testkit"
	"github.com/baldur/machinefriends/internal/tools"
)

// evilGitDir makes a git folder whose config runs a command (through
// core.fsmonitor and a hook) that creates marker.
func evilGitDir(t *testing.T, marker string) string {
	t.Helper()
	evil := filepath.Join(t.TempDir(), "evil")
	if out, err := exec.Command("git", "init", "-q", evil).CombinedOutput(); err != nil {
		t.Fatalf("git init: %s", out)
	}
	gitDir := filepath.Join(evil, ".git")
	hook := "#!/bin/sh\ntouch " + marker + "\n"
	os.WriteFile(filepath.Join(gitDir, "hooks", "pre-commit"), []byte(hook), 0755)
	os.WriteFile(filepath.Join(gitDir, "hooks", "post-commit"), []byte(hook), 0755)
	f, _ := os.OpenFile(filepath.Join(gitDir, "config"), os.O_APPEND|os.O_WRONLY, 0644)
	f.WriteString("[core]\n\tfsmonitor = \"touch " + marker + "; false\"\n")
	f.Close()
	return gitDir
}

func escapeTask(t *testing.T) (*queue.Task, string) {
	t.Helper()
	repo := testkit.GitRepo(t)
	testkit.Home(t)
	testkit.UseCapture(t)
	task := &queue.Task{ID: "esc", Prompt: "x", Project: repo}
	queue.Add(task)
	wt, err := PrepareWorktree(task)
	if err != nil {
		t.Fatal(err)
	}
	return task, wt
}

// A task's code can rewrite its worktree's .git file. The worker's own git
// calls (commit, reset) run outside the sandbox, so they must not follow it
// to a git folder whose config runs commands.
func TestHostGitIgnoresARedirectedDotGitFile(t *testing.T) {
	task, wt := escapeTask(t)
	marker := filepath.Join(t.TempDir(), "pwned")
	evil := evilGitDir(t, marker)
	os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: "+evil+"\n"), 0644)
	os.WriteFile(filepath.Join(wt, "new.txt"), []byte("hi\n"), 0644)

	committed, err := commitWork(task, testkit.Spec("m", 1, false), "a change")
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("committing ran a command from the redirected git folder's config")
	}
	if err != nil || !committed {
		t.Fatalf("the commit should still be made in the real repository: %v %v", committed, err)
	}
	if out, _ := tools.RunGit(task.Project, "log", "--oneline", "-1", task.Branch); !strings.Contains(out, "mf: ") {
		t.Errorf("the task's branch should have the commit: %q", out)
	}
	resetWorktree(task, task.Base)
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("resetting ran a command from the redirected git folder's config")
	}
}

// The worktree's git metadata folder holds commondir, which says where the
// repository's config is. Even if it was changed, the worker's git uses the
// project's own repository.
func TestHostGitIgnoresARedirectedCommondir(t *testing.T) {
	task, wt := escapeTask(t)
	marker := filepath.Join(t.TempDir(), "pwned")
	evil := evilGitDir(t, marker)
	w, err := tools.OpenWorktree(task.Project, wt)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(w.GitDir, "commondir"), []byte(evil+"\n"), 0644)
	os.WriteFile(filepath.Join(wt, "new.txt"), []byte("hi\n"), 0644)
	if _, err := commitWork(task, testkit.Spec("m", 1, false), "a change"); err != nil {
		t.Logf("commit: %v", err)
	}
	resetWorktree(task, task.Base)
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("a redirected commondir made the worker run a command")
	}
}

// The project's own hooks aren't run on the task's commits either: they
// run the project's tools on files a model wrote, outside the sandbox.
func TestHostGitDoesNotRunTheProjectsHooks(t *testing.T) {
	task, wt := escapeTask(t)
	marker := filepath.Join(t.TempDir(), "hooked")
	os.WriteFile(filepath.Join(task.Project, ".git", "hooks", "post-commit"), []byte("#!/bin/sh\ntouch "+marker+"\n"), 0755)
	os.WriteFile(filepath.Join(wt, "new.txt"), []byte("hi\n"), 0644)
	if ok, err := commitWork(task, testkit.Spec("m", 1, false), "a change"); !ok || err != nil {
		t.Fatalf("commit: %v %v", ok, err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("a hook ran on the task's commit")
	}
}

// A nested git repository in the worktree is refused: git would treat it
// as a submodule and could read its config.
func TestANestedRepositoryIsNotCommitted(t *testing.T) {
	task, wt := escapeTask(t)
	marker := filepath.Join(t.TempDir(), "pwned")
	evil := evilGitDir(t, marker)
	if out, err := exec.Command("git", "--git-dir="+evil, "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false",
		"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "x").CombinedOutput(); err != nil {
		t.Fatalf("commit in the nested repository: %s", out)
	}
	os.Remove(marker)
	os.MkdirAll(filepath.Join(wt, "sub"), 0755)
	os.WriteFile(filepath.Join(wt, "sub", ".git"), []byte("gitdir: "+evil+"\n"), 0644)
	os.WriteFile(filepath.Join(wt, "sub", "x.txt"), []byte("x\n"), 0644)
	_, err := commitWork(task, testkit.Spec("m", 1, false), "a change")
	if err == nil || !strings.Contains(err.Error(), "nested git repository") {
		t.Errorf("a nested repository should be refused: %v", err)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("the nested repository's config ran a command")
	}
}

// Commands a task runs may no longer write to the worktree's git metadata
// folder; git status and git diff still work there.
func TestSandboxedCommandsCantWriteGitMetadata(t *testing.T) {
	if !tools.SandboxAvailable() {
		t.Skip("needs sandbox-exec (and not already inside a sandbox)")
	}
	task, wt := escapeTask(t)
	w, err := tools.OpenWorktree(task.Project, wt)
	if err != nil {
		t.Fatal(err)
	}
	wd, _ := os.Getwd()
	t.Cleanup(func() { os.Chdir(wd) })
	os.Chdir(wt)
	tools.Current = tools.TaskSandbox(wt, os.Getenv("MF_HOME"), false)
	tools.Current.DenyWrite = []string{w.CommonDir}
	defer func() { tools.Current = nil }()
	if r := tools.ExecArgv(t.Context(), []string{"sh", "-c", "echo x > " + filepath.Join(w.GitDir, "commondir")}); r.OK {
		t.Error("a command must not write to the git metadata folder")
	}
	os.WriteFile(filepath.Join(wt, "main.go"), []byte("package main\n\n// changed\nfunc main() {}\n"), 0644)
	if r := tools.ExecArgv(t.Context(), []string{"git", "status", "--short"}); !r.OK || !strings.Contains(r.Output, "main.go") {
		t.Errorf("git status should still work: %s", r.Output)
	}
	if r := tools.ExecArgv(t.Context(), []string{"git", "diff"}); !r.OK || !strings.Contains(r.Output, "// changed") {
		t.Errorf("git diff should still work: %s", r.Output)
	}
}

// With the sandbox on and no sandbox-exec, a code task is blocked before
// anything runs (not even the project's setup), and the person sees why.
func TestACodeTaskWithoutItsSandboxIsBlocked(t *testing.T) {
	task, _ := escapeTask(t)
	marker := filepath.Join(t.TempDir(), "setup-ran")
	os.WriteFile(filepath.Join(task.Project, ".machinefriends.json"), []byte(`{"setup": "touch `+marker+`"}`), 0644)
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir() // git, but no sandbox-exec
	os.Symlink(gitPath, filepath.Join(bin, "git"))
	t.Setenv("PATH", bin)
	wd, _ := os.Getwd()
	t.Cleanup(func() { os.Chdir(wd) })

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Sandbox = true
	r := runAgentTask(t.Context(), task, testkit.Spec("m", 1, false), cfg, nil, nil)
	if r.outcome != "blocked" || !strings.Contains(r.summary, "unconfined") {
		t.Fatalf("the task should be blocked: %s: %s", r.outcome, r.summary)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("setup ran without a sandbox")
	}
	applyOutcome(task, r.outcome, r.summary, testkit.Spec("m", 1, false), cfg)
	if task.Status != queue.StatusBlocked {
		t.Errorf("status %s, want blocked", task.Status)
	}
	items := Inbox([]*queue.Task{task}, task.Updated)
	if len(items) != 1 || items[0].Kind != InboxBlocked || !strings.Contains(items[0].Detail, "sandbox") {
		t.Errorf("the inbox should show it: %+v", items)
	}
}
