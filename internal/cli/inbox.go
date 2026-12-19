package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/ui"
	"github.com/baldur/machinefriends/internal/worker"
)

// Inbox shows what needs the person, and what auto-apply did for them.
func Inbox(args []string) error {
	asJSON := false
	for _, a := range args {
		switch a {
		case "--json":
			asJSON = true
		default:
			return errors.New("usage: machinefriends inbox [--json]")
		}
	}
	tasks, err := queue.List()
	if err != nil {
		return err
	}
	items := worker.Inbox(tasks, time.Now(), worker.BrokenModels(time.Now())...)
	if asJSON {
		if items == nil {
			items = []worker.InboxItem{}
		}
		data, _ := json.MarshalIndent(items, "", "  ")
		fmt.Fprintln(os.Stdout, string(data))
		return nil
	}
	ui.Say("%s", InboxText(items))
	return nil
}

var inboxHeadings = map[string]string{
	worker.InboxQuestion: "Questions",
	worker.InboxReview:   "To review",
	worker.InboxBlocked:  "Blocked",
	worker.InboxFailing:  "Failing",
	worker.InboxDecided:  "Decided without you",
	worker.InboxApplied:  "Applied for you",
}

var inboxGlyphs = map[string]string{
	worker.InboxQuestion: queue.StatusNeedsInput,
	worker.InboxReview:   queue.StatusReview,
	worker.InboxBlocked:  queue.StatusBlocked,
	worker.InboxFailing:  queue.StatusFailed,
	worker.InboxDecided:  queue.StatusDone,
	worker.InboxApplied:  queue.StatusDone,
}

// InboxText is the inbox for people: a section per kind, each item a task
// row with what it's about and the command that deals with it.
func InboxText(items []worker.InboxItem) string {
	return inboxText(items, termWidth())
}

// inboxColors: a colour per kind of item, for its heading.
var inboxColors = map[string]string{
	worker.InboxQuestion: ui.ColorYellow,
	worker.InboxReview:   ui.ColorPurple,
	worker.InboxBlocked:  ui.ColorRed,
	worker.InboxFailing:  ui.ColorRed,
	worker.InboxDecided:  ui.ColorBlue,
	worker.InboxApplied:  ui.ColorGreen,
}

// inboxText is the inbox, one block per item:
//
//	Failing  1
//
//	  ✗ gdrive  gdrive · Dec 18 · 1219-064628-5bba
//	    failed 4 times in a row since Dec 18 18:40: exit status 1
//	    → machinefriends show 1219-064628-5bba --log
func inboxText(items []worker.InboxItem, width int) string {
	w := min(width, 110)
	var b strings.Builder
	count := map[string]int{}
	waiting := 0
	for _, it := range items {
		count[it.Kind]++
		if it.Waiting() {
			waiting++
		}
	}
	if waiting == 0 {
		b.WriteString(ui.ColorGreen + "✓" + ui.ColorReset + " nothing needs you\n")
	}
	kind := ""
	for _, it := range items {
		if it.Kind != kind {
			kind = it.Kind
			note := ""
			if kind == worker.InboxApplied || kind == worker.InboxDecided {
				note = "last 7 days"
			}
			if b.Len() > 0 {
				b.WriteString("\n")
			}
			b.WriteString(inboxColors[kind] + ui.ColorBold + inboxHeadings[kind] + ui.ColorReset)
			extra := fmt.Sprint(count[kind])
			if note != "" {
				extra += " · " + note
			}
			b.WriteString("  " + dim(extra) + "\n")
		}
		title, project := it.Title, ""
		if it.Task != nil {
			project = filepath.Base(it.Task.Project)
			if it.Kind != worker.InboxFailing || it.Task.Source == "" {
				title = shortTitle(it.Task)
			}
		}
		title = strings.TrimPrefix(title, "standing:")
		glyph := Glyph(inboxGlyphs[it.Kind])
		if it.Kind == worker.InboxDecided && it.Task != nil {
			glyph = Glyph(it.Task.Status) // went ahead (✓, ✗) or cancelled (–)
		}
		var meta []string
		if project != "" && project != "." && project != title {
			meta = append(meta, project)
		}
		meta = append(meta, When(it.Since))
		if it.ID != "" {
			meta = append(meta, it.ID)
		}
		b.WriteString("\n  " + glyph + " " + ui.ColorBold + ui.TruncRunes(title, w-40) + ui.ColorReset + "  " + dim(strings.Join(meta, " · ")) + "\n")
		for _, l := range wrap(it.Detail, w-6, 3) {
			b.WriteString("    " + l + "\n")
		}
		b.WriteString("    " + ui.ColorCyan + "→ " + it.Action + ui.ColorReset + "\n")
	}
	return b.String()
}

