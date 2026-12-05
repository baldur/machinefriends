package tools

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/baldur/machinefriends/internal/testkit"
)

// --- tools ---

func TestToolReadRange(t *testing.T) {
	t.Chdir(t.TempDir())
	os.WriteFile("f.txt", []byte("one\ntwo\nthree\nfour\nfive\n"), 0644)

	r := Read("f.txt", 2, 4)
	if !r.OK || !strings.Contains(r.Output, "    2  two\n    3  three\n    4  four\n") || strings.Contains(r.Output, "five") {
		t.Errorf("range 2-4: %+v", r)
	}
	if r := Read("f.txt", 0, 2); !r.OK || !strings.Contains(r.Output, "1  one") || strings.Contains(r.Output, "three") {
		t.Errorf("end only: %+v", r)
	}
	if r := Read("f.txt", 4, 0); !r.OK || !strings.Contains(r.Output, "5  five") || strings.Contains(r.Output, "three") {
		t.Errorf("start only: %+v", r)
	}
	if r := Read("f.txt", 9, 12); r.OK {
		t.Errorf("out of range should fail: %+v", r)
	}
	if r := Read("f.txt", 4, 2); r.OK {
		t.Errorf("reversed range should fail: %+v", r)
	}
	if r := Read("f.txt", 0, 0); r.Output != "one\ntwo\nthree\nfour\nfive\n" {
		t.Errorf("full read should be exact, got %q", r.Output)
	}
}

func TestApplyEdit(t *testing.T) {
	src := "func a() {\n\treturn 1\n}\n\nfunc b() {\n\treturn 2\n}\n"

	got, err := applyEdit(src, "\treturn 2", "\treturn 3")
	if err != nil || !strings.Contains(got, "return 3") || !strings.Contains(got, "return 1") {
		t.Fatalf("exact: %q %v", got, err)
	}

	if _, err := applyEdit(src, "}", "x"); err == nil {
		t.Error("ambiguous match should fail")
	}

	// Model used spaces instead of tabs.
	got, err = applyEdit(src, "func b() {\n    return 2\n}", "func b() {\n\treturn 22\n}")
	if err != nil {
		t.Fatalf("loose: %v", err)
	}
	if got != "func a() {\n\treturn 1\n}\n\nfunc b() {\n\treturn 22\n}\n" {
		t.Errorf("loose result = %q", got)
	}

	if _, err := applyEdit(src, "nope", "x"); err == nil {
		t.Error("missing text should fail")
	}
}

func TestApplyEditShowsClosestLines(t *testing.T) {
	src := "package main\n\nfunc handleRequest(w http.ResponseWriter) {\n\treturn\n}\n"
	_, err := applyEdit(src, "\nfunc handleRequest(w http.ResponseWriter, r *http.Request) {\n", "x")
	if err == nil || !strings.Contains(err.Error(), "3  func handleRequest(w http.ResponseWriter) {") {
		t.Fatalf("expected closest line hint, got %v", err)
	}
	// Blank lines in old must not make every line a "close" match.
	_, err = applyEdit(src, "\n\nzzz unrelated\n", "x")
	if err == nil || strings.Contains(err.Error(), "package main") {
		t.Errorf("unrelated text should give no hints, got %v", err)
	}
}

func TestUnifiedDiff(t *testing.T) {
	oldC := "a\nb\nc\nd\ne\nf\ng\nh\n"
	newC := "a\nb\nc\nX\nd\ne\nf\ng\nh\n"
	d := unifiedDiff("f.txt", oldC, newC)
	if strings.Count(d, "\n+X\n") != 1 || strings.Count(d, "\n+") != 2 || strings.Count(d, "\n-") != 0 {
		t.Errorf("an insertion should add exactly one line:\n%s", d)
	}
	if !strings.Contains(d, "@@ -1,6 +1,7 @@") {
		t.Errorf("bad hunk header:\n%s", d)
	}
	if unifiedDiff("f", oldC, oldC) != "" {
		t.Error("identical content should give empty diff")
	}
}

func TestResolvePath(t *testing.T) {
	for _, bad := range []string{"../x", "/etc/passwd", ".agent/history", ".git/config", "a/../../x"} {
		if _, err := ResolvePath(bad); err == nil {
			t.Errorf("%s should be rejected", bad)
		}
	}
	for _, ok := range []string{"main.go", "./sub/x.go", "."} {
		if _, err := ResolvePath(ok); err != nil {
			t.Errorf("%s rejected: %v", ok, err)
		}
	}
}

