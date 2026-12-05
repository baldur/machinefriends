package tools

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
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