// wrap breaks text into at most max lines of width runes.
func wrap(text string, width, max int) []string {
	words := strings.Fields(text)
	var lines []string
	cur := ""
	for i, w := range words {
		if cur != "" && len([]rune(cur))+1+len([]rune(w)) > width {
			lines = append(lines, cur)
			cur = ""
			if len(lines) == max {
				lines[max-1] = ui.TruncRunes(lines[max-1]+" "+strings.Join(words[i:], " "), width)
				return lines
			}
		}
		if cur != "" {
			cur += " "
		}
		cur += w
	}
	if cur != "" {
		lines = append(lines, ui.TruncRunes(cur, width))
	}
	return lines
}

// inboxLine is the inbox in one line, for status.
func inboxLine(tasks []*queue.Task) string {
	n := 0
	for _, it := range worker.Inbox(tasks, time.Now(), worker.BrokenModels(time.Now())...) {
		if it.Waiting() {
			n++
		}
	}
	if n == 0 {
		return ui.ColorDim + "nothing needs you" + ui.ColorReset
	}
	verb := " needs you"
	if n > 1 {
		verb = " need you"
	}
	return fmt.Sprintf("%s%s%s%s%s", ui.ColorYellow, plural(n, "thing", "things"), verb, ui.ColorReset, dim(" · machinefriends inbox"))
}

// Revert undoes a change auto-apply committed, with a new commit.
func Revert(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: machinefriends revert ID")
	}
	t, err := queue.Find(args[0])
	if err != nil {
		return err
	}
	sha, err := worker.RevertApplied(t)
	if err != nil {
		return err
	}
	queue.Update(t.ID, func(t *queue.Task) error {
		t.Reverted, t.Decision = sha, "bad" // undoing it is a vote against it (see calibration)
		t.Note = "reverted by commit " + short(sha)
		return nil
	})
	ui.Say("reverted %s in %s with commit %s\n", t.ID, t.Project, short(sha))
	return nil
}

// SummaryCmd shows the last 24 hours: what each standing order got done,
// what is stuck, what waits for you (the daily notification, in full).
func SummaryCmd(args []string) error {
	if len(args) > 0 {
		return errors.New("usage: machinefriends summary")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	tasks, err := queue.List()
	if err != nil {
		return err
	}
	ui.Say("%s", SummaryText(worker.DaySummary(cfg, tasks, time.Now(), worker.BrokenModels(time.Now()))))
	return nil
}

// SummaryText is the summary as shown by `machinefriends summary`.
func SummaryText(s worker.Summary) string {
	var b strings.Builder
	b.WriteString(heading("Last 24 hours", 0, ""))
	for _, l := range s.Lines() {
		color := ""
		switch {
		case strings.HasPrefix(l, "✗"):
			color = ui.ColorRed
		case strings.HasPrefix(l, "?"):
			color = ui.ColorYellow
		}
		if mark, rest, ok := strings.Cut(l, " "); ok && color != "" {
			l = color + mark + ui.ColorReset + " " + rest
		}
		b.WriteString("  " + l + "\n")
	}
	return b.String()
}