func TestExecUsesShell(t *testing.T) {
	r := Exec(context.Background(), `echo "a b" | tr a-z A-Z && echo done`)
	if !r.OK || !strings.Contains(r.Output, "A B") || !strings.Contains(r.Output, "done") {
		t.Fatalf("got %+v", r)
	}
	if r := Exec(context.Background(), "exit 3"); r.OK {
		t.Error("non-zero exit should fail")
	}
}

func TestExecCancelKillsChildren(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	start := time.Now()
	r := Exec(ctx, "sleep 30 & sleep 30; wait")
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("cancel took %s", took)
	}
	if r.OK || !strings.Contains(r.Output, "cancelled") {
		t.Errorf("got %+v", r)
	}
}

func TestIsSafeCommand(t *testing.T) {
	for _, ok := range []string{"go test ./...", "go build", "ls -la", "git status", "git diff HEAD~1", "cat main.go"} {
		if !IsSafeCommand(ok) {
			t.Errorf("%q should be safe", ok)
		}
	}
	for _, bad := range []string{"rm -rf x", "git push", "git reset --hard", "ls && rm -rf ~", "cat x > y", "go run .", "echo $(whoami)", "gofmt -w ."} {
		if IsSafeCommand(bad) {
			t.Errorf("%q should need confirmation", bad)
		}
	}
}

func TestWriteAndUndo(t *testing.T) {
	t.Chdir(t.TempDir())
	testkit.UseCapture(t)

	os.WriteFile("f.txt", []byte("v1\n"), 0644)
	if r := Write("f.txt", "v2\n"); !r.OK {
		t.Fatal(r.Output)
	}
	if r := Write("new/g.txt", "g\n"); !r.OK {
		t.Fatal(r.Output)
	}
	UndoLast()
	if _, err := os.Stat(filepath.Join("new", "g.txt")); !os.IsNotExist(err) {
		t.Error("undo should remove a file the agent created")
	}
	UndoLast()
	if b, _ := os.ReadFile("f.txt"); string(b) != "v1\n" {
		t.Errorf("undo restored %q", b)
	}
	if msg := UndoLast(); msg != "nothing to undo" {
		t.Errorf("got %q", msg)
	}
}

func TestDiffModeRejection(t *testing.T) {
	t.Chdir(t.TempDir())
	c := testkit.UseCapture(t)
	DiffMode = true
	defer func() { DiffMode = false }()
	os.WriteFile("f.txt", []byte("v1\n"), 0644)
	if r := Write("f.txt", "v2\n"); r.OK || !strings.Contains(r.Output, "rejected") {
		t.Errorf("rejected change should fail: %+v", r)
	}
	if b, _ := os.ReadFile("f.txt"); string(b) != "v1\n" {
		t.Error("file must not change when rejected")
	}
	if !strings.Contains(c.String(), "+v2") {
		t.Error("diff should be shown")
	}
}

func TestAutoCommit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Chdir(t.TempDir())
	testkit.UseCapture(t)
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(k, "test")
	}
	for _, k := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "test@example.com")
	}
	git := func(args ...string) string {
		out, err := exec.Command("git", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	git("init", "-q")
	os.WriteFile("user.txt", []byte("1\n"), 0644)
	git("add", ".")
	git("commit", "-q", "-m", "init")
	os.WriteFile("user.txt", []byte("2\n"), 0644) // user's own uncommitted change
	os.WriteFile("agent.txt", []byte("a\n"), 0644)

	AutoCommit([]string{"agent.txt"}, "add agent.txt", "make a file")

	if log := git("log", "--format=%s", "-1"); strings.TrimSpace(log) != "add agent.txt" {
		t.Errorf("last commit = %q", log)
	}
	if st := git("status", "--short"); !strings.Contains(st, "M user.txt") || strings.Contains(st, "agent.txt") {
		t.Errorf("only agent files should be committed, status:\n%s", st)
	}
}

func TestCommitSubject(t *testing.T) {
	if s := commitSubject("", "fix bug"); s != "agent: fix bug" {
		t.Errorf("got %q", s)
	}
	if s := commitSubject(strings.Repeat("x", 100), ""); len(s) != 72 {
		t.Errorf("subject should be capped, got %d chars", len(s))
	}
}
