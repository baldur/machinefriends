package worker

import (
	"fmt"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/queue"
)

// The inbox is what needs the person: questions, changes to review, blocked
// tasks, recurring work that keeps failing; and, for reference, what
// auto-apply did lately. `machinefriends inbox` shows it and the worker
// sends a notification when something new lands in it.

// Inbox kinds, in the order they are shown.
const (
	InboxQuestion = "question"
	InboxReview   = "review"
	InboxBlocked  = "blocked"
	InboxFailing  = "failing"
	InboxDecided  = "decided" // went ahead without you; not waiting
	InboxApplied  = "applied" // done for you; not waiting
)

// InboxItem is one line of the inbox.
type InboxItem struct {
	Kind   string      `json:"kind"`
	Task   *queue.Task `json:"-"`
	ID     string      `json:"id"`
	Title  string      `json:"title"`
	Detail string      `json:"detail"`         // the question, the reason, the error
	Action string      `json:"action"`         // the command that deals with it
	Count  int         `json:"count,omitzero"` // failing: failures in a row
	Since  time.Time   `json:"since"`
	Key    string      `json:"-"` // stays the same while the item does, for notifications
}

// Waiting reports whether the item needs the person (applied ones don't).
func (i InboxItem) Waiting() bool { return i.Kind != InboxApplied && i.Kind != InboxDecided }

const (
	inboxFailedFor  = 72 * time.Hour     // one-off failures shown this long
	inboxAppliedFor = 7 * 24 * time.Hour // auto-applied changes shown this long
)

// Inbox works out the inbox from the tasks, and the models that keep
// failing (BrokenModels).
func Inbox(tasks []*queue.Task, now time.Time, broken ...BrokenModel) []InboxItem {
	var items []InboxItem
	add := func(kind string, t *queue.Task, detail, action string) {
		items = append(items, InboxItem{Kind: kind, Task: t, ID: t.ID, Title: t.Title, Detail: detail,
			Action: action, Since: t.Updated, Key: kind + ":" + t.ID})
	}
	bySource := map[string][]*queue.Task{}
	pending := map[string]*queue.Task{} // a source's next run, queued or running
	for _, t := range tasks {
		if t.Source != "" && (t.Status == queue.StatusQueued || t.Status == queue.StatusRunning) {
			if p := pending[t.Source]; p == nil || t.Status == queue.StatusRunning {
				pending[t.Source] = t
			}
		}
	}
	for _, t := range tasks {
		if t.Kind == queue.KindLease { // another program's own business
			continue
		}
		switch {
		case t.Status == queue.StatusNeedsInput:
			add(InboxQuestion, t, t.Note, fmt.Sprintf("machinefriends answer %s \"...\"", t.ID))
		case t.Status == queue.StatusReview && t.Parent == "":
			detail := fmt.Sprintf("%s %.2f", t.Verdict, t.Confidence)
			if t.Note != "" {
				detail += " · " + t.Note
			}
			action := fmt.Sprintf("machinefriends apply %s   (or discard %s)", t.ID, t.ID)
			add(InboxReview, t, detail, action)
		case t.Status == queue.StatusBlocked && !strings.HasPrefix(t.Note, "the task it builds on"):
			add(InboxBlocked, t, t.Note, fmt.Sprintf("machinefriends retry %s   (or cancel %s)", t.ID, t.ID))
		case len(t.Assumptions) > 0 && t.Status != queue.StatusNeedsInput && now.Sub(t.Updated) < inboxAppliedFor:
			items = append(items, InboxItem{Kind: InboxDecided, Task: t, ID: t.ID, Title: t.Title,
				Detail: "went ahead without asking, on the most cautious reading: " + strings.Join(t.Assumptions, " · "),
				Action: fmt.Sprintf("machinefriends answer %s \"...\"   (runs it again with your answer)", t.ID),
				Since:  t.Updated, Key: InboxDecided + ":" + t.ID})
		case t.Status == queue.StatusCancelled && strings.HasPrefix(t.Note, UnblockedPrefix) && now.Sub(t.Updated) < inboxAppliedFor:
			items = append(items, InboxItem{Kind: InboxDecided, Task: t, ID: t.ID, Title: t.Title, Detail: t.Note,
				Action: "machinefriends retry " + t.ID, Since: t.Updated, Key: InboxDecided + ":" + t.ID})
		case t.AppliedCommit != "" && t.Reverted == "" && now.Sub(t.Applied) < inboxAppliedFor:
			items = append(items, InboxItem{Kind: InboxApplied, Task: t, ID: t.ID, Title: t.Title,
				Detail: "commit " + short(t.AppliedCommit) + " in " + t.Project,
				Action: "machinefriends revert " + t.ID, Since: t.Applied, Key: InboxApplied + ":" + t.ID})
		}
		if t.Source == "" {
			if t.Status == queue.StatusFailed && t.Parent == "" && now.Sub(t.Updated) < inboxFailedFor {
				add(InboxFailing, t, t.Note, fmt.Sprintf("machinefriends show %s   (then retry or cancel)", t.ID))
			}
			continue
		}
		// A standing order's own runs and the batches they submit are
		// judged apart: a chore that runs fine while every batch it submits
		// fails is failing.
		key := source(t)
		switch t.Status {
		case queue.StatusDone, queue.StatusFailed, queue.StatusReview:
			bySource[key] = append(bySource[key], t)
		}
	}
	// Recurring work (standing orders, chores, other programs) is failing
	// when its latest finished task failed; one line per source.
	for key, ts := range bySource {
		source, batches := strings.CutSuffix(key, batchesSuffix)
		sort.Slice(ts, func(a, b int) bool { return ts[a].Updated.After(ts[b].Updated) })
		n := 0
		for n < len(ts) && ts[n].Status == queue.StatusFailed {
			n++
		}
		if n == 0 {
			continue
		}
		last := ts[0]
		detail := fmt.Sprintf("failed %s in a row since %s: %s", times(n), ts[n-1].Updated.Format("Jan 2 15:04"), last.Note)
		if p := pending[source]; p != nil && p.Status == queue.StatusRunning {
			detail += " · the next run is running now"
		} else if p != nil {
			detail += " · the next run is queued"
			if p.Note != "" {
				detail += " (" + p.Note + ")"
			}
		}
		title := source
		if batches {
			title = strings.TrimPrefix(source, "standing:") + " batches"
		}
		items = append(items, InboxItem{Kind: InboxFailing, Task: last, ID: last.ID, Title: title,
			Detail: detail,
			Action: fmt.Sprintf("machinefriends show %s --log", last.ID), Count: n, Since: ts[n-1].Updated,
			Key: InboxFailing + ":" + key})
	}
	for _, m := range broken {
		items = append(items, InboxItem{Kind: InboxFailing, ID: "model", Title: "model " + m.Name,
			Detail: fmt.Sprintf("can't be used: failed %s since %s, benched until %s; work goes to other models meanwhile: %s",
				times(m.Count), m.Since.Format("Jan 2 15:04"), m.Until.Format("Jan 2 15:04"), m.Reason),
			Action: "fix the model (e.g. ollama pull it again), or remove it from " + config.Path(),
			Count:  m.Count, Since: m.Since, Key: InboxFailing + ":model:" + m.Name})
	}
	order := map[string]int{InboxQuestion: 0, InboxReview: 1, InboxBlocked: 2, InboxFailing: 3, InboxDecided: 4, InboxApplied: 5}
	sort.SliceStable(items, func(a, b int) bool {
		if order[items[a].Kind] != order[items[b].Kind] {
			return order[items[a].Kind] < order[items[b].Kind]
		}
		return items[a].Since.Before(items[b].Since)
	})
	return items
}

