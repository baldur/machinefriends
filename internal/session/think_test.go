package session

import (
	"context"
	"strings"
	"testing"

	"github.com/baldur/machinefriends/internal/agent"
	"github.com/baldur/machinefriends/internal/llm"
	"github.com/baldur/machinefriends/internal/testkit"
	"github.com/baldur/machinefriends/internal/ui"
)

func TestAReasoningModelsThinkingShowsButIsntKept(t *testing.T) {
	testkit.Home(t)
	t.Chdir(t.TempDir())
	c := testkit.UseCapture(t)
	f := testkit.StartFake(t, "thinker",
		llm.Message{Role: "assistant", Content: "No.", Thinking: "91 is 7 times 13."},
		llm.Message{Role: "assistant", Content: "Yes."},
		llm.Message{Role: "assistant", Content: "Maybe.", Thinking: "hidden thoughts"})
	a := agent.NewAgent("thinker", 8000)
	a.Mode = "chat"
	s := NewSession(a)

	s.Send(context.Background(), "is 91 prime?")
	shown := ui.StripANSI(c.Reply("main"))
	if !strings.Contains(shown, "thinking: 91 is 7 times 13.") || !strings.Contains(shown, "No.") ||
		strings.Index(shown, "thinking:") > strings.Index(shown, "No.") {
		t.Errorf("the thinking shows above the answer:\n%s", shown)
	}
	last := a.Messages[len(a.Messages)-1]
	if last.Content != "No." || last.Thinking != "" || s.Replies("main")[0] != "No." {
		t.Errorf("the conversation keeps the answer only: %+v", last)
	}
	if _, ok := f.RequestsFor("thinker")[0]["think"]; ok {
		t.Error("by default the model's own setting applies: think isn't sent")
	}

	agent.ApplySettings(a, []agent.Setting{{Key: "think", Value: "off"}})
	s.Send(context.Background(), "and 97?")
	reqs := f.RequestsFor("thinker")
	if v, ok := reqs[1]["think"]; !ok || v != false {
		t.Errorf("think=off asks it not to think: %v", reqs[1]["think"])
	}
	for _, m := range reqs[1]["messages"].([]any) {
		if _, ok := m.(map[string]any)["thinking"]; ok {
			t.Error("earlier thinking is never sent back")
		}
	}

	agent.ApplySettings(a, []agent.Setting{{Key: "think", Value: "hide"}})
	s.Send(context.Background(), "and 99?")
	if strings.Contains(c.Reply("main"), "hidden thoughts") {
		t.Error("think=hide thinks without showing it")
	}
	if !strings.Contains(agent.ParamLine(a), "think hide") {
		t.Error("the setting shows in the header")
	}
}

func TestThinkOnIsOnlySentToModelsThatCan(t *testing.T) {
	testkit.Home(t)
	testkit.UseCapture(t)
	f := testkit.StartFake(t, "plain")
	for _, model := range []string{"plain", "thinker-2"} {
		llm.Complete(context.Background(), llm.ChatRequest{Model: model, Messages: []llm.Message{{Role: "user", Content: "hi"}}, Think: "on"}, nil)
	}
	if _, ok := f.RequestsFor("plain")[0]["think"]; ok {
		t.Error("asking a model that can't think is an error in Ollama: not sent")
	}
	if v := f.RequestsFor("thinker-2")[0]["think"]; v != true {
		t.Errorf("a reasoning model is asked: %v", v)
	}
}
