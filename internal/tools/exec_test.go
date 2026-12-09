package tools

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestUnattendedCommand(t *testing.T) {
	allow := append(append([]string(nil), SafeCommands...), "pnpm test")
	for _, ok := range []string{"go test ./...", `go test -run "TestA|TestB" ./...`, "cat main.go", "ls -la sub/dir",
		"git diff HEAD~1", "go vet ./pkg/...", "pnpm test --filter web"} {
		if argv, why := UnattendedCommand(ok, allow); why != "" || len(argv) == 0 {
			t.Errorf("%q should be allowed: %s", ok, why)
		}
	}
	if argv, _ := UnattendedCommand(`go test -run "TestA|TestB" ./...`, allow); argv[3] != "TestA|TestB" {
		t.Errorf("quotes are removed, nothing is expanded: %q", argv)
	}
	for _, bad := range []string{
		"rm -rf x", "pnpm testx", "pnpm install", "",
		"cat /etc/passwd", "cat ~/.ssh/id_rsa", `cat "/Users/u/.ssh/id_rsa"`, "cat '../other/secret'",
		"head ..", "ls sub/../../x", "git -C /elsewhere diff", "git --git-dir=/x/.git log",
		`git log -p --output="main.go"`, `go test -exec "rm -rf somedir" ./...`, "go vet -vettool=./x ./...",
		"go build -o out .", "go test -toolexec=./x ./...", `cat "unfinished`,
	} {
		if _, why := UnattendedCommand(bad, allow); why == "" {
			t.Errorf("%q should be refused", bad)
		}
	}
}

func TestSplitArgs(t *testing.T) {
	got, err := SplitArgs(`a 'b c' "d \"e\"" f\ g *.go $HOME`)
	want := []string{"a", "b c", `d "e"`, "f g", "*.go", "$HOME"}
	if err != nil || strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("got %q, want %q (%v)", got, want, err)
	}
}

func TestSandboxLimitsWritesReadsAndNetwork(t *testing.T) {
	if !SandboxAvailable() {
		t.Skip("sandbox-exec is macOS only")
	}
	work, outside, secret := t.TempDir(), t.TempDir(), t.TempDir()
	os.WriteFile(secret+"/key", []byte("s3cret"), 0644)
	os.WriteFile(work+"/notes", []byte("fine"), 0644)
	Current = &Sandbox{Writable: []string{work, "/dev"}, DenyRead: []string{secret}}
	defer func() { Current = nil }()
	ctx := context.Background()
	if r := ExecArgv(ctx, []string{"sh", "-c", "echo hi > " + work + "/ok && cat " + work + "/notes"}); !r.OK {
		t.Fatalf("writing in the work folder should work: %s", r.Output)
	}
	if r := ExecArgv(ctx, []string{"sh", "-c", "echo hi > " + outside + "/nope"}); r.OK {
		t.Error("writing outside the work folder must fail")
	}
	if _, err := os.Stat(outside + "/nope"); err == nil {
		t.Error("the file outside must not exist")
	}
	if r := ExecArgv(ctx, []string{"cat", secret + "/key"}); r.OK || strings.Contains(r.Output, "s3cret") {
		t.Errorf("reading a denied folder must fail: %s", r.Output)
	}
	if !strings.Contains(Current.Profile(), "deny network-outbound") {
		t.Error("network should be limited to this machine by default")
	}
	Current.Network = true
	if strings.Contains(Current.Profile(), "network-outbound") {
		t.Error("a project that allows the network gets it")
	}
}

func TestTaskSandboxCoversSecrets(t *testing.T) {
	home, _ := os.UserHomeDir()
	s := TaskSandbox("/x/tasks/1/worktree", "/proj/.git/worktrees/worktree", "/x", false)
	p := s.Profile()
	for _, want := range []string{home + "/.ssh", home + "/.aws", "/x/tasks/1/worktree", "/proj/.git/worktrees/worktree"} {
		if !strings.Contains(p, want) {
			t.Errorf("profile should mention %s", want)
		}
	}
}

// When a task works on MachineFriends itself, its checks run these tests
// inside the task's sandbox, and macOS refuses to apply a second sandbox
// there. Commands must then run (still confined by the outer one) instead of
// failing with "sandbox_apply: Operation not permitted".
func TestCommandsInsideASandboxRunWithoutASecondOne(t *testing.T) {
	if os.Getenv("MF_NESTED_PROBE") == "1" {
		if !insideSandbox() {
			t.Fatal("inside a restrictive sandbox, insideSandbox should say so")
		}
		Current = &Sandbox{Writable: []string{t.TempDir(), "/dev"}}
		defer func() { Current = nil }()
		if r := Exec(context.Background(), "echo inside"); !r.OK || !strings.Contains(r.Output, "inside") {
			t.Fatalf("a command inside a sandbox should run: %s", r.Output)
		}
		return
	}
	if runtime.GOOS != "darwin" {
		t.Skip("sandbox-exec is macOS only")
	}
	if insideSandbox() {
		t.Skip("already inside a sandbox: the child run below is this case")
	}
	profile := `(version 1)(allow default)(deny file-write* (require-not (require-any (subpath "/private/tmp") (subpath "/private/var/folders") (subpath "/dev"))))`
	cmd := exec.Command("sandbox-exec", "-p", profile, os.Args[0], "-test.run", "^TestCommandsInsideASandboxRunWithoutASecondOne$", "-test.count=1")
	cmd.Env = append(os.Environ(), "MF_NESTED_PROBE=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the run inside a sandbox failed: %v\n%s", err, out)
	}
	if !SandboxAvailable() {
		t.Error("outside a sandbox, sandbox-exec should still be used")
	}
}

func TestACommandPastItsLimitIsKilled(t *testing.T) {
	start := time.Now()
	r := ExecTimeout(context.Background(), "sleep 30", 300*time.Millisecond)
	if r.OK || !strings.Contains(r.Output, "timed out after 300ms") {
		t.Errorf("killed at its limit: %+v", r)
	}
	if time.Since(start) > 10*time.Second {
		t.Error("it did not wait for the command")
	}
}