const batchesSuffix = "\x00batches"

// source is the key a recurring task's history is kept under: its source,
// and for work a standing order submitted, a separate one for the batches.
func source(t *queue.Task) string {
	if strings.HasPrefix(t.Source, "standing:") && t.Group != t.Source {
		return t.Source + batchesSuffix
	}
	return t.Source
}

func times(n int) string {
	if n == 1 {
		return "once"
	}
	return commas(n) + " times"
}

// inboxWatch remembers what the person has been told about, so each new
// item is announced once.
type inboxWatch struct {
	told map[string]bool
}

// notify shows a macOS notification. A variable so tests can catch it.
var notify = func(title, message string) error {
	return exec.Command("osascript", "-e", "on run argv",
		"-e", "display notification (item 2 of argv) with title (item 1 of argv)",
		"-e", "end run", title, message).Run()
}

// newItems returns the items not announced yet and remembers them. The
// first call after the worker starts only takes note: what was there
// before was announced by an earlier worker.
func (iw *inboxWatch) newItems(items []InboxItem) []InboxItem {
	first := iw.told == nil
	seen := map[string]bool{}
	var fresh []InboxItem
	for _, it := range items {
		seen[it.Key] = true
		if !first && !iw.told[it.Key] {
			fresh = append(fresh, it)
		}
	}
	iw.told = seen // items that left the inbox may be announced again if they return
	return fresh
}

// NotificationText is the one notification for a set of new inbox items.
func NotificationText(fresh []InboxItem) string {
	var waiting, applied, decided []string
	for _, it := range fresh {
		what := it.Title
		if len([]rune(what)) > 50 {
			what = string([]rune(what)[:49]) + "…"
		}
		switch it.Kind {
		case InboxQuestion:
			waiting = append(waiting, "question: "+what)
		case InboxReview:
			waiting = append(waiting, "to review: "+what)
		case InboxBlocked:
			waiting = append(waiting, "blocked: "+what)
		case InboxFailing:
			waiting = append(waiting, "failing: "+what)
		case InboxApplied:
			applied = append(applied, what)
		case InboxDecided:
			decided = append(decided, what)
		}
	}
	var parts []string
	if len(waiting) == 1 {
		parts = append(parts, waiting[0])
	} else if len(waiting) > 1 {
		parts = append(parts, fmt.Sprintf("%d things need you: %s", len(waiting), strings.Join(waiting, "; ")))
	}
	if len(applied) > 0 {
		parts = append(parts, "applied: "+strings.Join(applied, "; "))
	}
	if len(decided) > 0 {
		parts = append(parts, "went ahead without you: "+strings.Join(decided, "; "))
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, ". ") + ". See machinefriends inbox."
}

// tellInbox announces new inbox items with one notification. It uses the
// tasks the last round of scheduling read (listing them again every poll
// costs more than a notification arriving one poll later).
func (w *Worker) tellInbox(off bool) {
	if w.inbox == nil {
		w.inbox = &inboxWatch{}
	}
	if w.tasks == nil {
		return
	}
	now := time.Now()
	fresh := w.inbox.newItems(Inbox(w.tasks, now, BrokenModels(now)...))
	if off || len(fresh) == 0 {
		return
	}
	if text := NotificationText(fresh); text != "" {
		if err := notify("MachineFriends", text); err != nil {
			w.logf("notification: %v", err)
		}
	}
}
