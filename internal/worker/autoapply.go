package worker

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/tools"
)

// Auto-apply: a project that says "auto_apply" in its .machinefriends.json
// gets its accepted code changes committed by the worker instead of waiting
// for review. A commit is a two-way door (`machinefriends revert ID` undoes
// it); a push is not, so MachineFriends never pushes.

// autoApplyEvery is how often a change waiting for auto-apply is looked at
// again (e.g. after the person commits their own uncommitted work).
const autoApplyEvery = time.Minute

// AutoApplyRefusal says why a finished code task may not be applied by
// itself, or "" when it may. It looks only at the task and the project's
// rule; whether the checkout allows it now is ApplyCommit's business.
func AutoApplyRefusal(t *queue.Task, rule queue.AutoApply) string {
	switch {
	case t.Kind != queue.KindAgent || t.Status != queue.StatusReview || t.Branch == "":
		return "not a change waiting for review"
	case t.Verdict != queue.VerdictAccepted:
		return fmt.Sprintf("the verdict is %s, not accepted", t.Verdict)
	case t.Checks != "passed":
		return "the project's checks didn't run (auto-apply needs a \"test\" command that passes)"
	case t.Confidence < rule.Threshold():
		return fmt.Sprintf("confidence %.2f is below the project's %.2f", t.Confidence, rule.Threshold())
	}
	return ""
}

// ChangeBase is the commit a task's branch is compared with: its own base,
// or for a split task the first part's.
func ChangeBase(t *queue.Task) string {
	if t.Base != "" {
		return t.Base
	}
	for _, id := range t.Children {
		if c, err := queue.Read(id); err == nil && c.Base != "" {
			return c.Base
		}
	}
	return ""
}

// errNotNow is a refusal that may pass: uncommitted work, another branch.
var errNotNow = errors.New("not now")

// ApplyCommit commits a task's change on the project's checked-out branch
// and returns the new commit. The checkout must be on a branch, with no
// uncommitted changes to tracked files and nothing half-done (merge,
// rebase), and must already contain the task's base; otherwise nothing is
// touched. A change to .machinefriends.json itself is never applied this
// way: a model could otherwise widen its own permissions.
func ApplyCommit(t *queue.Task, rule queue.AutoApply) (string, error) {
	dir := t.Project
	branch, err := tools.RunGit(dir, "symbolic-ref", "-q", "--short", "HEAD")
	if err != nil {
		return "", fmt.Errorf("%w: the project isn't on a branch", errNotNow)
	}
	branch = strings.TrimSpace(branch)
	if rule.Branch != "" && branch != rule.Branch {
		return "", fmt.Errorf("%w: %s is checked out, and auto-apply is for %s", errNotNow, branch, rule.Branch)
	}
	gitDir, err := tools.RunGit(dir, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	for _, f := range []string{"MERGE_HEAD", "REBASE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-merge", "rebase-apply"} {
		if _, err := os.Stat(filepath.Join(strings.TrimSpace(gitDir), f)); err == nil {
			return "", fmt.Errorf("%w: a merge or rebase is in progress", errNotNow)
		}
	}
	if out, err := tools.RunGit(dir, "status", "--porcelain", "--untracked-files=no"); err != nil {
		return "", err
	} else if strings.TrimSpace(out) != "" {
		return "", fmt.Errorf("%w: the project has uncommitted changes", errNotNow)
	}
	base := ChangeBase(t)
	if base == "" {
		return "", errors.New("the task has no base commit")
	}
	if _, err := tools.RunGit(dir, "merge-base", "--is-ancestor", base, "HEAD"); err != nil {
		return "", fmt.Errorf("%w: %s doesn't contain the commit the task started from", errNotNow, branch)
	}
	files, err := tools.RunGit(dir, "diff", "--name-only", base+".."+t.Branch)
	if err != nil {
		return "", err
	}
	for _, f := range strings.Fields(files) {
		if filepath.Base(f) == ".machinefriends.json" {
			return "", errors.New("the change edits .machinefriends.json, which only you may apply")
		}
	}
	diff, err := tools.RunGit(dir, "diff", "--binary", base+".."+t.Branch)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(diff) == "" {
		return "", errors.New("the branch has no changes")
	}
	apply := func(args ...string) error {
		cmd := exec.Command("git", append([]string{"-C", dir, "apply", "--index", "--whitespace=nowarn"}, args...)...)
		cmd.Stdin = strings.NewReader(diff)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("%s", strings.TrimSpace(string(out)))
		}
		return nil
	}
	if err := apply("--check"); err != nil {
		return "", fmt.Errorf("%w: the change no longer applies cleanly: %v", errNotNow, err)
	}
	if err := apply(); err != nil {
		return "", err
	}
	msg := fmt.Sprintf("%s\n\nApplied by MachineFriends: task %s, %s with confidence %.2f.\nUndo with: machinefriends revert %s\n",
		t.Title, t.ID, t.Verdict, t.Confidence, t.ID)
	// The project's checks already passed in the task; its commit hooks are
	// for people's commits and may need tools the worker doesn't have.
	if _, err := tools.RunGit(dir, "commit", "-q", "--no-verify", "-m", msg); err != nil {
		apply("-R") // leave the checkout as it was
		return "", err
	}
	sha, err := tools.RunGit(dir, "rev-parse", "HEAD")
	return strings.TrimSpace(sha), err
}

