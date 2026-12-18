package tools

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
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
	s := TaskSandbox("/x/tasks/1/worktree", "/x/tasks/1/cache", "/x", false)
	p := s.Profile()
	for _, want := range []string{home + "/.ssh", home + "/.aws", "/x/tasks/1/worktree"} {
		if !strings.Contains(p, want) {
			t.Errorf("profile should mention %s", want)
		}
	}
	if strings.Contains(p, "worktrees") {
		t.Error("no git metadata folder is writable: it tells the worker's git where the repository's config is")
	}
}

// Node and pnpm stat every parent of the working folder, and a task's
// worktree sits inside MF_HOME, which the sandbox hides. The folders on the
// way down can be stat'ed; they still can't be listed, and their files can't
// be read.
func TestATaskCanStatTheFoldersAboveItsWorktree(t *testing.T) {
	if !SandboxAvailable() {
		t.Skip("sandbox-exec is macOS only")
	}
	mfHome := t.TempDir()
	task := filepath.Join(mfHome, "tasks", "1")
	wt := filepath.Join(task, "worktree")
	os.MkdirAll(wt, 0755)
	os.WriteFile(filepath.Join(mfHome, "config.json"), []byte(`{"secret":1}`), 0644)
	os.WriteFile(filepath.Join(task, "task.json"), []byte(`{"secret":2}`), 0644)
	Current = TaskSandbox(wt, filepath.Join(task, "cache"), mfHome, false)
	defer func() { Current = nil }()
	ctx := context.Background()
	for _, dir := range []string{mfHome, filepath.Join(mfHome, "tasks"), task, wt} {
		if r := ExecArgv(ctx, []string{"stat", dir}); !r.OK {
			t.Errorf("stat %s should work: %s", dir, r.Output)
		}
	}
	if r := ExecArgv(ctx, []string{"sh", "-c", "cd " + wt + " && pwd -P && realpath ."}); !r.OK {
		t.Errorf("resolving the worktree's real path should work: %s", r.Output)
	}
	for _, dir := range []string{mfHome, filepath.Join(mfHome, "tasks"), task} {
		if r := ExecArgv(ctx, []string{"ls", dir}); r.OK {
			t.Errorf("listing %s must fail: %s", dir, r.Output)
		}
	}
	for _, f := range []string{filepath.Join(mfHome, "config.json"), filepath.Join(task, "task.json")} {
		if r := ExecArgv(ctx, []string{"cat", f}); r.OK || strings.Contains(r.Output, "secret") {
			t.Errorf("reading %s must fail: %s", f, r.Output)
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

// A task's commands can't reach the denied ports (Ollama's by default: its
// API can pull and push models, a way out of "no network"). Other ports on
// this machine, like a test's own server, still work.
func TestSandboxDeniesListedPorts(t *testing.T) {
	if !SandboxAvailable() {
		t.Skip("needs sandbox-exec (and not already inside a sandbox)")
	}
	denied := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ollama")) }))
	defer denied.Close()
	allowed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("test server")) }))
	defer allowed.Close()
	port, _ := strconv.Atoi(denied.URL[strings.LastIndex(denied.URL, ":")+1:])
	Current = &Sandbox{Writable: []string{t.TempDir(), "/dev"}, DenyPorts: []int{port}}
	defer func() { Current = nil }()
	ctx := context.Background()
	if r := ExecArgv(ctx, []string{"curl", "-s", "-m", "5", denied.URL}); r.OK || strings.Contains(r.Output, "ollama") {
		t.Errorf("a denied port must not be reachable: %s", r.Output)
	}
	if r := ExecArgv(ctx, []string{"curl", "-s", "-m", "5", allowed.URL}); !r.OK || !strings.Contains(r.Output, "test server") {
		t.Errorf("other ports on this machine stay reachable: %s", r.Output)
	}
	Current.Network = true
	if r := ExecArgv(ctx, []string{"curl", "-s", "-m", "5", denied.URL}); r.OK || strings.Contains(r.Output, "ollama") {
		t.Errorf("a denied port stays denied when the project allows the network: %s", r.Output)
	}
}

