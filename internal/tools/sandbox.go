package tools

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// Sandbox limits what commands run by an unattended task can do, using
// macOS's sandbox-exec. A task's tests run code a model wrote, so without
// it they could do anything the user can.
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
	if _, err := exec.LookPath("sandbox-exec"); err != nil {
		return false
	}
	return !insideSandbox()
}

var nested struct {
	once sync.Once
	yes  bool
}

// insideSandbox reports whether this process already runs inside a
// restrictive sandbox, where macOS refuses to apply another one
// ("sandbox_apply: Operation not permitted"). That happens when a task's
// checks run MachineFriends' own tests: those commands are already confined
// by the task's sandbox, so they run without a second one instead of failing.
// Any other failure of the probe is not treated as nested, so a broken
// sandbox-exec still makes commands fail rather than run unconfined.
func insideSandbox() bool {
	nested.once.Do(func() {
		out, err := exec.Command("sandbox-exec", "-p", "(version 1)(allow default)", "/usr/bin/true").CombinedOutput()
		nested.yes = err != nil && strings.Contains(string(out), "Operation not permitted")
	})
	return nested.yes
}

// WithWritable returns a copy of the sandbox that may also write to extra;
// the sandbox itself is unchanged. Without a sandbox there is nothing to add.
func (s *Sandbox) WithWritable(extra ...string) *Sandbox {
	if s == nil {
		return nil
	}
	c := *s
	c.Writable = append(append([]string(nil), s.Writable...), extra...)
	return &c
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

// realPath is p as the sandbox sees it (/tmp is /private/tmp).
func realPath(p string) string {
	if abs, err := filepath.EvalSymlinks(p); err == nil {
		return abs
	}
	return filepath.Clean(p)
}

func sbQuote(p string) string {
	return fmt.Sprintf("%q", realPath(p))
}

// readableParents lists the folders between each DenyRead path and a
// Readable exception inside it: the DenyRead path itself and every folder
// below it down to the exception's parent. Node (realpath), pnpm and others
// stat every parent of the working folder, so a task's worktree under
// ~/.machinefriends/tasks/<id> is useless unless those folders can be
// stat'ed. Only metadata of these exact folders is allowed; listing them or
// reading anything in them stays denied.
func (s *Sandbox) readableParents() []string {
	var out []string
	seen := map[string]bool{}
	for _, r := range s.Readable {
		r = realPath(r)
		for _, d := range s.DenyRead {
			d = realPath(d)
			rel, err := filepath.Rel(d, r)
			if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
				continue
			}
			for p := filepath.Dir(r); ; p = filepath.Dir(p) {
				if !seen[p] {
					seen[p] = true
					out = append(out, p)
				}
				if p == d || p == filepath.Dir(p) {
					break
				}
			}
		}
	}
	return out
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
		if parents := s.readableParents(); len(parents) > 0 {
			b.WriteString("(allow file-read-metadata")
			for _, p := range parents {
				b.WriteString(" (literal " + fmt.Sprintf("%q", p) + ")")
			}
			b.WriteString(")\n")
		}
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