// RevertApplied undoes an auto-applied change with a new commit and returns it.
func RevertApplied(t *queue.Task) (string, error) {
	switch {
	case t.AppliedCommit == "":
		return "", fmt.Errorf("task %s wasn't applied by MachineFriends; nothing to revert", t.ID)
	case t.Reverted != "":
		return "", fmt.Errorf("task %s was already reverted (%s)", t.ID, short(t.Reverted))
	}
	if _, err := tools.RunGit(t.Project, "merge-base", "--is-ancestor", t.AppliedCommit, "HEAD"); err != nil {
		return "", fmt.Errorf("the checked-out branch doesn't contain %s; check out the branch it was applied to", short(t.AppliedCommit))
	}
	if _, err := tools.RunGit(t.Project, "revert", "--no-edit", t.AppliedCommit); err != nil {
		tools.RunGit(t.Project, "revert", "--abort")
		return "", err
	}
	sha, err := tools.RunGit(t.Project, "rev-parse", "HEAD")
	return strings.TrimSpace(sha), err
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// autoApply looks at the changes waiting for review in projects that allow
// auto-apply, and commits those that qualify.
func (w *Worker) autoApply(tasks []*queue.Task) {
	now := time.Now()
	if w.autoTried == nil {
		w.autoTried = map[string]time.Time{}
	}
	for _, t := range tasks {
		if t.Kind != queue.KindAgent || t.Status != queue.StatusReview || t.Branch == "" {
			continue
		}
		if now.Sub(w.autoTried[t.ID]) < autoApplyEvery {
			continue
		}
		w.autoTried[t.ID] = now
		pc := queue.LoadProjectConfig(t.Project)
		if pc.AutoApply == nil {
			continue
		}
		if why := AutoApplyRefusal(t, *pc.AutoApply); why != "" {
			w.noteReview(t, "waiting for you: "+why)
			continue
		}
		sha, err := ApplyCommit(t, *pc.AutoApply)
		if err != nil {
			note := "waiting for you: " + err.Error()
			if errors.Is(err, errNotNow) {
				note = "auto-apply waits: " + strings.TrimPrefix(err.Error(), errNotNow.Error()+": ") + "; tries again"
			}
			w.noteReview(t, note)
			continue
		}
		queue.Update(t.ID, func(t *queue.Task) error {
			t.Status, t.Applied, t.AppliedCommit = queue.StatusDone, now, sha
			t.Note = "applied as commit " + short(sha) + "; undo with machinefriends revert " + t.ID
			return nil
		})
		delete(w.autoTried, t.ID)
		w.logf("auto-applied %s to %s as %s", t.ID, t.Project, short(sha))
	}
}

// noteReview sets a review task's note when it changed.
func (w *Worker) noteReview(t *queue.Task, note string) {
	if t.Note == note {
		return
	}
	queue.Update(t.ID, func(t *queue.Task) error {
		if t.Status != queue.StatusReview || t.Note == note {
			return ErrSkip
		}
		t.Note = note
		return nil
	})
}