// Sandboxed commands get a short list of environment variables, not the
// worker's tokens and keys; a project can pass more by name. Unsandboxed
// commands (chores, the person's own) get everything.
func TestSandboxedCommandsGetAMinimalEnvironment(t *testing.T) {
	if !SandboxAvailable() {
		t.Skip("needs sandbox-exec (and not already inside a sandbox)")
	}
	t.Setenv("AWS_SECRET_ACCESS_KEY", "fake-secret")
	t.Setenv("MF_TEST_EXTRA", "extra")
	t.Setenv("MF_SOURCE", "standing:x")
	show := []string{"sh", "-c", `echo "[$AWS_SECRET_ACCESS_KEY][$MF_TEST_EXTRA][$MF_SOURCE][$HOME]"`}
	Current = &Sandbox{Writable: []string{t.TempDir(), "/dev"}}
	defer func() { Current = nil }()
	r := ExecArgv(context.Background(), show)
	if !r.OK || strings.Contains(r.Output, "fake-secret") || strings.Contains(r.Output, "extra") {
		t.Errorf("a secret must not reach a sandboxed command: %s", r.Output)
	}
	if !strings.Contains(r.Output, "[standing:x]") || strings.Contains(r.Output, "[]\n") {
		t.Errorf("the allowed variables (MF_SOURCE, HOME) are passed: %s", r.Output)
	}
	Current.PassEnv = []string{"MF_TEST_EXTRA"}
	if r := ExecArgv(context.Background(), show); !strings.Contains(r.Output, "[extra]") {
		t.Errorf("a project can pass a variable by name: %s", r.Output)
	}
	Current = nil
	if r := ExecArgv(context.Background(), show); !strings.Contains(r.Output, "fake-secret") {
		t.Errorf("unsandboxed commands get the whole environment: %s", r.Output)
	}
}

// With a sandbox asked for and no sandbox-exec, a command is refused, not
// run unconfined. Without a sandbox, it runs.
func TestAMissingSandboxRefusesCommands(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // no sandbox-exec anywhere
	if SandboxState() != SandboxMissing {
		t.Fatalf("without sandbox-exec the sandbox is missing, got %s", SandboxState())
	}
	marker := filepath.Join(t.TempDir(), "ran")
	Current = &Sandbox{Writable: []string{"/dev"}}
	defer func() { Current = nil }()
	if r := ExecArgv(context.Background(), []string{"/usr/bin/touch", marker}); r.OK || !strings.Contains(r.Output, "unconfined") {
		t.Errorf("the command must be refused: %+v", r)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the command ran without its sandbox")
	}
	Current = nil
	if r := ExecArgv(context.Background(), []string{"/usr/bin/touch", marker}); !r.OK {
		t.Errorf("with the sandbox off, commands run: %+v", r)
	}
}

// Without network, local services on Unix sockets (Docker, SSH agents)
// stay out of reach too.
func TestSandboxWithoutNetworkBlocksUnixSockets(t *testing.T) {
	if !SandboxAvailable() {
		t.Skip("needs sandbox-exec (and not already inside a sandbox)")
	}
	dir, _ := os.MkdirTemp("/tmp", "mfsock") // socket paths must be short
	defer os.RemoveAll(dir)
	l, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("docker")) })}
	go srv.Serve(l)
	defer srv.Close()
	argv := []string{"curl", "-s", "-m", "5", "--unix-socket", filepath.Join(dir, "s"), "http://x/"}
	Current = &Sandbox{Writable: []string{t.TempDir(), "/dev"}}
	defer func() { Current = nil }()
	if r := ExecArgv(context.Background(), argv); r.OK || strings.Contains(r.Output, "docker") {
		t.Errorf("a Unix socket must not be reachable without network: %s", r.Output)
	}
	Current.Network = true
	if r := ExecArgv(context.Background(), argv); !strings.Contains(r.Output, "docker") {
		t.Errorf("with network allowed, it is (as before): %s", r.Output)
	}
}

