package agent

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/baldur/machinefriends/internal/llm"
	"github.com/baldur/machinefriends/internal/testkit"
)

// --- parsing ---

func TestParseActionsInOrder(t *testing.T) {
	resp := `Let me look.
<list path="."/>
<exec>
go build ./... && echo "ok"
</exec>
<read path='main.go'/>`
	actions, text := ParseActions(resp)
	if len(actions) != 3 {
		t.Fatalf("got %d actions, want 3: %+v", len(actions), actions)
	}
	kinds := []string{actions[0].Kind, actions[1].Kind, actions[2].Kind}
	if strings.Join(kinds, ",") != "list,exec,read" {
		t.Errorf("order = %v", kinds)
	}
	if actions[1].Cmd != `go build ./... && echo "ok"` {
		t.Errorf("cmd = %q", actions[1].Cmd)
	}
	if actions[2].Path != "main.go" {
		t.Errorf("path = %q", actions[2].Path)
	}
	if text != "Let me look." {
		t.Errorf("text = %q", text)
	}
}

func TestParseExecAttr(t *testing.T) {
	actions, _ := ParseActions(`<exec cmd="go test ./..."/>`)
	if len(actions) != 1 || actions[0].Cmd != "go test ./..." {
		t.Fatalf("got %+v", actions)
	}
}

func TestParseWriteThenDone(t *testing.T) {
	resp := "<write path=\"a.txt\">\nhello\n</write>\n<done>\nwrote a.txt\n</done>"
	actions, _ := ParseActions(resp)
	if len(actions) != 2 {
		t.Fatalf("got %d actions: %+v", len(actions), actions)
	}
	if actions[0].Content != "hello\n" {
		t.Errorf("content = %q", actions[0].Content)
	}
	if actions[1].Kind != "done" || actions[1].Content != "wrote a.txt" {
		t.Errorf("done = %+v", actions[1])
	}
}

// The agent must be able to write files that contain its own tool tags,
// e.g. agent.go with the system prompt.
func TestParseWriteContainingTags(t *testing.T) {
	content := "const p = `\n  <read path=\"FILE\"/>\n  <write path=\"FILE\">\n  content\n  </write>\n  <done>x</done>\n`\n"
	resp := "<write path=\"agent.go\">\n" + content + "</write>\n<done>\nok\n</done>"
	actions, _ := ParseActions(resp)
	if len(actions) != 2 {
		t.Fatalf("got %d actions: %+v", len(actions), actions)
	}
	if actions[0].Content != content {
		t.Errorf("content was cut:\n%q\nwant\n%q", actions[0].Content, content)
	}
	if actions[1].Content != "ok" {
		t.Errorf("done = %q", actions[1].Content)
	}
}

func TestParseInlineClose(t *testing.T) {
	actions, _ := ParseActions(`<write path="a.go">package a</write><write path="b.go">package b</write>`)
	if len(actions) != 2 || actions[0].Content != "package a\n" || actions[1].Content != "package b\n" {
		t.Fatalf("got %+v", actions)
	}
}

func TestParseUnterminatedWriteIsIgnored(t *testing.T) {
	actions, _ := ParseActions("<write path=\"a.go\">\npackage a\nfunc")
	if len(actions) != 0 {
		t.Fatalf("partial write should be ignored, got %+v", actions)
	}
}

func TestParseCodeFence(t *testing.T) {
	actions, _ := ParseActions("<write path=\"a.go\">\n```go\npackage a\n```\n</write>")
	if len(actions) != 1 || actions[0].Content != "package a\n" {
		t.Fatalf("got %+v", actions)
	}
}

func TestParseEdit(t *testing.T) {
	resp := "<edit path=\"main.go\">\n<old>\n\tx := 1\n</old>\n<new>\n\tx := 2\n</new>\n</edit>"
	actions, _ := ParseActions(resp)
	if len(actions) != 1 {
		t.Fatalf("got %+v", actions)
	}
	if actions[0].Old != "\tx := 1" || actions[0].New != "\tx := 2" {
		t.Errorf("old=%q new=%q", actions[0].Old, actions[0].New)
	}
}

func TestParseThinkIgnored(t *testing.T) {
	actions, _ := ParseActions(`<think>maybe <exec cmd="rm -rf x"/></think><list path="."/>`)
	if len(actions) != 1 || actions[0].Kind != "list" {
		t.Fatalf("got %+v", actions)
	}
}

func TestParseReadRange(t *testing.T) {
	actions, _ := ParseActions(`<read path="a.go" start="10" end="20"/><read path="b.go" end="5"/>`)
	if len(actions) != 2 {
		t.Fatalf("got %+v", actions)
	}
	if actions[0].Start != 10 || actions[0].End != 20 || actions[1].Start != 0 || actions[1].End != 5 {
		t.Errorf("got %+v", actions)
	}
}

func TestParseNum(t *testing.T) {
	for in, want := range map[string]int{"": 0, "123": 123, " 7 ": 7, "0": 0, "abc": 0, "12.5": 0, "-3": 0} {
		if got := parseNum(in); got != want {
			t.Errorf("parseNum(%q) = %d, want %d", in, got, want)
		}
	}
}

// --- agent ---

func TestSystemPromptHasEnvironmentAndAgentsMD(t *testing.T) {
	t.Chdir(t.TempDir())
	os.WriteFile("hello.go", []byte("package main\n"), 0644)
	os.WriteFile(AgentsFile, []byte("Always write tests first.\n"), 0644)
	p := buildSystemPrompt(false)
	for _, want := range []string{"Always write tests first.", "hello.go", "OS: ", "Directory: ", "<edit path="} {
		if !strings.Contains(p, want) {
			t.Errorf("system prompt missing %q", want)
		}
	}
	if native := buildSystemPrompt(true); strings.Contains(native, "<edit path=") {
		t.Error("native prompt should not describe tags")
	}
}

