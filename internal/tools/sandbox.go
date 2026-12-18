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
// With a sandbox, commands may write only to the listed folders, can read
// in the home folder only what is listed (the worktree, toolchains) and
// never the listed secrets, have no network except to this machine unless
// allowed, can't reach the listed ports (Ollama's: its API can download and
// upload models, a way out of "no network"), and get only a short list of
// environment variables.
type Sandbox struct {
	Writable  []string // folders commands may write to (and read)
	DenyWrite []string // never writable, even inside Writable (a repository's .git)
	DenyRead  []string // folders (or files) commands may not read...
	Readable  []string // ...except these inside them (the worktree, toolchains)
	Secret    []string // never readable, even inside Readable or Writable
	Network   bool     // allow outgoing connections beyond localhost
	DenyPorts []int    // ports commands may not connect to, on any host
	PassEnv   []string // environment variables passed on top of the default list
	Env       []string // variables set for commands ("K=V"), e.g. the task's own caches
}

// Current is the sandbox for commands run by this process; nil runs them
// unconfined (the person's own REPL work, tests without sandbox-exec).
var Current *Sandbox

// Whether commands can be sandboxed here (SandboxState).
const (
	SandboxOK      = "ok"
	SandboxNested  = "nested"  // already inside a sandbox, which confines them
	SandboxMissing = "missing" // no sandbox-exec: they would run unconfined
)

// SandboxState says whether sandbox-exec can be used here.
func SandboxState() string {
	if runtime.GOOS != "darwin" {
		return SandboxMissing
	}
	if _, err := exec.LookPath("sandbox-exec"); err != nil {
		return SandboxMissing
	}
	if insideSandbox() {
		return SandboxNested
	}
	return SandboxOK
}

// SandboxAvailable reports whether sandbox-exec can be used here.
func SandboxAvailable() bool { return SandboxState() == SandboxOK }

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

// TaskSandbox is the sandbox for a task working in worktree, with cache as
// its own build-cache folder.
//
// Writes: the worktree, cache and temporary folders. Not the person's own
// caches (~/Library/Caches, ~/go/pkg/mod): their builds use them later,
// outside any sandbox, so a task could plant altered build outputs or module
// sources there. Go builds in cache instead, taking modules from the shared
// module cache read-only (a file:// GOPROXY), so an offline go test works.
//
// Reads: nothing in the home folder (or MF_HOME) except the worktree, cache
// and toolchains installed there (~/go, ~/.cargo, ~/.nvm..., the
// toolchain variables' folders, bin folders on PATH); the caller adds the
// repository and the project's extra folders. Keys and credentials stay
// unreadable even inside those.
//
// The worktree's git metadata (the project's .git/worktrees/<name>) is not
// writable: it says where the repository's config is, and the worker's own
// git trusts it (see Worktree).
func TaskSandbox(worktree, cache, mfHome string, network bool) *Sandbox {
	home, _ := os.UserHomeDir()
	tmp := os.TempDir()
	var secret []string
	for _, p := range []string{".ssh", ".aws", ".gnupg", ".config/gh", ".docker", ".kube", ".netrc", ".git-credentials",
		".npmrc", ".pypirc", ".cargo/credentials", ".cargo/credentials.toml", "Library/Keychains", "Library/Cookies",
		"Library/Mail", "Library/Messages", "Library/Safari",
		"Library/Application Support/Google", "Library/Application Support/Firefox", "Library/Application Support/BraveSoftware",
		"Library/Application Support/Microsoft Edge", "Library/Application Support/1Password"} {
		secret = append(secret, filepath.Join(home, p))
	}
	modcache := sharedModCache(home)
	readable := append([]string{worktree, cache, modcache}, toolchainDirs(home)...)
	return &Sandbox{
		Writable: []string{worktree, cache, "/private/tmp", "/private/var/folders", "/dev", tmp},
		DenyRead: []string{home, mfHome},
		Readable: readable,
		Secret:   secret,
		Network:  network,
		Env:      cacheEnv(cache, modcache, network),
	}
}