// In the home folder a task's commands read only the worktree, their cache,
// toolchains and what is added; keys stay unreadable even inside those.
func TestTaskSandboxReadsOnlyListedHomeFolders(t *testing.T) {
	if !SandboxAvailable() {
		t.Skip("sandbox-exec is macOS only")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, k := range []string{"GOPATH", "GOMODCACHE", "GOROOT", "CARGO_HOME"} {
		t.Setenv(k, "")
	}
	write := func(rel, data string) string {
		p := filepath.Join(home, rel)
		os.MkdirAll(filepath.Dir(p), 0755)
		os.WriteFile(p, []byte(data), 0644)
		return p
	}
	private := write("Documents/diary.txt", "s3cret diary")
	history := write(".zsh_history", "s3cret history")
	tool := write("go/bin/tool", "a tool")
	cred := write(".cargo/credentials.toml", "s3cret token")
	extra := write(".config/mytool/settings", "extra settings")
	wt := filepath.Join(t.TempDir(), "worktree")
	os.MkdirAll(wt, 0755)
	os.WriteFile(filepath.Join(wt, "main.go"), []byte("package main\n"), 0644)
	Current = TaskSandbox(wt, filepath.Join(t.TempDir(), "cache"), t.TempDir(), false)
	Current.Readable = append(Current.Readable, filepath.Dir(extra))
	defer func() { Current = nil }()
	ctx := context.Background()
	for _, f := range []string{private, history, cred} {
		if r := ExecArgv(ctx, []string{"cat", f}); r.OK || strings.Contains(r.Output, "s3cret") {
			t.Errorf("reading %s must fail: %s", f, r.Output)
		}
	}
	if r := ExecArgv(ctx, []string{"ls", home}); r.OK {
		t.Errorf("listing the home folder must fail: %s", r.Output)
	}
	for _, f := range []string{tool, extra, filepath.Join(wt, "main.go")} {
		if r := ExecArgv(ctx, []string{"cat", f}); !r.OK {
			t.Errorf("reading %s should work: %s", f, r.Output)
		}
	}
}

// A task builds with its own Go caches, taking modules offline from the
// shared module cache, and can't write to the person's own caches.
func TestTaskBuildsUseTheirOwnCaches(t *testing.T) {
	if !SandboxAvailable() {
		t.Skip("sandbox-exec is macOS only")
	}
	if testing.Short() {
		t.Skip("builds the standard library")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("needs go")
	}
	repo, _ := filepath.Abs("../..") // this module: its dependencies are in the shared module cache
	cache := filepath.Join(t.TempDir(), "cache")
	Current = TaskSandbox(repo, cache, t.TempDir(), false)
	defer func() { Current = nil }()
	ctx := context.Background()
	t.Chdir(repo)
	if r := ExecArgv(ctx, []string{"go", "list", "-m", "all"}); !r.OK || !strings.Contains(r.Output, "aws-sdk-go-v2") {
		t.Fatalf("modules should come from the shared cache, offline: %s", r.Output)
	}
	if r := ExecArgv(ctx, []string{"go", "build", "./internal/ui/"}); !r.OK {
		t.Fatalf("go build should work: %s", r.Output)
	}
	if _, err := os.Stat(filepath.Join(cache, "go-build")); err != nil {
		t.Error("the build should use the task's own cache")
	}
	home, _ := os.UserHomeDir()
	for _, dir := range []string{filepath.Join(home, "Library", "Caches"), sharedModCache(home)} {
		if _, err := os.Stat(dir); err != nil {
			continue
		}
		probe := filepath.Join(dir, "mf-sandbox-probe")
		if r := ExecArgv(ctx, []string{"touch", probe}); r.OK {
			os.Remove(probe)
			t.Errorf("writing to %s must fail", dir)
		}
	}
	if r := ExecArgv(ctx, []string{"ls", home}); r.OK {
		t.Error("listing the home folder must fail")
	}
}