func TestReadBeforeChange(t *testing.T) {
	t.Chdir(t.TempDir())
	testkit.UseCapture(t)
	os.WriteFile("old.go", []byte("package main\n"), 0644)
	a := NewAgent("m", 8000)
	ctx := context.Background()

	if _, r := a.execute(ctx, Action{Kind: "write", Path: "new.txt", Content: "x\n"}); !r.OK {
		t.Errorf("creating a new file must be allowed: %+v", r)
	}
	if _, r := a.execute(ctx, Action{Kind: "edit", Path: "new.txt", Old: "x", New: "y"}); !r.OK {
		t.Errorf("editing a file the agent wrote must be allowed: %+v", r)
	}
	if _, r := a.execute(ctx, Action{Kind: "edit", Path: "old.go", Old: "main", New: "foo"}); r.OK || !strings.Contains(r.Output, "not read") {
		t.Errorf("editing an unread file must be refused: %+v", r)
	}
	a.execute(ctx, Action{Kind: "read", Path: "./old.go"})
	if _, r := a.execute(ctx, Action{Kind: "edit", Path: "old.go", Old: "main", New: "foo"}); !r.OK {
		t.Errorf("edit after read must work: %+v", r)
	}
}

func TestTrimContext(t *testing.T) {
	a := NewAgent("m", 4000)
	a.Messages = append(a.Messages, llm.Message{Role: "user", Content: "do the thing"})
	for i := 0; i < 10; i++ {
		a.Messages = append(a.Messages,
			llm.Message{Role: "assistant", Content: `<read path="big.go"/>`},
			llm.Message{Role: "user", Content: ToolResultPrefix + strings.Repeat("x", 3000)})
	}
	a.trimContext()
	if a.Messages[1].Content != "do the thing" {
		t.Error("user instruction must be kept")
	}
	last := a.Messages[len(a.Messages)-1].Content
	if strings.Contains(last, elidedMarker) {
		t.Error("latest tool result must be kept")
	}
	if !strings.Contains(a.Messages[3].Content, elidedMarker) {
		t.Error("old tool results should be elided")
	}
	if strings.Contains(a.Messages[2].Content, "<read") {
		t.Error("elided replies must not contain tool tags")
	}
}

func TestActionFromCall(t *testing.T) {
	var tc llm.ToolCall
	tc.Function.Name = "read"
	tc.Function.Arguments = map[string]any{"path": "a.go", "start": float64(3), "end": "9"}
	if a := actionFromCall(tc); a.Kind != "read" || a.Path != "a.go" || a.Start != 3 || a.End != 9 {
		t.Errorf("got %+v", a)
	}
	tc.Function.Name = "exec"
	tc.Function.Arguments = map[string]any{"command": "go test ./..."}
	if a := actionFromCall(tc); a.Cmd != "go test ./..." {
		t.Errorf("got %+v", a)
	}
}

func TestRunTagModeEndToEnd(t *testing.T) {
	t.Chdir(t.TempDir())
	testkit.UseCapture(t)
	f := testkit.StartFake(t, "fake",
		llm.Message{Role: "assistant", Content: "<list path=\".\"/>"},
		llm.Message{Role: "assistant", Content: "<write path=\"hi.txt\">\nhello\n</write>\n<done>\nwrote hi.txt\n</done>"},
	)
	a := NewAgent("fake", 8000)
	if err := a.Run(context.Background(), "make hi.txt"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile("hi.txt"); string(b) != "hello\n" {
		t.Errorf("hi.txt = %q", b)
	}
	if len(f.Requests) != 2 {
		t.Errorf("expected 2 model calls, got %d", len(f.Requests))
	}
}

func TestRunNativeModeEndToEnd(t *testing.T) {
	t.Chdir(t.TempDir())
	testkit.UseCapture(t)
	call := func(name string, args map[string]any) llm.ToolCall {
		var tc llm.ToolCall
		tc.Function.Name, tc.Function.Arguments = name, args
		return tc
	}
	f := testkit.StartFake(t, "fake",
		llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{call("write", map[string]any{"path": "n.txt", "content": "native"})}},
		llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{call("done", map[string]any{"summary": "made n.txt"})}},
	)
	a := NewAgent("fake", 8000)
	a.Native = true
	if err := a.Run(context.Background(), "make n.txt"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile("n.txt"); string(b) != "native\n" {
		t.Errorf("n.txt = %q", b)
	}
	if _, ok := f.Requests[0]["tools"]; !ok {
		t.Error("native mode must send tools")
	}
	msgs := f.Requests[1]["messages"].([]any)
	last := msgs[len(msgs)-1].(map[string]any)
	if last["role"] != "tool" || last["tool_name"] != "write" {
		t.Errorf("tool result should be a tool message, got %v", last)
	}
}

func TestParseMistralToolCallsMarker(t *testing.T) {
	actions, text := ParseActions("Let me look.[TOOL_CALLS]list path=\".\"/> and [TOOL_CALLS]<read path=\"a.go\"/>")
	if len(actions) != 2 || actions[0].Kind != "list" || actions[1].Path != "a.go" {
		t.Fatalf("got %+v", actions)
	}
	if strings.Contains(text, "TOOL_CALLS") {
		t.Errorf("marker should not show in the text: %q", text)
	}
}
