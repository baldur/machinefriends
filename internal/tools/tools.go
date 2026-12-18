package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/baldur/machinefriends/internal/config"
)

const (
	maxReadChars  = 12000 // ~3-4k tokens per file read
	maxExecChars  = 6000
	maxSearchHits = 50
	execTimeout   = 2 * time.Minute
)

type ToolResult struct {
	Output string
	OK     bool
}

func Fail(format string, args ...any) ToolResult {
	return ToolResult{fmt.Sprintf(format, args...), false}
}

// ResolvePath makes p relative to the working directory and rejects paths
// that escape it or touch the tool's own state (.mf, or the older .agent)
// or .git.
func ResolvePath(p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", errors.New("empty path")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	abs := p
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(cwd, p)
	}
	rel, err := filepath.Rel(cwd, filepath.Clean(abs))
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%s is outside the working directory", p)
	}
	first := strings.Split(rel, string(filepath.Separator))[0]
	if first == config.StateDir || first == ".agent" || first == ".git" {
		return "", fmt.Errorf("%s is off limits (internal state)", p)
	}
	return rel, nil
}

// openPath resolves p (ResolvePath) and opens the working directory as an
// os.Root, through which the file tools do all their reading and writing.
// The tools run in the worker, outside the sandbox, and a task's code can
// make symlinks: a root refuses any path that leads out of the working
// directory, symlinks included, with no gap between check and use. A
// symlink inside it that leads to .git, .mf or .agent is refused too.
func openPath(p string) (*os.Root, string, error) {
	rel, err := ResolvePath(p)
	if err != nil {
		return nil, "", err
	}
	if err := checkReal(rel); err != nil {
		return nil, "", err
	}
	root, err := os.OpenRoot(".")
	if err != nil {
		return nil, "", err
	}
	return root, rel, nil
}

// checkReal follows rel's symlinks (as far as it exists) and refuses it if
// it ends up outside the working directory or in its internal state.
func checkReal(rel string) error {
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	base, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return err
	}
	// The deepest part of the path that exists, then the rest as written.
	existing, rest := filepath.Join(cwd, rel), ""
	real, err := filepath.EvalSymlinks(existing)
	for err != nil && existing != cwd {
		rest = filepath.Join(filepath.Base(existing), rest)
		existing = filepath.Dir(existing)
		real, err = filepath.EvalSymlinks(existing)
	}
	if err != nil {
		return err
	}
	r, err := filepath.Rel(base, filepath.Join(real, rest))
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return fmt.Errorf("%s leads outside the working directory (through a symlink)", rel)
	}
	first := strings.Split(r, string(filepath.Separator))[0]
	if first == config.StateDir || first == ".agent" || first == ".git" {
		return fmt.Errorf("%s leads to %s, which is off limits (internal state)", rel, first)
	}
	return nil
}

func isBinary(data []byte) bool {
	return bytes.IndexByte(data[:min(len(data), 8000)], 0) >= 0
}