// sharedModCache is the person's Go module cache (go env GOMODCACHE).
func sharedModCache(home string) string {
	if m := os.Getenv("GOMODCACHE"); m != "" {
		return m
	}
	if gp := filepath.SplitList(os.Getenv("GOPATH")); len(gp) > 0 && gp[0] != "" {
		return filepath.Join(gp[0], "pkg", "mod")
	}
	return filepath.Join(home, "go", "pkg", "mod")
}

// cacheEnv points Go (and tools that follow XDG_CACHE_HOME) at the task's
// cache. Modules come from the shared module cache's downloads, read-only;
// with the network allowed, then from the usual proxy. Offline, private
// modules come from there too (no GOPRIVATE: direct fetches can't work), and
// go.sum still checks every module.
func cacheEnv(cache, modcache string, network bool) []string {
	proxy := "file://" + filepath.Join(modcache, "cache", "download")
	flags := strings.TrimSpace(os.Getenv("GOFLAGS") + " -modcacherw") // so the cache can be removed
	env := []string{
		"GOCACHE=" + filepath.Join(cache, "go-build"),
		"GOMODCACHE=" + filepath.Join(cache, "mod"),
		"GOFLAGS=" + flags,
		"XDG_CACHE_HOME=" + filepath.Join(cache, "xdg"),
	}
	if network {
		upstream := os.Getenv("GOPROXY")
		if upstream == "" {
			upstream = "https://proxy.golang.org,direct"
		}
		return append(env, "GOPROXY="+proxy+","+upstream)
	}
	nosum := os.Getenv("GONOSUMDB")
	if nosum == "" {
		nosum = os.Getenv("GOPRIVATE")
	}
	return append(env, "GOPROXY="+proxy+",off", "GOPRIVATE=", "GONOPROXY=", "GONOSUMDB="+nosum)
}

