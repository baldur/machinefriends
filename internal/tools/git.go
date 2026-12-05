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