// Read returns a file's content. With start/end (1-based, inclusive,
// 0 = unset) it returns just that range, with line numbers.
func Read(path string, start, end int) ToolResult {
	root, rel, err := openPath(path)
	if err != nil {
		return Fail("%v", err)
	}
	defer root.Close()
	info, err := root.Stat(rel)
	if err != nil {
		return Fail("%v", err)
	}
	if info.IsDir() {
		return Fail("%s is a directory; use list instead", rel)
	}
	data, err := root.ReadFile(rel)
	if err != nil {
		return Fail("%v", err)
	}
	if isBinary(data) {
		return Fail("%s is a binary file (%d bytes)", rel, len(data))
	}
	content := string(data)

	if start == 0 && end == 0 {
		if len(content) <= maxReadChars {
			return ToolResult{content, true}
		}
		shown := content[:maxReadChars]
		lastLine := strings.Count(shown, "\n")
		return ToolResult{shown + fmt.Sprintf(
			"\n... [truncated at line %d of %d. Read the rest with start=%d. Do NOT write this file in full; use edit]",
			lastLine, strings.Count(content, "\n")+1, lastLine+1), true}
	}

	lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	total := len(lines)
	if start < 1 {
		start = 1
	}
	if end == 0 || end > total {
		end = total
	}
	if start > total {
		return Fail("%s has only %d lines", rel, total)
	}
	if start > end {
		return Fail("start (%d) is after end (%d)", start, end)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[lines %d-%d of %d; the line numbers are not part of the file]\n", start, end, total)
	for i := start; i <= end; i++ {
		fmt.Fprintf(&b, "%5d  %s\n", i, lines[i-1])
		if b.Len() > maxReadChars {
			fmt.Fprintf(&b, "... [stopped at line %d to save context; continue with start=%d]\n", i, i+1)
			break
		}
	}
	return ToolResult{b.String(), true}
}

func Write(path, content string) ToolResult {
	root, rel, err := openPath(path)
	if err != nil {
		return Fail("%v", err)
	}
	defer root.Close()
	old, existed := readIfExists(root, rel)
	return commitFile(root, rel, old, existed, content)
}

func Edit(path, oldText, newText string) ToolResult {
	root, rel, err := openPath(path)
	if err != nil {
		return Fail("%v", err)
	}
	defer root.Close()
	old, existed := readIfExists(root, rel)
	if !existed {
		return Fail("%s does not exist; use write to create it", rel)
	}
	updated, err := applyEdit(old, oldText, newText)
	if err != nil {
		return Fail("edit %s: %v", rel, err)
	}
	return commitFile(root, rel, old, true, updated)
}

func readIfExists(root *os.Root, rel string) (string, bool) {
	data, err := root.ReadFile(rel)
	if err != nil {
		return "", false
	}
	return string(data), true
}

// commitFile writes newContent to rel.
func commitFile(root *os.Root, rel, oldContent string, existed bool, newContent string) ToolResult {
	if existed && oldContent == newContent {
		return ToolResult{fmt.Sprintf("%s unchanged (new content is identical)", rel), true}
	}
	if dir := filepath.Dir(rel); dir != "." {
		if err := root.MkdirAll(dir, 0755); err != nil {
			return Fail("%v", err)
		}
	}
	if err := root.WriteFile(rel, []byte(newContent), 0644); err != nil {
		return Fail("%v", err)
	}
	verb := "updated"
	if !existed {
		verb = "created"
	}
	return ToolResult{fmt.Sprintf("%s %s (%d lines)", verb, rel, strings.Count(newContent, "\n")), true}
}

// applyEdit replaces the single occurrence of oldText in content. If there is
// no exact match it retries line by line ignoring indentation and trailing
// whitespace, which covers the common tabs-vs-spaces mistake.
func applyEdit(content, oldText, newText string) (string, error) {
	if strings.TrimSpace(oldText) == "" {
		return "", errors.New("old text is empty; use write to create a file")
	}
	switch n := strings.Count(content, oldText); {
	case n == 1:
		return strings.Replace(content, oldText, newText, 1), nil
	case n > 1:
		return "", fmt.Errorf("old text matches %d places; include more surrounding lines so it is unique", n)
	}

	lines := strings.SplitAfter(content, "\n")
	want := strings.Split(strings.Trim(oldText, "\n"), "\n")
	same := func(a, b string) bool { return strings.TrimSpace(a) == strings.TrimSpace(b) }
	match, count := -1, 0
	for i := 0; i+len(want) <= len(lines); i++ {
		ok := true
		for k := range want {
			if !same(lines[i+k], want[k]) {
				ok = false
				break
			}
		}
		if ok {
			match = i
			count++
		}
	}
	switch {
	case count == 0:
		msg := "old text not found; read the file again and copy the lines exactly"
		if hints := closestLines(lines, want); len(hints) > 0 {
			msg += ". Closest lines in the file:\n" + strings.Join(hints, "\n")
		}
		return "", errors.New(msg)
	case count > 1:
		return "", fmt.Errorf("old text matches %d places; include more surrounding lines so it is unique", count)
	}
	before := strings.Join(lines[:match], "")
	replaced := strings.Join(lines[match:match+len(want)], "")
	after := strings.Join(lines[match+len(want):], "")
	repl := strings.Trim(newText, "\n")
	if repl != "" && strings.HasSuffix(replaced, "\n") {
		repl += "\n"
	}
	return before + repl + after, nil
}

// closestLines finds up to 5 file lines that look like the most distinctive
// (longest) line of the edit's old text, to help the model correct itself.
func closestLines(lines, want []string) []string {
	anchor := ""
	for _, w := range want {
		if t := strings.TrimSpace(w); len(t) > len(anchor) {
			anchor = t
		}
	}
	if len(anchor) < 3 {
		return nil
	}
	type scored struct{ line, score int }
	var cands []scored
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if t == "" {
			continue
		}
		score := 0
		switch {
		case t == anchor:
			score = 1000
		case strings.Contains(t, anchor) || (len(t) >= 8 && strings.Contains(anchor, t)):
			score = 500
		default:
			for score < len(t) && score < len(anchor) && t[score] == anchor[score] {
				score++
			}
		}
		if score >= min(8, len(anchor)) {
			cands = append(cands, scored{i, score})
		}
	}
	sort.SliceStable(cands, func(a, b int) bool { return cands[a].score > cands[b].score })
	if len(cands) > 5 {
		cands = cands[:5]
	}
	sort.Slice(cands, func(a, b int) bool { return cands[a].line < cands[b].line })
	var out []string
	for _, c := range cands {
		out = append(out, fmt.Sprintf("%5d  %s", c.line+1, strings.TrimRight(lines[c.line], "\r\n")))
	}
	return out
}

