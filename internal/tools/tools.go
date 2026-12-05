package tools

import (
	"bytes"
	"context"
	"encoding/json"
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
	"github.com/baldur/machinefriends/internal/ui"
)

const (
	maxReadChars  = 12000 // ~3-4k tokens per file read
	maxExecChars  = 6000
	maxSearchHits = 50
	execTimeout   = 2 * time.Minute
	backupDir     = config.StateDir + "/backups"
	backupJournal = config.StateDir + "/backups/journal.json"
)

var DiffMode bool // show a diff and ask before every file change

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

func isBinary(data []byte) bool {
	return bytes.IndexByte(data[:min(len(data), 8000)], 0) >= 0
}

// Read returns a file's content. With start/end (1-based, inclusive,
// 0 = unset) it returns just that range, with line numbers.
func Read(path string, start, end int) ToolResult {
	rel, err := ResolvePath(path)
	if err != nil {
		return Fail("%v", err)
	}
	info, err := os.Stat(rel)
	if err != nil {
		return Fail("%v", err)
	}
	if info.IsDir() {
		return Fail("%s is a directory; use list instead", rel)
	}
	data, err := os.ReadFile(rel)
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
	rel, err := ResolvePath(path)
	if err != nil {
		return Fail("%v", err)
	}
	old, existed := readIfExists(rel)
	return commitFile(rel, old, existed, content)
}

func Edit(path, oldText, newText string) ToolResult {
	rel, err := ResolvePath(path)
	if err != nil {
		return Fail("%v", err)
	}
	old, existed := readIfExists(rel)
	if !existed {
		return Fail("%s does not exist; use write to create it", rel)
	}
	updated, err := applyEdit(old, oldText, newText)
	if err != nil {
		return Fail("edit %s: %v", rel, err)
	}
	return commitFile(rel, old, true, updated)
}

func readIfExists(rel string) (string, bool) {
	data, err := os.ReadFile(rel)
	if err != nil {
		return "", false
	}
	return string(data), true
}

