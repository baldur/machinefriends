package tools

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/baldur/machinefriends/internal/ui"
)

func inGitRepo() bool {
	return exec.Command("git", "rev-parse", "--is-inside-work-tree").Run() == nil
}

// ShowGitDiff prints the working tree status and diff, for /diff.
func ShowGitDiff(args string) {
	if !inGitRepo() {
		ui.Say("  not a git repository\n")
		return
	}
	status, _ := exec.Command("git", "status", "--short").Output()
	if strings.TrimSpace(string(status)) == "" {
		ui.Say("  no changes\n")
		return
	}
	ui.Say("%s", Indent(string(status), "  "))
	diffArgs := append([]string{"--no-pager", "diff", "--no-color"}, strings.Fields(args)...)
	out, err := exec.Command("git", diffArgs...).CombinedOutput()
	if err != nil {
		ui.Say("  %s%s%s\n", ui.ColorRed, strings.TrimSpace(string(out)), ui.ColorReset)
		return
	}
	if strings.TrimSpace(string(out)) != "" {
		ui.Say("\n%s", colorizeDiff(string(out)))
	}
}

// Worktree is a task's git worktree as the worker uses it, from outside the
// sandbox. A task's code can change anything in the worktree, including its
// .git file, which says where the repository is. Git run there in the
// ordinary way would follow it to a config the task wrote, and some git
// config runs commands (core.fsmonitor, hooks): code the task controls, run
// unsandboxed. So the worker's git never looks at the .git file: it names
// the repository (the project's own, found from the project) and the
// worktree's metadata folder in it explicitly, and turns off what runs
// commands.
type Worktree struct {
	Dir       string // the worktree
	GitDir    string // its metadata folder: <CommonDir>/worktrees/<name>
	CommonDir string // the project's repository (its .git)
}

// OpenWorktree finds the worktree dir of project's repository by asking the
// repository (which the task can't change), not the worktree.
func OpenWorktree(project, dir string) (*Worktree, error) {
	out, err := RunGit(project, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return nil, err
	}
	common := strings.TrimSpace(out)
	want := realPath(dir)
	entries, _ := os.ReadDir(filepath.Join(common, "worktrees"))
	for _, e := range entries {
		admin := filepath.Join(common, "worktrees", e.Name())
		data, err := os.ReadFile(filepath.Join(admin, "gitdir"))
		if err != nil {
			continue
		}
		p := strings.TrimSpace(string(data))
		if !filepath.IsAbs(p) { // worktree.useRelativePaths
			p = filepath.Join(admin, p)
		}
		if realPath(filepath.Dir(p)) == want {
			return &Worktree{Dir: dir, GitDir: admin, CommonDir: common}, nil
		}
	}
	return nil, fmt.Errorf("%s isn't a worktree of %s", dir, project)
}

// Git runs git in the worktree, with the repository named explicitly.
func (w *Worktree) Git(args ...string) (string, error) {
	full := append([]string{"--git-dir=" + w.GitDir, "--work-tree=" + w.Dir,
		"-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null",
		"-c", "submodule.recurse=false", "-c", "diff.ignoreSubmodules=all"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = w.Dir
	// GIT_COMMON_DIR overrides the metadata folder's commondir file.
	cmd.Env = append(withoutGitEnv(os.Environ()), "GIT_COMMON_DIR="+w.CommonDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func withoutGitEnv(env []string) []string {
	var out []string
	for _, e := range env {
		if !strings.HasPrefix(e, "GIT_") {
			out = append(out, e)
		}
	}
	return out
}

// GitBranch is the current branch of the working directory, asked in the
// sandbox when there is one (the working directory may be a task's).
func GitBranch() string {
	r := runArgv(context.Background(), Current, []string{"git", "rev-parse", "--abbrev-ref", "HEAD"}, 10*time.Second)
	if !r.OK {
		return ""
	}
	return strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(r.Output), "[exit 0]"))
}

// RunGit runs git in dir and returns its combined output. Never use it in
// a task's worktree: use Worktree.Git.
func RunGit(dir string, args ...string) (string, error) {
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// GitApply returns a command that applies a diff (on stdin) to dir's
// working tree, falling back to a three-way merge.
func GitApply(dir, diff string) *exec.Cmd {
	cmd := exec.Command("git", "-C", dir, "apply", "--3way", "--whitespace=nowarn")
	cmd.Stdin = strings.NewReader(diff)
	return cmd
}

// colorizeDiff adds terminal colours to a unified diff for display.
func colorizeDiff(d string) string {
	lines := strings.Split(strings.TrimSuffix(d, "\n"), "\n")
	for k, l := range lines {
		switch {
		case strings.HasPrefix(l, "+++"), strings.HasPrefix(l, "---"):
			lines[k] = ui.ColorBold + l + ui.ColorReset
		case strings.HasPrefix(l, "@@"):
			lines[k] = ui.ColorCyan + l + ui.ColorReset
		case strings.HasPrefix(l, "+"):
			lines[k] = ui.ColorGreen + l + ui.ColorReset
		case strings.HasPrefix(l, "-"):
			lines[k] = ui.ColorRed + l + ui.ColorReset
		}
	}
	return strings.Join(lines, "\n") + "\n"
}

// ColorizeDiff adds terminal colours to a unified diff.
func ColorizeDiff(d string) string { return colorizeDiff(d) }

// ShortHome writes a path in the home folder as ~/...
func ShortHome(p string) string {
	if home, err := os.UserHomeDir(); err == nil && (p == home || strings.HasPrefix(p, home+"/")) {
		return "~" + strings.TrimPrefix(p, home)
	}
	return p
}