// --- list / search / exec ---

func SkipDir(name string) bool {
	return name == ".git" || name == config.StateDir || name == ".agent" || name == "node_modules" || name == "vendor"
}

func List(path string) ToolResult {
	root, rel, err := openPath(path)
	if err != nil {
		return Fail("%v", err)
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), filepath.ToSlash(rel))
	if err != nil {
		return Fail("%v", err)
	}
	var lines []string
	for _, e := range entries {
		if SkipDir(e.Name()) {
			continue
		}
		if e.IsDir() {
			lines = append(lines, e.Name()+"/")
			continue
		}
		size := int64(0)
		if info, err := e.Info(); err == nil {
			size = info.Size()
		}
		lines = append(lines, fmt.Sprintf("%s (%d bytes)", e.Name(), size))
	}
	if len(lines) == 0 {
		return ToolResult{"(empty)", true}
	}
	return ToolResult{strings.Join(lines, "\n"), true}
}

func Search(pattern, dir string) ToolResult {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return Fail("bad regex: %v", err)
	}
	r, start, err := openPath(dir)
	if err != nil {
		return Fail("%v", err)
	}
	defer r.Close()
	fsys := r.FS()
	start = filepath.ToSlash(start)
	var matches []string
	errStop := errors.New("stop")
	fs.WalkDir(fsys, start, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if path != start && (SkipDir(d.Name()) || strings.HasPrefix(d.Name(), ".")) {
				return fs.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 { // may lead to internal state; the file it points to is searched where it is
			return nil
		}
		if info, err := d.Info(); err != nil || info.Size() > 1_000_000 {
			return nil
		}
		data, err := fs.ReadFile(fsys, path)
		if err != nil || isBinary(data) {
			return nil
		}
		for i, line := range strings.Split(string(data), "\n") {
			if re.MatchString(line) {
				line = strings.TrimSpace(line)
				if len(line) > 200 {
					line = line[:200] + "..."
				}
				matches = append(matches, fmt.Sprintf("%s:%d: %s", path, i+1, line))
				if len(matches) >= maxSearchHits {
					return errStop
				}
			}
		}
		return nil
	})
	if len(matches) == 0 {
		return ToolResult{"no matches", true}
	}
	out := strings.Join(matches, "\n")
	if len(matches) >= maxSearchHits {
		out += fmt.Sprintf("\n... [stopped after %d matches; narrow the pattern or dir]", maxSearchHits)
	}
	return ToolResult{out, true}
}

// Exec runs cmd with sh -c. Cancelling ctx (Ctrl-C) or the timeout kills
// the command and everything it started.
func Exec(ctx context.Context, cmd string) ToolResult {
	return runArgv(ctx, Current, []string{"sh", "-c", cmd}, execTimeout)
}

// ExecTimeout is Exec with its own time limit, for a project's setup and
// checks, which can take longer than a command the model runs.
func ExecTimeout(ctx context.Context, cmd string, limit time.Duration) ToolResult {
	return runArgv(ctx, Current, []string{"sh", "-c", cmd}, limit)
}

// ExecIn is ExecTimeout in a given sandbox instead of Current, for the one
// command (a project's setup) that may write where the others may not.
func ExecIn(ctx context.Context, sb *Sandbox, cmd string, limit time.Duration) ToolResult {
	return runArgv(ctx, sb, []string{"sh", "-c", cmd}, limit)
}

// ExecArgv runs a program directly, without a shell: nothing in the
// arguments is expanded or interpreted. Used for unattended tasks.
func ExecArgv(ctx context.Context, argv []string) ToolResult {
	if len(argv) == 0 {
		return Fail("empty command")
	}
	return runArgv(ctx, Current, argv, execTimeout)
}

