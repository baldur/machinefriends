package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/mattn/go-isatty"
	"golang.org/x/sys/unix"

	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/ui"
)

// The look shared by status, queue and inbox: one symbol and colour per
// state, the same headings, one way to write times, money and durations,
// and task rows with the same columns.

// glyphs: one symbol per state, the same in every listing.
var glyphs = map[string]struct{ sym, color string }{
	queue.StatusRunning:    {"▶", ui.ColorCyan},
	queue.StatusSplit:      {"▷", ui.ColorCyan},
	queue.StatusQueued:     {"○", ui.ColorDim},
	queue.StatusNeedsInput: {"?", ui.ColorYellow},
	queue.StatusReview:     {"◆", ui.ColorPurple},
	queue.StatusBlocked:    {"■", ui.ColorRed},
	queue.StatusDone:       {"✓", ui.ColorGreen},
	queue.StatusFailed:     {"✗", ui.ColorRed},
	queue.StatusCancelled:  {"–", ui.ColorDim},
}

// Glyph is a state's symbol, coloured.
func Glyph(status string) string {
	g, ok := glyphs[status]
	if !ok {
		return " "
	}
	return g.color + g.sym + ui.ColorReset
}

// heading is a section title: the name in bold, then a dim count and note.
func heading(name string, n int, note string) string {
	extra := ""
	if n > 0 {
		extra = strconv.Itoa(n)
	}
	if note != "" {
		if extra != "" {
			extra += " · "
		}
		extra += note
	}
	if extra != "" {
		extra = "  " + ui.ColorDim + extra + ui.ColorReset
	}
	return ui.ColorBold + name + ui.ColorReset + extra + "\n"
}

// label is the left column of a status line: "Worker    ".
func label(name string) string { return fmt.Sprintf("%-10s", name) }

// When is a time short enough for a listing: "13:14" today, "Dec 12"
// this year, "2025-12-07" before.
func When(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	now := time.Now()
	switch {
	case t.Year() != now.Year():
		return t.Format("2006-01-02")
	case t.YearDay() == now.YearDay():
		return t.Format("15:04")
	}
	return t.Format("Jan 2")
}

// Stamp is a full date and time: "Dec 12 07:57", with the year when it
// isn't this one.
func Stamp(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	if t.Year() != time.Now().Year() {
		return t.Format("2006-01-02 15:04")
	}
	return t.Format("Jan 2 15:04")
}

func age(t time.Time) string { return dur(time.Since(t)) }

