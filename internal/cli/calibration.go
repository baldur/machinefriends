package cli

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/ui"
)

// Mark records whether a task's result was right, for calibration.
func Mark(args []string) error {
	if len(args) != 2 || (args[1] != "good" && args[1] != "bad") {
		return errors.New("usage: machinefriends mark ID good|bad")
	}
	t, err := queue.Find(args[0])
	if err != nil {
		return err
	}
	_, err = queue.Update(t.ID, func(t *queue.Task) error {
		if t.Verdict == "" {
			return fmt.Errorf("task %s has no verdict yet", t.ID)
		}
		t.Decision = args[1]
		return nil
	})
	if err == nil {
		ui.Say("marked %s %s\n", t.ID, args[1])
	}
	return err
}

type tally struct{ good, bad int }

func (t tally) String() string {
	n := t.good + t.bad
	if n == 0 {
		return "-"
	}
	return fmt.Sprintf("%3.0f%% good (%d of %d)", 100*float64(t.good)/float64(n), t.good, n)
}

func (t *tally) add(decision string) {
	if decision == "good" {
		t.good++
	} else {
		t.bad++
	}
}

// Calibration compares verdicts and confidence with what people decided:
// if "0.8" is right about 80% of the time, the numbers can be trusted.
func Calibration(args []string) error {
	ui.Say("%s", calibrationText())
	return nil
}

func calibrationText() string {
	tasks, _ := queue.List()
	buckets := []struct {
		name   string
		lo, hi float64
	}{{"0.00-0.49", 0, 0.5}, {"0.50-0.69", 0.5, 0.7}, {"0.70-0.84", 0.7, 0.85}, {"0.85-1.00", 0.85, 1.01}}
	byBucket := make([]tally, len(buckets))
	byVerdict := map[string]*tally{}
	byJudge := map[string]*tally{}
	judged, undecided := 0, 0
	for _, t := range tasks {
		if t.Verdict == "" {
			continue
		}
		if t.Decision == "" {
			undecided++
			continue
		}
		judged++
		for i, b := range buckets {
			if t.Confidence >= b.lo && t.Confidence < b.hi {
				byBucket[i].add(t.Decision)
			}
		}
		if byVerdict[t.Verdict] == nil {
			byVerdict[t.Verdict] = &tally{}
		}
		byVerdict[t.Verdict].add(t.Decision)
		if n := len(t.Reviews); n > 0 {
			// Did the final evaluator's call match the person's?
			j := t.Reviews[n-1].Model
			if byJudge[j] == nil {
				byJudge[j] = &tally{}
			}
			agreed := (t.Verdict == queue.VerdictAccepted) == (t.Decision == "good")
			if agreed {
				byJudge[j].good++
			} else {
				byJudge[j].bad++
			}
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d task(s) with a verdict and your decision; %d more with a verdict but no decision\n", judged, undecided)
	if judged == 0 {
		b.WriteString("Decisions come from apply (good), discard (bad) and `mark ID good|bad`.\n")
		return b.String()
	}
	b.WriteString("\nby confidence (a calibrated 0.85 is good about 85% of the time):\n")
	for i, bk := range buckets {
		fmt.Fprintf(&b, "  %s  %s\n", bk.name, byBucket[i])
	}
	b.WriteString("\nby verdict:\n")
	for _, v := range []string{queue.VerdictAccepted, queue.VerdictUncertain, queue.VerdictRejected} {
		if tl := byVerdict[v]; tl != nil {
			fmt.Fprintf(&b, "  %-10s %s\n", v, tl)
		}
	}
	b.WriteString("\nfinal evaluator agreeing with you (accepted = good, otherwise bad):\n")
	var judges []string
	for j := range byJudge {
		judges = append(judges, j)
	}
	sort.Strings(judges)
	for _, j := range judges {
		tl := byJudge[j]
		fmt.Fprintf(&b, "  %-16s %3.0f%% (%d of %d)\n", j, 100*float64(tl.good)/float64(tl.good+tl.bad), tl.good, tl.good+tl.bad)
	}
	return b.String()
}
