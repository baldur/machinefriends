package agent

import (
	"context"
	"os"
	"testing"

	"github.com/baldur/machinefriends/internal/llm"
	"github.com/baldur/machinefriends/internal/testkit"
)

func TestDoneIsRefusedWhileReadingNewFiles(t *testing.T) {
	t.Chdir(t.TempDir())
	testkit.UseCapture(t)
	os.WriteFile("a.txt", []byte("x\n"), 0644)
	f := testkit.StartFake(t, "m",
		llm.Message{Role: "assistant", Content: "<read path=\"a.txt\"/>\n<done>\nall good\n</done>"},
		llm.Message{Role: "assistant", Content: "<read path=\"a.txt\"/>\n<done>\nchecked, all good\n</done>"},
	)
	a := NewAgent("m", 8000)
	if err := a.Run(context.Background(), "check a.txt"); err != nil {
		t.Fatal(err)
	}
	if len(f.RequestsFor("m")) != 2 || a.DoneSummary != "checked, all good" {
		t.Errorf("done with an unseen read must wait one turn; with a seen file it is accepted: %d calls, %q",
			len(f.RequestsFor("m")), a.DoneSummary)
	}
}
