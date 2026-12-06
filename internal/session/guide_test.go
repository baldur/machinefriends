package session

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/baldur/machinefriends/internal/agent"
	"github.com/baldur/machinefriends/internal/llm"
	"github.com/baldur/machinefriends/internal/testkit"
)

func lastMessage(req map[string]any) string {
	msgs := req["messages"].([]any)
	return msgs[len(msgs)-1].(map[string]any)["content"].(string)
}

func TestGuideReadsFilesButNeverWrites(t *testing.T) {
	t.Chdir(t.TempDir())
	os.WriteFile("notes.txt", []byte("the plan is to use local-big\n"), 0644)
	prev := GuideInfo
	GuideInfo = func() string { return "REFERENCE-MARKER" }
	t.Cleanup(func() { GuideInfo = prev })
	c := testkit.UseCapture(t)
	f := testkit.StartFake(t, "fake",
		llm.Message{Role: "assistant", Content: "<read path=\"notes.txt\"/>\n<write path=\"x.txt\">\nhi\n</write>"},
		llm.Message{Role: "assistant", Content: "<read path=\"mf:worklist.md\"/>"},
		llm.Message{Role: "assistant", Content: "Your notes say local-big."},
	)
	a := agent.NewAgent("fake", 8000)
	a.Mode = "guide"
	sess := NewSession(a)
	if err := sess.Send(context.Background(), "what does my plan say?"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("x.txt"); err == nil {
		t.Error("guide mode must not write files")
	}
	reqs := f.RequestsFor("fake")
	if len(reqs) != 3 {
		t.Fatalf("want 3 model calls (read, doc, answer), got %d", len(reqs))
	}
	system := reqs[0]["messages"].([]any)[0].(map[string]any)["content"].(string)
	if !strings.Contains(system, "built-in guide of MachineFriends") || !strings.Contains(system, "REFERENCE-MARKER") {
		t.Errorf("system prompt should carry the guide preface and reference:\n%s", system)
	}
	if got := lastMessage(reqs[1]); !strings.Contains(got, "the plan is to use local-big") || !strings.Contains(got, "can only read") {
		t.Errorf("second call should get the file and a refusal for write:\n%s", got)
	}
	if got := lastMessage(reqs[2]); !strings.Contains(got, "# The worker and the worklist") {
		t.Errorf("mf: paths should read MachineFriends' docs:\n%.200s", got)
	}
	out := c.Reply("main")
	if !strings.Contains(out, "· read notes.txt") || !strings.Contains(out, "Your notes say local-big.") {
		t.Errorf("the column should show what was read and the answer:\n%s", out)
	}
	data, _ := json.Marshal(sess.Slots[0].Messages)
	if strings.Count(string(data), `"role":"assistant"`) != 3 {
		t.Errorf("the guide's history should hold its three replies: %s", data)
	}
}

func TestGuideMustAnswerAfterTooManyRounds(t *testing.T) {
	t.Chdir(t.TempDir())
	testkit.UseCapture(t)
	var replies []llm.Message
	for i := 0; i < guideRounds+2; i++ {
		replies = append(replies, llm.Message{Role: "assistant", Content: "<list path=\".\"/>"})
	}
	replies = append(replies, llm.Message{Role: "assistant", Content: "done looking"})
	f := testkit.StartFake(t, "fake", replies...)
	a := agent.NewAgent("fake", 8000)
	a.Mode = "guide"
	if err := NewSession(a).Send(context.Background(), "look around"); err != nil {
		t.Fatal(err)
	}
	reqs := f.RequestsFor("fake")
	if !strings.Contains(lastMessage(reqs[guideRounds]), "answer now") {
		t.Errorf("after %d rounds the guide should be told to answer", guideRounds)
	}
}
