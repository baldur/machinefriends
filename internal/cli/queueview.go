package cli

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/baldur/machinefriends/internal/queue"
)

// QueueView says what a queue listing shows.
type QueueView struct {
	All      bool          // every finished task, not only the last day's; runs aren't collapsed
	Done     bool          // finished tasks only
	Since    time.Duration // finished within this long (0: the last day, or any time with All)
	Width    int           // 0: the terminal's
	Collapse bool          // finished runs of a standing order on one line
}

// QueueText is the queue in sections, in the order you act on them:
// what needs you, what runs, what waits, what finished.
func QueueText(tasks []*queue.Task, v QueueView, now time.Time) string {
	width := v.Width
	if width == 0 {
		width = termWidth()
	}
	var needs, running, queued, finished []*queue.Task
	for _, t := range tasks {
		switch t.Status {
		case queue.StatusNeedsInput, queue.StatusBlocked:
			needs = append(needs, t)
		case queue.StatusReview:
			if t.Parent == "" {
				needs = append(needs, t)
			} else {
				finished = append(finished, t)
			}
		case queue.StatusRunning, queue.StatusSplit:
			running = append(running, t)
		case queue.StatusQueued:
			queued = append(queued, t)
		default:
			since := v.Since
			if since == 0 && !v.All {
				since = 24 * time.Hour
			}
			if since == 0 || now.Sub(t.Updated) <= since {
				finished = append(finished, t)
			}
		}
	}
	if v.Done { // finished results only: done, or waiting for review
		var results []*queue.Task
		for _, t := range append(finished, needs...) {
			if t.Status == queue.StatusDone || t.Status == queue.StatusReview {
				results = append(results, t)
			}
		}
		needs, running, queued, finished = nil, nil, nil, results
	}
	var b strings.Builder
	section := func(name string, ts []*queue.Task, note string, rows func()) {
		if len(ts) == 0 {
			return
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(heading(name, len(ts), note))
		rows()
	}
	oldestFirst := func(ts []*queue.Task) {
		sort.SliceStable(ts, func(i, j int) bool { return ts[i].Created.Before(ts[j].Created) })
	}

	oldestFirst(needs)
	section("Needs you", needs, "", func() {
		for _, t := range needs {
			b.WriteString(taskRow(t, taskNote(t), width) + "\n")
		}
	})
	oldestFirst(running)
	section("Running", running, "", func() {
		for _, t := range running {
			b.WriteString(taskRow(t, taskNote(t), width) + "\n")
		}
	})
	// A reason every waiting task shares ("waiting: you're using the
	// computer") is said once, in the heading.
	shared := ""
	if len(queued) > 1 {
		shared = queued[0].Note
		for _, t := range queued {
			if t.Note != shared {
				shared = ""
				break
			}
		}
	}
	section("Queued", queued, shared, func() {
		for _, t := range queued {
			note := taskNote(t)
			if shared != "" {
				note = ""
			}
			b.WriteString(taskRow(t, note, width) + "\n")
		}
	})
	sort.SliceStable(finished, func(i, j int) bool { return finished[i].Updated.After(finished[j].Updated) })
	name := "Finished, last 24 h"
	switch {
	case v.Since > 0:
		name = "Finished, last " + dur(v.Since)
	case v.All:
		name = "Finished"
	}
	section(name, finished, "", func() {
		runs := map[string][]*queue.Task{} // recurring work -> its finished runs, newest first
		if v.Collapse {
			for _, t := range finished {
				if k := runKey(t); k != "" {
					runs[k] = append(runs[k], t)
				}
			}
		}
		for _, t := range finished {
			rs := runs[runKey(t)]
			if len(rs) > 1 {
				if rs[0] != t {
					continue // shown with the latest run
				}
				note := runTally(rs)
				if n := taskNote(t); n != "" {
					note += " · last: " + n
				}
				b.WriteString(taskRow(t, note, width) + "\n")
				continue
			}
			b.WriteString(taskRow(t, taskNote(t), width) + "\n")
		}
	})
	if b.Len() == 0 {
		return "the queue is empty\n"
	}
	return b.String()
}

// runKey groups the runs of recurring work: a standing order's ticks, or
// one program's leases. Other tasks ("") are listed one by one.
func runKey(t *queue.Task) string {
	switch {
	case strings.HasPrefix(t.Group, "standing:"):
		return t.Group
	case t.Kind == queue.KindLease:
		return "lease:" + projectName(t)
	}
	return ""
}

// runTally counts runs by how they ended: "24 runs: 20 ✓ 4 ✗".
func runTally(ts []*queue.Task) string {
	n := map[string]int{}
	for _, t := range ts {
		n[t.Status]++
	}
	parts := []string{fmt.Sprintf("%d runs:", len(ts))}
	for _, s := range []string{queue.StatusDone, queue.StatusFailed, queue.StatusCancelled} {
		if n[s] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n[s], Glyph(s)))
		}
	}
	return strings.Join(parts, " ")
}
