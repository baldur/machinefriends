package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The file tools run in the worker, outside the sandbox, and a task's code
// can make symlinks in its worktree. None may lead the tools out of the
// working directory, or into its .git.
func TestFileToolsDontFollowSymlinksOut(t *testing.T) {
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "secret"), []byte("s3cret token\n"), 0644)
	wt := t.TempDir()
	t.Chdir(wt)
	os.MkdirAll(".git", 0755)
	os.WriteFile(".git/config", []byte("[core]\n\ts3cret = 1\n"), 0644)
	os.Symlink(filepath.Join(outside, "secret"), "file-link")
	os.Symlink(outside, "dir-link")
	os.Symlink(".git", "git-link")
	os.Symlink(".git/config", "gitconfig-link")

	for _, p := range []string{"file-link", "dir-link/secret", "git-link/config", "gitconfig-link"} {
		if r := Read(p, 0, 0); r.OK || strings.Contains(r.Output, "s3cret") {
			t.Errorf("read %s must be refused: %s", p, r.Output)
		}
		if r := Edit(p, "s3cret", "changed"); r.OK {
			t.Errorf("edit %s must be refused: %s", p, r.Output)
		}
		if r := Write(p, "overwritten\n"); r.OK {
			t.Errorf("write %s must be refused: %s", p, r.Output)
		}
	}
	if r := Write("dir-link/new", "planted\n"); r.OK {
		t.Errorf("writing a new file through a symlinked folder must be refused: %s", r.Output)
	}
	if _, err := os.Stat(filepath.Join(outside, "new")); err == nil {
		t.Error("a file was written outside the working directory")
	}
	if data, _ := os.ReadFile(filepath.Join(outside, "secret")); string(data) != "s3cret token\n" {
		t.Error("the file outside was changed")
	}
	if data, _ := os.ReadFile(".git/config"); !strings.Contains(string(data), "s3cret") {
		t.Error(".git/config was changed")
	}
	for _, p := range []string{"dir-link", "git-link"} {
		if r := List(p); r.OK || strings.Contains(r.Output, "secret") || strings.Contains(r.Output, "config") {
			t.Errorf("list %s must be refused: %s", p, r.Output)
		}
		if r := Search("s3cret", p); r.OK && strings.Contains(r.Output, "s3cret") {
			t.Errorf("search %s must be refused: %s", p, r.Output)
		}
	}
	if r := Search("s3cret", "."); strings.Contains(r.Output, "s3cret") {
		t.Errorf("searching the working directory must not follow symlinks: %s", r.Output)
	}
}

// Symlinks between ordinary files inside the working directory still work.
func TestFileToolsFollowSymlinksInside(t *testing.T) {
	t.Chdir(t.TempDir())
	os.MkdirAll("docs", 0755)
	os.WriteFile("docs/real.md", []byte("hello\n"), 0644)
	os.Symlink("docs/real.md", "README.md")
	os.Symlink("docs", "d")
	if r := Read("README.md", 0, 0); !r.OK || r.Output != "hello\n" {
		t.Errorf("read through a symlink inside: %+v", r)
	}
	if r := Edit("README.md", "hello", "hi"); !r.OK {
		t.Errorf("edit through a symlink inside: %+v", r)
	}
	if r := Write("d/new.md", "new\n"); !r.OK {
		t.Errorf("write through a symlinked folder inside: %+v", r)
	}
	if data, _ := os.ReadFile("docs/real.md"); string(data) != "hi\n" {
		t.Errorf("the real file has the edit: %q", data)
	}
	if r := List("d"); !r.OK || !strings.Contains(r.Output, "new.md") {
		t.Errorf("list a symlinked folder inside: %+v", r)
	}
}
