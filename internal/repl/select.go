package repl

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/x/ansi"
	"github.com/mattn/go-runewidth"

	"github.com/baldur/machinefriends/internal/ui"
)

// Selecting text with the mouse inside the full-screen view: a drag in a
// column (or the console or worklist) selects text in that column only,
// shown in reverse video, and letting go copies it to the clipboard as it
// was written: lines the screen wrapped are joined again, without colours.

type point struct{ row, col int } // a row of the pane's wrapped text, a cell in it

type selection struct {
	p          *pane
	left, top  int // where the pane's text starts on the screen
	start, end point
}

func (a point) before(b point) bool { return a.row < b.row || a.row == b.row && a.col < b.col }

// ordered is the selection from its first point to its last.
func (s *selection) ordered() (point, point) {
	if s.end.before(s.start) {
		return s.end, s.start
	}
	return s.start, s.end
}

func (s *selection) at(x, y int) point {
	return point{row: max(0, s.p.vp.YOffset+y-s.top), col: max(0, x-s.left)}
}

// extend moves the selection's end to the mouse, scrolling when it goes
// past the top or bottom of the pane.
func (s *selection) extend(x, y int) {
	switch {
	case y < s.top:
		s.p.scroll(-1)
		y = s.top
	case y >= s.top+s.p.vp.Height:
		s.p.scroll(1)
		y = s.top + s.p.vp.Height - 1
	}
	s.end = s.at(x, y)
}

// selectAt starts a selection at a mouse press, or returns nil when the
// press isn't on text.
func (m *tuiModel) selectAt(x, y int) *selection {
	var p *pane
	left, top := 0, 1
	switch {
	case m.showQueue:
		p = m.queuePane
	case m.showConsole:
		p = m.console
	default:
		top = columnChrome - 1 // the column header and its rule
		for _, v := range m.visible() {
			c := m.pane(v.name)
			if x >= left && x < left+c.vp.Width {
				p = c
				break
			}
			left += c.vp.Width + 1
		}
	}
	if p == nil || y < top || y >= top+p.vp.Height {
		return nil
	}
	s := &selection{p: p, left: left, top: top}
	s.start = s.at(x, y)
	s.end = s.start
	return s
}

// wrappedRow is one screen row of a pane: which line of the text it shows,
// and where in that line (byte offsets, without colours).
type wrappedRow struct {
	line       int
	start, end int
	text       string
}

// rows wraps the pane's text the way its viewport does, remembering where
// each row came from, so a selection can be copied as the original lines.
func (p *pane) rows() ([]wrappedRow, []string) {
	lines := strings.Split(ui.StripANSI(p.log.String()), "\n")
	var out []wrappedRow
	for i, line := range lines {
		pos := 0
		for _, rt := range strings.Split(ansi.Wrap(line, max(p.vp.Width, 1), ""), "\n") {
			r := wrappedRow{line: i, start: pos, end: pos, text: rt}
			if core := strings.TrimRight(rt, " "); core != "" {
				if k := strings.Index(line[pos:], core); k >= 0 {
					r.start = pos + k
					r.end = r.start + len(core)
					pos = r.end
				}
			}
			out = append(out, r)
		}
	}
	return out, lines
}

// cellOffset is the byte offset in s of display cell col.
func cellOffset(s string, col int) int {
	w := 0
	for i, r := range s {
		if w >= col {
			return i
		}
		w += runewidth.RuneWidth(r)
	}
	return len(s)
}

// text is what the selection covers, as written.
func (s *selection) text() string {
	a, b := s.ordered()
	rows, lines := s.p.rows()
	if len(rows) == 0 {
		return ""
	}
	a.row, b.row = min(a.row, len(rows)-1), min(b.row, len(rows)-1)
	offset := func(pt point, inclusive bool) (int, int) {
		r := rows[pt.row]
		col := pt.col
		if inclusive {
			col++
		}
		// The row's text is the line from r.start on (a wrapped row
		// drops the space it broke at), so its cells line up with it.
		return r.line, min(r.start+cellOffset(r.text, col), r.end)
	}
	la, oa := offset(a, false)
	lb, ob := offset(b, true)
	if la == lb {
		return lines[la][oa:max(oa, ob)]
	}
	parts := []string{lines[la][oa:]}
	parts = append(parts, lines[la+1:lb]...)
	parts = append(parts, lines[lb][:ob])
	return strings.Join(parts, "\n")
}

// copy puts the selection on the clipboard and says so, or returns "" for
// a click that selected nothing.
func (s *selection) copy() string {
	if s.start == s.end {
		return ""
	}
	text := s.text()
	if strings.TrimSpace(text) == "" {
		return ""
	}
	if err := copyText(text); err != nil {
		return "couldn't copy: " + err.Error()
	}
	if n := strings.Count(text, "\n") + 1; n > 1 {
		return fmt.Sprintf("copied %d lines", n)
	}
	return fmt.Sprintf("copied %d characters", len([]rune(text)))
}

// paneView is the pane as shown, with the selection in reverse video.
func (m *tuiModel) paneView(p *pane) string {
	content := p.vp.View()
	if m.sel == nil || m.sel.p != p {
		return content
	}
	a, b := m.sel.ordered()
	lines := strings.Split(content, "\n")
	for i, l := range lines {
		row := p.vp.YOffset + i
		if row < a.row || row > b.row {
			continue
		}
		plain := ui.StripANSI(l)
		c0, c1 := 0, p.vp.Width
		if row == a.row {
			c0 = a.col
		}
		if row == b.row {
			c1 = b.col + 1
		}
		lines[i] = ansi.Cut(plain, 0, c0) + "\x1b[7m" + ansi.Cut(plain, c0, c1) + "\x1b[27m" + ansi.Cut(plain, c1, p.vp.Width)
	}
	return strings.Join(lines, "\n")
}
