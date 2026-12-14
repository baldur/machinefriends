package worker

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/queue"
)

// The daily summary: once a day (worker.summary_at, 08:00 by default) one
// notification says what each standing order got done in the last 24
// hours, what is stuck, and what waits for the person. `machinefriends
// summary` shows the same, in full.

// OrderDay is one standing order's last 24 hours.
type OrderDay struct {
	Name          string
	Moved         int    // backlog items finished (remaining went down by this)
	Unit          string // what the backlog counts
	Remaining     int
	Percent       int // done of all, -1 when unknown
	HasBacklog    bool
	Done, Failed  int // batches it submitted
	Runs, RunsBad int // its own runs; failed ones
	Unchanged     time.Time
}

// Stuck reports whether the order got nothing done although work is left.
func (o OrderDay) Stuck() bool {
	return o.HasBacklog && o.Remaining > 0 && o.Moved <= 0 && (o.Failed > 0 || o.RunsBad > 0 || o.Runs > 0)
}

// Summary is the last 24 hours.
type Summary struct {
	Orders  []OrderDay
	Waiting int // inbox items that need the person
	Broken  []BrokenModel
	Failed  int // one-off tasks that failed
}

// DaySummary works out the last 24 hours before now.
func DaySummary(cfg config.Config, tasks []*queue.Task, now time.Time, broken []BrokenModel) Summary {
	since := now.Add(-24 * time.Hour)
	var s Summary
	for _, o := range cfg.Orders() {
		if !o.Enabled || o.Name == "" {
			continue
		}
		group := "standing:" + o.Name
		runs, batches := OrderTasks(tasks, group)
		day := OrderDay{Name: o.Name, Percent: -1}
		var withBacklog []*queue.Task
		for _, t := range runs {
			if t.Backlog != nil {
				withBacklog = append(withBacklog, t)
			}
			if t.Updated.Before(since) {
				continue
			}
			day.Runs++
			if t.Status == queue.StatusFailed {
				day.RunsBad++
			}
		}
		for _, t := range batches {
			if t.Updated.Before(since) {
				continue
			}
			switch t.Status {
			case queue.StatusDone, queue.StatusReview:
				day.Done++
			case queue.StatusFailed:
				day.Failed++
			}
		}
		sort.Slice(withBacklog, func(i, j int) bool { return withBacklog[i].Updated.Before(withBacklog[j].Updated) })
		if n := len(withBacklog); n > 0 {
			latest := withBacklog[n-1].Backlog
			start := withBacklog[0].Backlog // the earliest report, if all are recent
			for _, t := range withBacklog {
				if t.Updated.After(since) {
					break
				}
				start = t.Backlog // the last report before the day began
			}
			day.HasBacklog, day.Unit, day.Remaining = true, latest.Unit, latest.Remaining
			day.Moved = start.Remaining - latest.Remaining
			if latest.Done+latest.Remaining > 0 && latest.Done > 0 {
				day.Percent = 100 * latest.Done / (latest.Done + latest.Remaining)
			}
		}
		s.Orders = append(s.Orders, day)
	}
	for _, it := range Inbox(tasks, now, broken...) {
		if it.Waiting() {
			s.Waiting++
		}
	}
	for _, t := range tasks {
		if t.Source == "" && t.Parent == "" && t.Status == queue.StatusFailed && t.Updated.After(since) {
			s.Failed++
		}
	}
	s.Broken = broken
	return s
}

// line is one order's day in a few words: "1,200 emails done (46%)",
// "nothing done · 975 batches failed".
func (o OrderDay) line() string {
	var parts []string
	switch {
	case o.Stuck():
		parts = append(parts, "nothing done")
	case o.HasBacklog && o.Remaining == 0:
		parts = append(parts, "goal reached")
	case o.HasBacklog && o.Moved > 0:
		p := fmt.Sprintf("%s %s done", commas(o.Moved), o.Unit)
		if o.Percent >= 0 {
			p += fmt.Sprintf(" (now %d%%)", o.Percent)
		}
		parts = append(parts, p)
	case o.Done > 0:
		parts = append(parts, fmt.Sprintf("%s batches done", commas(o.Done)))
	case o.Runs > 0:
		parts = append(parts, fmt.Sprintf("ran %s", times(o.Runs)))
	default:
		parts = append(parts, "didn't run")
	}
	if o.Failed > 0 {
		parts = append(parts, fmt.Sprintf("%s batches failed", commas(o.Failed)))
	}
	if o.RunsBad > 0 {
		parts = append(parts, fmt.Sprintf("%s runs failed", commas(o.RunsBad)))
	}
	return strings.Join(parts, ", ")
}

