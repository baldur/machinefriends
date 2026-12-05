package session

import (
	"context"
	"os"
	"testing"

	"github.com/baldur/machinefriends/internal/agent"
	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/llm"
	"github.com/baldur/machinefriends/internal/testkit"
)

func TestRunTagModeEndToEnd(t *testing.T) {
	t.Chdir(t.TempDir())
	testkit.UseCapture(t)
	f := testkit.StartFake(t, "fake",
		llm.Message{Role: "assistant", Content: "<list path=\".\"/>"},
		llm.Message{Role: "assistant", Content: "<write path=\"hi.txt\">\nhello\n</write>\n<done>\nwrote hi.txt\n</done>"},
	)
	sess := NewSession(agent.NewAgent("fake", 8000))
	if err := sess.Send(context.Background(), "make hi.txt"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile("hi.txt"); string(b) != "hello\n" {
		t.Errorf("hi.txt = %q", b)
	}
	if len(f.Requests) != 2 {
		t.Errorf("expected 2 model calls, got %d", len(f.Requests))
	}
	if _, err := os.Stat(config.SessionPath); err != nil {
		t.Error("session should be saved")
	}
}