func runArgv(ctx context.Context, sb *Sandbox, argv []string, limit time.Duration) ToolResult {
	tctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	argv, err := sb.wrap(argv)
	if err != nil {
		return Fail("%v", err)
	}
	c := exec.CommandContext(tctx, argv[0], argv[1:]...)
	c.Env = append(sb.env(os.Environ()), "GIT_TERMINAL_PROMPT=0", "GIT_PAGER=cat", "PAGER=cat")
	SetProcessGroup(c)
	c.WaitDelay = 3 * time.Second // don't hang on children that keep pipes open
	out, err := c.CombinedOutput()
	output := TruncateMiddle(string(out), maxExecChars)
	if strings.TrimSpace(output) == "" {
		output = "(no output)"
	}
	switch {
	case ctx.Err() != nil:
		return Fail("%s\n[cancelled by the user]", output)
	case tctx.Err() == context.DeadlineExceeded:
		return Fail("%s\n[killed: timed out after %s]", output, limit)
	case err != nil:
		return Fail("%s\n[%v]", output, err)
	}
	return ToolResult{output + "\n[exit 0]", true}
}

// SafeCommands are the command prefixes every unattended task may run (see
// UnattendedCommand); projects and the config can add more.
var SafeCommands = []string{
	"go build", "go test", "go vet", "go doc", "go list", "go version",
	"gofmt -l", "gofmt -d", "ls", "cat", "head", "tail", "wc", "pwd",
	"git status", "git diff", "git log", "git show",
}

// SplitArgs splits a command line into words like a shell does for quotes
// and backslashes, but expands nothing: no globs, ~, $VAR or operators.
func SplitArgs(cmd string) ([]string, error) {
	var args []string
	var cur strings.Builder
	inWord, quote, escaped := false, rune(0), false
	for _, r := range cmd {
		switch {
		case escaped:
			cur.WriteRune(r)
			escaped = false
		case quote == '\'':
			if r == '\'' {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case quote == '"':
			switch r {
			case '"':
				quote = 0
			case '\\':
				escaped = true
			default:
				cur.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote, inWord = r, true
		case r == '\\':
			escaped, inWord = true, true
		case r == ' ' || r == '\t' || r == '\n':
			if inWord {
				args = append(args, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteRune(r)
			inWord = true
		}
	}
	if quote != 0 || escaped {
		return nil, errors.New("unfinished quote or escape")
	}
	if inWord {
		args = append(args, cur.String())
	}
	return args, nil
}

// riskyFlags make an allowed program run or write something else.
var riskyFlags = []string{"-exec", "-toolexec", "-vettool", "-o", "--output", "-modfile", "--exec-path", "-c"}

// UnattendedCommand checks a command for an unattended task and returns the
// words to run without a shell: it must start with an allowed prefix, stay
// inside the worktree and avoid flags that run or write other things.
func UnattendedCommand(cmd string, prefixes []string) ([]string, string) {
	argv, err := SplitArgs(cmd)
	if err != nil || len(argv) == 0 {
		return nil, "could not read the command: " + fmt.Sprint(err)
	}
	allowed := false
	for _, p := range prefixes {
		pf := strings.Fields(p)
		if len(pf) == 0 || len(argv) < len(pf) {
			continue
		}
		match := true
		for i := range pf {
			if argv[i] != pf[i] {
				match = false
				break
			}
		}
		if match {
			allowed = true
			break
		}
	}
	if !allowed {
		return nil, "not on the list of commands unattended tasks may run"
	}
	for _, a := range argv[1:] {
		v := a
		if i := strings.IndexByte(a, '='); i >= 0 && strings.HasPrefix(a, "-") {
			for _, f := range riskyFlags {
				if a[:i] == f {
					return nil, "the flag " + f + " is not allowed in unattended tasks"
				}
			}
			v = a[i+1:]
		}
		for _, f := range riskyFlags {
			if a == f {
				return nil, "the flag " + f + " is not allowed in unattended tasks"
			}
		}
		if strings.HasPrefix(v, "/") || strings.HasPrefix(v, "~") || v == ".." || strings.HasPrefix(v, "../") ||
			strings.Contains(v, "/../") || strings.HasSuffix(v, "/..") {
			return nil, "commands may only use paths inside the project (no absolute paths, ~ or ..)"
		}
	}
	return argv, ""
}

// TruncateMiddle keeps the start and end of long output; errors are usually
// at the end, context at the start.
func TruncateMiddle(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	head := limit / 3
	tail := limit - head
	return s[:head] + fmt.Sprintf("\n... [%d chars omitted] ...\n", len(s)-limit) + s[len(s)-tail:]
}

func Indent(s, prefix string) string {
	s = strings.TrimRight(s, "\n")
	if s == "" {
		return ""
	}
	return prefix + strings.ReplaceAll(s, "\n", "\n"+prefix) + "\n"
}