// Notification is the summary in one notification: what's wrong first.
func (s Summary) Notification() string {
	var bad, good []string
	for _, m := range s.Broken {
		bad = append(bad, "model "+m.Name+" broken")
	}
	for _, o := range s.Orders {
		if o.Stuck() || o.Failed > o.Done {
			bad = append(bad, o.Name+": "+o.line())
		} else if o.Runs > 0 || o.Done > 0 {
			good = append(good, o.Name+": "+o.line())
		}
	}
	var parts []string
	if s.Waiting > 0 {
		parts = append(parts, fmt.Sprintf("%d %s you", s.Waiting, map[bool]string{true: "thing needs", false: "things need"}[s.Waiting == 1]))
	}
	parts = append(parts, bad...)
	parts = append(parts, good...)
	if s.Failed > 0 {
		parts = append(parts, fmt.Sprintf("%d other tasks failed", s.Failed))
	}
	if len(parts) == 0 {
		return "Nothing ran in the last 24 hours."
	}
	return "Last 24 h: " + strings.Join(parts, " · ") + ". More: machinefriends summary"
}

// Lines is the summary in full, one line per order.
func (s Summary) Lines() []string {
	var out []string
	for _, o := range s.Orders {
		mark := "✓"
		if o.Stuck() || o.Failed > o.Done {
			mark = "✗"
		}
		l := fmt.Sprintf("%s %s: %s", mark, o.Name, o.line())
		if o.HasBacklog && o.Remaining > 0 {
			l += fmt.Sprintf("; %s %s left", commas(o.Remaining), o.Unit)
		}
		out = append(out, l)
	}
	for _, m := range s.Broken {
		out = append(out, fmt.Sprintf("✗ model %s: failed %s since %s: %s", m.Name, times(m.Count), m.Since.Format("Jan 2 15:04"), m.Reason))
	}
	if s.Failed > 0 {
		out = append(out, fmt.Sprintf("✗ %d other tasks failed (machinefriends inbox)", s.Failed))
	}
	if s.Waiting > 0 {
		out = append(out, fmt.Sprintf("? %d waiting for you (machinefriends inbox)", s.Waiting))
	}
	return out
}

func commas(n int) string {
	s := fmt.Sprint(n)
	if n < 0 {
		return "-" + commas(-n)
	}
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func summaryPath() string { return filepath.Join(config.Home(), "summary.json") }

// summaryDue reports whether the daily summary should go out now: its
// time today has passed and none went out since.
func summaryDue(cfg config.Config, now time.Time) bool {
	at, on := cfg.SummaryTime(now)
	if !on || now.Before(at) {
		return false
	}
	var last struct {
		Sent time.Time `json:"sent"`
	}
	if data, err := os.ReadFile(summaryPath()); err == nil {
		json.Unmarshal(data, &last)
	}
	return last.Sent.Before(at)
}

// dailySummary sends the daily summary when it is due.
func (w *Worker) dailySummary(cfg config.Config) {
	now := time.Now()
	if w.tasks == nil || !summaryDue(cfg, now) {
		return
	}
	data, _ := json.Marshal(map[string]time.Time{"sent": now})
	if err := config.WriteFileAtomic(summaryPath(), data); err != nil {
		w.logf("summary: %v", err)
		return
	}
	if cfg.Worker.NoNotifications {
		return
	}
	text := DaySummary(cfg, w.tasks, now, BrokenModels(now)).Notification()
	if err := notify("MachineFriends: the last day", text); err != nil {
		w.logf("summary notification: %v", err)
	}
	w.logf("daily summary: %s", text)
}
