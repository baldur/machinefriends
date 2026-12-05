package tools

import (
	"fmt"
	"strings"

	"github.com/baldur/machinefriends/internal/ui"
)

type diffOp struct {
	kind byte // ' ' unchanged, '-' removed, '+' added
	line string
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(s, "\n"), "\n")
}

// diffLines computes a line diff using a longest-common-subsequence table.
// Common prefix and suffix are stripped first to keep the table small.
func diffLines(a, b []string) []diffOp {
	var ops []diffOp
	p := 0
	for p < len(a) && p < len(b) && a[p] == b[p] {
		ops = append(ops, diffOp{' ', a[p]})
		p++
	}
	s := 0
	for s < len(a)-p && s < len(b)-p && a[len(a)-1-s] == b[len(b)-1-s] {
		s++
	}
	am, bm := a[p:len(a)-s], b[p:len(b)-s]
	n, m := len(am), len(bm)

	if n*m > 4_000_000 {
		// Too large for the simple table: show it as a full replacement.
		for _, l := range am {
			ops = append(ops, diffOp{'-', l})
		}
		for _, l := range bm {
			ops = append(ops, diffOp{'+', l})
		}
	} else {
		lcs := make([][]int32, n+1)
		for i := range lcs {
			lcs[i] = make([]int32, m+1)
		}
		for i := n - 1; i >= 0; i-- {
			for j := m - 1; j >= 0; j-- {
				switch {
				case am[i] == bm[j]:
					lcs[i][j] = lcs[i+1][j+1] + 1
				case lcs[i+1][j] >= lcs[i][j+1]:
					lcs[i][j] = lcs[i+1][j]
				default:
					lcs[i][j] = lcs[i][j+1]
				}
			}
		}
		i, j := 0, 0
		for i < n && j < m {
			switch {
			case am[i] == bm[j]:
				ops = append(ops, diffOp{' ', am[i]})
				i++
				j++
			case lcs[i+1][j] >= lcs[i][j+1]:
				ops = append(ops, diffOp{'-', am[i]})
				i++
			default:
				ops = append(ops, diffOp{'+', bm[j]})
				j++
			}
		}
		for ; i < n; i++ {
			ops = append(ops, diffOp{'-', am[i]})
		}
		for ; j < m; j++ {
			ops = append(ops, diffOp{'+', bm[j]})
		}
	}

	for k := len(a) - s; k < len(a); k++ {
		ops = append(ops, diffOp{' ', a[k]})
	}
	return ops
}

// unifiedDiff returns a unified diff with 3 lines of context, or "" if the
// contents are identical.
func unifiedDiff(path, oldContent, newContent string) string {
	const context = 3
	ops := diffLines(splitLines(oldContent), splitLines(newContent))

	// Line numbers (0-based) in old/new before each op.
	ai := make([]int, len(ops)+1)
	bi := make([]int, len(ops)+1)
	changed := false
	for k, op := range ops {
		ai[k+1], bi[k+1] = ai[k], bi[k]
		if op.kind != '+' {
			ai[k+1]++
		}
		if op.kind != '-' {
			bi[k+1]++
		}
		if op.kind != ' ' {
			changed = true
		}
	}
	if !changed {
		return ""
	}

	var out strings.Builder
	fmt.Fprintf(&out, "--- a/%s\n+++ b/%s\n", path, path)
	i := 0
	for i < len(ops) {
		for i < len(ops) && ops[i].kind == ' ' {
			i++
		}
		if i >= len(ops) {
			break
		}
		start := max(0, i-context)
		last := i
		j := i
		for j < len(ops) {
			if ops[j].kind != ' ' {
				last = j
			} else if j-last > 2*context {
				break
			}
			j++
		}
		end := min(len(ops), last+context+1)

		oldStart, newStart := ai[start]+1, bi[start]+1
		oldCount, newCount := ai[end]-ai[start], bi[end]-bi[start]
		if oldCount == 0 {
			oldStart--
		}
		if newCount == 0 {
			newStart--
		}
		fmt.Fprintf(&out, "@@ -%d,%d +%d,%d @@\n", oldStart, oldCount, newStart, newCount)
		for _, op := range ops[start:end] {
			out.WriteByte(op.kind)
			out.WriteString(op.line)
			out.WriteByte('\n')
		}
		i = end
	}
	return out.String()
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
