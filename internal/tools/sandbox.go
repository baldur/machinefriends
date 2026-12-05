package tools

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// Sandbox limits what commands run by an unattended task can do, using
// macOS's sandbox-exec (the same mechanism nightshift uses). A task's tests
// run code a model wrote, so without it they could do anything the user can.
//
// With a sandbox, commands may write only to the listed folders, can't read
// the listed private places (keys, credentials, browser data, other tasks),
// and have no network except to this machine unless allowed.
type Sandbox struct {
	Writable []string // folders commands may write to
	DenyRead []string // folders (or files) commands may not read
	Readable []string // exceptions inside DenyRead (e.g. the task's own worktree)
	Network  bool     // allow outgoing connections beyond localhost
}

// Current is the sandbox for commands run by this process; nil runs them
// unconfined (the person's own REPL work, tests without sandbox-exec).
var Current *Sandbox

// SandboxAvailable reports whether sandbox-exec can be used here.
func SandboxAvailable() bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	_, err := exec.LookPath("sandbox-exec")
	return err == nil
}

// TaskSandbox is the sandbox for a task working in worktree, whose git
// metadata lives in gitDir (the project's .git/worktrees/<name>).
func TaskSandbox(worktree, gitDir, mfHome string, network bool) *Sandbox {
	home, _ := os.UserHomeDir()
	tmp := os.TempDir()
	writable := []string{worktree, "/private/tmp", "/private/var/folders", "/dev",
		filepath.Join(home, "Library/Caches"), filepath.Join(home, "go/pkg/mod"), tmp}
	if gitDir != "" {
		writable = append(writable, gitDir)
	}
	deny := []string{mfHome}
	for _, p := range []string{".ssh", ".aws", ".gnupg", ".config/gh", ".docker", ".kube", ".netrc", ".git-credentials",
		".npmrc", ".pypirc", "Library/Keychains", "Library/Cookies", "Library/Mail", "Library/Messages", "Library/Safari",
		"Library/Application Support/Google", "Library/Application Support/Firefox", "Library/Application Support/BraveSoftware",
		"Library/Application Support/Microsoft Edge", "Library/Application Support/1Password"} {
		deny = append(deny, filepath.Join(home, p))
	}
	return &Sandbox{Writable: writable, DenyRead: deny, Readable: []string{worktree}, Network: network}
}

func sbQuote(p string) string {
	if abs, err := filepath.EvalSymlinks(p); err == nil {
		p = abs // the sandbox sees real paths (/tmp is /private/tmp)
	}
	return fmt.Sprintf("%q", p)
}

// Profile is the sandbox-exec profile.
func (s *Sandbox) Profile() string {
	var b strings.Builder
	b.WriteString("(version 1)\n(allow default)\n")
	b.WriteString("(deny file-write* (require-not (require-any")
	for _, w := range s.Writable {
		b.WriteString(" (subpath " + sbQuote(w) + ")")
	}
	b.WriteString(")))\n")
	if len(s.DenyRead) > 0 {
		b.WriteString("(deny file-read* (require-all (require-any")
		for _, d := range s.DenyRead {
			b.WriteString(" (subpath " + sbQuote(d) + ")")
		}
		b.WriteString(")")
		for _, r := range s.Readable {
			b.WriteString(" (require-not (subpath " + sbQuote(r) + "))")
		}
		b.WriteString("))\n")
	}
	if !s.Network {
		b.WriteString("(deny network-outbound (require-not (remote ip \"localhost:*\")))\n")
	}
	return b.String()
}

// wrap returns argv run inside the sandbox, or argv itself without one.
func (s *Sandbox) wrap(argv []string) []string {
	if s == nil || !SandboxAvailable() {
		return argv
	}
	return append([]string{"sandbox-exec", "-p", s.Profile()}, argv...)
}