// toolchainDirs are folders in home that hold compilers and package
// managers' own files: commands need to read them to build anything.
func toolchainDirs(home string) []string {
	var dirs []string
	for _, p := range []string{"go", "sdk", ".cargo", ".rustup", ".nvm", ".volta", ".bun", ".deno", ".pyenv", ".rbenv",
		".asdf", ".sdkman", ".local/bin", ".local/share/mise", ".local/share/pnpm", "Library/pnpm"} {
		dirs = append(dirs, filepath.Join(home, p))
	}
	for _, k := range []string{"GOROOT", "GOMODCACHE", "JAVA_HOME", "PNPM_HOME", "NVM_DIR", "VOLTA_HOME", "CARGO_HOME",
		"RUSTUP_HOME", "BUN_INSTALL", "PYENV_ROOT"} {
		if v := os.Getenv(k); v != "" {
			dirs = append(dirs, v)
		}
	}
	dirs = append(dirs, filepath.SplitList(os.Getenv("GOPATH"))...)
	for _, p := range filepath.SplitList(os.Getenv("PATH")) {
		if b := filepath.Base(p); b == "bin" || b == "sbin" {
			dirs = append(dirs, p)
		}
	}
	var out []string
	for _, d := range dirs {
		d = filepath.Clean(d)
		// Only absolute folders below home; home itself or ~/Library would
		// open up everything.
		if rel, err := filepath.Rel(home, d); err == nil && filepath.IsAbs(d) && rel != "." && rel != "Library" &&
			!strings.HasPrefix(rel, "..") {
			out = append(out, d)
		}
	}
	return out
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
	for _, r := range s.readable() {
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

// readable are the exceptions to DenyRead: Readable, and the Writable
// folders inside a DenyRead one (what a command may write it may read). A
// Writable folder holding a DenyRead one, such as /private/var/folders,
// doesn't open it up.
func (s *Sandbox) readable() []string {
	out := append([]string(nil), s.Readable...)
	for _, w := range s.Writable {
		for _, d := range s.DenyRead {
			if within(realPath(d), realPath(w)) {
				out = append(out, w)
				break
			}
		}
	}
	return out
}

// within reports whether p is dir or inside it.
func within(dir, p string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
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
	for _, d := range s.DenyWrite {
		b.WriteString("(deny file-write* (subpath " + sbQuote(d) + "))\n")
	}
	if len(s.DenyRead) > 0 {
		b.WriteString("(deny file-read* (require-all (require-any")
		for _, d := range s.DenyRead {
			b.WriteString(" (subpath " + sbQuote(d) + ")")
		}
		b.WriteString(")")
		for _, r := range s.readable() {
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
	if len(s.Secret) > 0 {
		b.WriteString("(deny file-read* (require-any")
		for _, d := range s.Secret {
			b.WriteString(" (subpath " + sbQuote(d) + ")")
		}
		b.WriteString("))\n")
	}
	// Written as deny, allow, deny: a (require-not ...) rule here would make
	// macOS ignore the port rules after it.
	if !s.Network {
		b.WriteString("(deny network-outbound (remote ip \"*:*\"))\n")
		b.WriteString("(allow network-outbound (remote ip \"localhost:*\"))\n")
		b.WriteString("(deny network-outbound (remote unix-socket))\n") // Docker, SSH agents and other local services
	}
	for _, port := range s.DenyPorts {
		if port > 0 && port < 65536 {
			fmt.Fprintf(&b, "(deny network-outbound (remote ip \"*:%d\"))\n", port)
		}
	}
	return b.String()
}

// envAllowed are the environment variables sandboxed commands get: what
// shells, compilers and test runners need, not the worker's tokens and keys.
var envAllowed = []string{"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TMPDIR", "TERM", "LANG", "TZ",
	"GOPATH", "GOROOT", "GOFLAGS", "GOCACHE", "GOMODCACHE", "GOPROXY", "GOPRIVATE", "GONOSUMDB", "GONOPROXY",
	"GOSUMDB", "GOTOOLCHAIN", "GOEXPERIMENT", "GOTMPDIR", "CGO_ENABLED",
	"JAVA_HOME", "PNPM_HOME", "NVM_DIR", "VOLTA_HOME", "CARGO_HOME", "RUSTUP_HOME", "BUN_INSTALL", "PYENV_ROOT",
	"DEVELOPER_DIR", "SDKROOT", "HOMEBREW_PREFIX", "CI",
	"MF_SOURCE", "MF_PRIORITY"}

// env is the environment for a command in the sandbox: the allowed
// variables (and LC_*) from env, plus PassEnv, with Env set on top.
func (s *Sandbox) env(env []string) []string {
	if s == nil {
		return env
	}
	keep := map[string]bool{}
	for _, k := range append(append([]string(nil), envAllowed...), s.PassEnv...) {
		keep[k] = true
	}
	set := map[string]bool{}
	for _, e := range s.Env {
		k, _, _ := strings.Cut(e, "=")
		set[k] = true
	}
	var out []string
	for _, e := range env {
		k, _, _ := strings.Cut(e, "=")
		if (keep[k] || strings.HasPrefix(k, "LC_")) && !set[k] {
			out = append(out, e)
		}
	}
	return append(out, s.Env...)
}

// errNoSandbox: a sandbox was asked for and can't be had.
var errNoSandbox = fmt.Errorf("the sandbox is on but sandbox-exec can't be used here; not running the command unconfined")

// wrap returns argv run inside the sandbox, or argv itself without one (or
// inside another sandbox, which already confines it). A sandbox that can't
// be applied is an error, never a reason to run unconfined.
func (s *Sandbox) wrap(argv []string) ([]string, error) {
	if s == nil {
		return argv, nil
	}
	switch SandboxState() {
	case SandboxNested:
		return argv, nil
	case SandboxMissing:
		return nil, errNoSandbox
	}
	return append([]string{"sandbox-exec", "-p", s.Profile()}, argv...), nil
}