// dur is a duration in at most two units: "45s", "12m", "4h43m", "3d".
func dur(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		h, m := int(d.Hours()), int(d.Minutes())%60
		if m == 0 || h >= 10 {
			return fmt.Sprintf("%dh", h)
		}
		return fmt.Sprintf("%dh%02dm", h, m)
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

// money is dollars as people write them: "$0.12", "<$0.01", "$0.00".
func money(c float64) string {
	switch {
	case c == 0:
		return "$0.00"
	case c < 0.01:
		return "<$0.01"
	}
	return fmt.Sprintf("$%.2f", c)
}

// num writes a count with thousands separators: 24830 -> "24,830".
func num(n int) string {
	s := strconv.Itoa(n)
	if n < 0 {
		return "-" + num(-n)
	}
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// termWidth is the terminal's width; 120 when it can't tell, and wide
// when the output goes to a file or pipe (nothing is cut for grep).
func termWidth() int {
	if !isatty.IsTerminal(os.Stdout.Fd()) {
		if c, err := strconv.Atoi(os.Getenv("COLUMNS")); err == nil && c > 40 {
			return c
		}
		return 200
	}
	if ws, err := unix.IoctlGetWinsize(int(os.Stdout.Fd()), unix.TIOCGWINSZ); err == nil && ws.Col > 40 {
		return int(ws.Col)
	}
	return 120
}

// shortTitle drops the "standing: " a standing order's tasks start with
// (the project column and the symbol say enough), and shortens a lease's
// command to the program's name.
func shortTitle(t *queue.Task) string {
	title := strings.TrimPrefix(t.Title, "standing: ")
	if t.Kind == queue.KindLease && len(t.Command) > 0 {
		title = "lease: " + strings.Join(append([]string{filepath.Base(t.Command[0])}, t.Command[1:]...), " ")
	}
	return strings.TrimSpace(title)
}

// projectName is the project column: the folder's name, or for a lease
// (which has no project of its own) whose it is.
func projectName(t *queue.Task) string {
	if t.Kind == queue.KindLease && t.Source != "" {
		return strings.TrimPrefix(t.Source, "lease:")
	}
	return filepath.Base(t.Project)
}

// row is one task in a listing:
//
//	✓ 1213-125722-1514  12:57   s3                s3-vault · accepted 0.90 · batch …
//
// note may be "" and is cut to fit width.
func row(glyph, id, when, project, title, note string, width int) string {
	head := fmt.Sprintf("  %s %-16s  %-6s  %-20s  ", glyph, id, when, ui.TruncRunes(project, 20))
	room := width - (2 + 1 + 1 + 16 + 2 + 6 + 2 + 20 + 2)
	if room < 20 {
		room = 20
	}
	if note == "" {
		return head + ui.TruncRunes(title, min(room, 60))
	}
	title = ui.TruncRunes(title, min(room*2/3, 60)) // leave the note room to say something
	left := room - len([]rune(title)) - 3
	if left < 8 {
		return head + title
	}
	return head + title + ui.ColorDim + " · " + truncANSI(note, left) + ui.ColorReset
}

// truncANSI cuts s to n visible characters, keeping its colour codes.
func truncANSI(s string, n int) string {
	if len([]rune(ui.StripANSI(s))) <= n {
		return s
	}
	var b strings.Builder
	seen := 0
	for i := 0; i < len(s); {
		if s[i] == '\x1b' {
			j := strings.IndexByte(s[i:], 'm')
			if j < 0 {
				break
			}
			b.WriteString(s[i : i+j+1])
			i += j + 1
			continue
		}
		r := []rune(s[i:])[0]
		if seen == n-1 {
			b.WriteString("…")
			break
		}
		b.WriteRune(r)
		seen++
		i += len(string(r))
	}
	return b.String()
}

// taskRow is a task as a row, with what it is doing or how it ended.
func taskRow(t *queue.Task, note string, width int) string {
	title := shortTitle(t)
	if t.Parent != "" {
		title = "↳ " + title
	}
	when := t.Created
	if t.Finished() {
		when = t.Updated // finished: when it ended
	}
	return row(Glyph(t.Status), t.ID, When(when), projectName(t), title, note, width)
}

// taskNote is what a row says after the title: the verdict and result
// once finished, the stage and turn while running, the note otherwise.
func taskNote(t *queue.Task) string {
	note := strings.Join(strings.Fields(t.Note), " ")
	if t.Kind == queue.KindLease && t.Finished() {
		note = "" // says the command again; the symbol says how it ended
	}
	if t.Status == queue.StatusRunning && t.Progress.Action != "" {
		note = fmt.Sprintf("turn %d · %s", t.Progress.Turn, t.Progress.Action)
		if t.Kind != queue.KindCommand {
			note = t.CurrentStage() + " · " + note
		}
	}
	if (t.Status == queue.StatusReview || t.Status == queue.StatusDone) && t.Result != "" && t.AppliedCommit == "" && t.Kind != queue.KindLease {
		note = strings.Join(strings.Fields(t.Result), " ")
	}
	if t.Verdict != "" && t.Status != queue.StatusCancelled {
		v := fmt.Sprintf("%s%s %.2f%s%s", verdictColor(t.Verdict), t.Verdict, t.Confidence, ui.ColorReset, ui.ColorDim)
		if note != "" {
			v += " · " + note
		}
		note = v
	}
	if c := t.Cost(); c > 0 {
		note += " · " + money(c)
	}
	return note
}

// plural is "1 question", "3 questions".
func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return num(n) + " " + many
}