// commitFile writes newContent to rel after optional user confirmation,
// recording a backup so the change can be undone.
func commitFile(rel, oldContent string, existed bool, newContent string) ToolResult {
	if existed && oldContent == newContent {
		return ToolResult{fmt.Sprintf("%s unchanged (new content is identical)", rel), true}
	}
	if DiffMode {
		ui.Current.Print(Indent(colorizeDiff(unifiedDiff(rel, oldContent, newContent)), "    "))
		if !ui.Current.Confirm(fmt.Sprintf("  apply change to %s?", rel)) {
			return Fail("the user rejected the change to %s", rel)
		}
	}
	if err := recordBackup(rel, oldContent, existed); err != nil {
		ui.Say("  %swarning: no backup for %s: %v%s\n", ui.ColorYellow, rel, err, ui.ColorReset)
	}
	if dir := filepath.Dir(rel); dir != "." {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return Fail("%v", err)
		}
	}
	if err := os.WriteFile(rel, []byte(newContent), 0644); err != nil {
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

// --- backups / undo ---

type backupEntry struct {
	Path    string `json:"path"`
	Backup  string `json:"backup,omitempty"`
	Existed bool   `json:"existed"`
	Time    string `json:"time"`
}

func loadJournal() []backupEntry {
	var entries []backupEntry
	if data, err := os.ReadFile(backupJournal); err == nil {
		json.Unmarshal(data, &entries)
	}
	return entries
}

func saveJournal(entries []backupEntry) error {
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(backupJournal, data, 0644)
}

func recordBackup(rel, oldContent string, existed bool) error {
	if err := config.EnsureStateDir(); err != nil {
		return err
	}
	if err := os.MkdirAll(backupDir, 0755); err != nil {
		return err
	}
	e := backupEntry{Path: rel, Existed: existed, Time: time.Now().Format(time.RFC3339)}
	if existed {
		name := fmt.Sprintf("%d-%s", time.Now().UnixNano(), strings.ReplaceAll(rel, string(filepath.Separator), "__"))
		e.Backup = filepath.Join(backupDir, name)
		if err := os.WriteFile(e.Backup, []byte(oldContent), 0644); err != nil {
			return err
		}
	}
	return saveJournal(append(loadJournal(), e))
}

// UndoLast reverts the most recent file change made by the agent.
func UndoLast() string {
	entries := loadJournal()
	if len(entries) == 0 {
		return "nothing to undo"
	}
	e := entries[len(entries)-1]
	if e.Existed {
		data, err := os.ReadFile(e.Backup)
		if err != nil {
			return fmt.Sprintf("cannot read backup %s: %v", e.Backup, err)
		}
		if err := os.WriteFile(e.Path, data, 0644); err != nil {
			return fmt.Sprintf("cannot restore %s: %v", e.Path, err)
		}
		os.Remove(e.Backup)
	} else if err := os.Remove(e.Path); err != nil && !os.IsNotExist(err) {
		return fmt.Sprintf("cannot remove %s: %v", e.Path, err)
	}
	if err := saveJournal(entries[:len(entries)-1]); err != nil {
		return fmt.Sprintf("undo applied but journal not saved: %v", err)
	}
	if e.Existed {
		return fmt.Sprintf("restored %s (%d more undo steps)", e.Path, len(entries)-1)
	}
	return fmt.Sprintf("removed %s, which the agent created (%d more undo steps)", e.Path, len(entries)-1)
}

// --- list / search / exec ---

func SkipDir(name string) bool {
	return name == ".git" || name == config.StateDir || name == ".agent" || name == "node_modules" || name == "vendor"
}

func List(path string) ToolResult {
	rel, err := ResolvePath(path)
	if err != nil {
		return Fail("%v", err)
	}
	entries, err := os.ReadDir(rel)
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
	root, err := ResolvePath(dir)
	if err != nil {
		return Fail("%v", err)
	}
	var matches []string
	errStop := errors.New("stop")
	filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if path != root && (SkipDir(d.Name()) || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if info, err := d.Info(); err != nil || info.Size() > 1_000_000 {
			return nil
		}
		data, err := os.ReadFile(path)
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
	return runArgv(ctx, []string{"sh", "-c", cmd})
}

// ExecArgv runs a program directly, without a shell: nothing in the
// arguments is expanded or interpreted. Used for unattended tasks.
func ExecArgv(ctx context.Context, argv []string) ToolResult {
	if len(argv) == 0 {
		return Fail("empty command")
	}
	return runArgv(ctx, argv)
}

func runArgv(ctx context.Context, argv []string) ToolResult {
	tctx, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()
	c := exec.CommandContext(tctx, argv[0], argv[1:]...)
	c.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_PAGER=cat", "PAGER=cat")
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
		return Fail("%s\n[killed: timed out after %s]", output, execTimeout)
	case err != nil:
		return Fail("%s\n[%v]", output, err)
	}
	return ToolResult{output + "\n[exit 0]", true}
}

// SafeCommands may run without asking when --confirm-exec is on. A command
// only counts as safe if it starts with one of these and uses no shell
// operators, so "ls && rm -rf ~" still needs confirmation.
var SafeCommands = []string{
	"go build", "go test", "go vet", "go doc", "go list", "go version",
	"gofmt -l", "gofmt -d", "ls", "cat", "head", "tail", "wc", "pwd",
	"git status", "git diff", "git log", "git show",
}

func IsSafeCommand(cmd string) bool {
	if strings.ContainsAny(cmd, ";&|`$<>()\n\\") {
		return false
	}
	fields := strings.Fields(cmd)
	for _, s := range SafeCommands {
		sf := strings.Fields(s)
		if len(fields) < len(sf) {
			continue
		}
		match := true
		for i := range sf {
			if fields[i] != sf[i] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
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
