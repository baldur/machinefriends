package tools

import (
	"strings"
	"testing"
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
