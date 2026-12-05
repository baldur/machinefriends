package tools

import (
	"fmt"
	"os/exec"
	"strings"

	"github.com/baldur/machinefriends/internal/ui"
)

func inGitRepo() bool {
	return exec.Command("git", "rev-parse", "--is-inside-work-tree").Run() == nil
}

// commitSubject turns the done summary into a git subject line.
func commitSubject(summary, task string) string {
	s := strings.TrimSpace(summary)
	if s == "" {
		s = "agent: " + strings.TrimSpace(task)
	}
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if r := []rune(s); len(r) > 72 {
		s = string(r[:69]) + "..."
	}
	return s
}

// AutoCommit commits exactly the files the agent changed during a task.
// Anything else the user has staged or modified is left alone.
func AutoCommit(files []string, summary, task string) {
	if len(files) == 0 {
		return
	}
	if !inGitRepo() {
		ui.Say("  %s(auto-commit skipped: not a git repository)%s\n", ui.ColorDim, ui.ColorReset)
		return
	}
	if out, err := exec.Command("git", append([]string{"add", "-A", "--"}, files...)...).CombinedOutput(); err != nil {
		ui.Say("  %sauto-commit: git add failed: %s%s\n", ui.ColorYellow, strings.TrimSpace(string(out)), ui.ColorReset)
		return
	}
	subject := commitSubject(summary, task)
	args := append([]string{"commit", "-q", "-m", subject, "-m", "Task: " + strings.TrimSpace(task), "--"}, files...)
	if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
		if strings.Contains(string(out), "nothing to commit") || strings.Contains(string(out), "no changes added") {
			return
		}
		ui.Say("  %sauto-commit failed: %s%s\n", ui.ColorYellow, strings.TrimSpace(string(out)), ui.ColorReset)
		return
	}
	hash, _ := exec.Command("git", "rev-parse", "--short", "HEAD").Output()
	ui.Say("  %s✓ committed %s %s%s\n", ui.ColorGreen, strings.TrimSpace(string(hash)), subject, ui.ColorReset)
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

// RunGit runs git in dir and returns its combined output.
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
