package worker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/testkit"
)

// spend writes one cloud call to the ledger, paid from allowance ("" for
// the daily budget).
func spend(t *testing.T, cost float64, allowance string) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(config.Home(), "spend.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b, _ := json.Marshal(map[string]any{"time": time.Now(), "model": "m", "cost": cost, "allowance": allowance})
	f.Write(append(b, '\n'))
}

func TestATaskWithAnAllowanceUsesTheCloudNow(t *testing.T) {
	cfg := testkit.Home(t)
	cfg.Models = []config.ModelSpec{testkit.Spec("small", 2, false), testkit.Spec("cloud-small", 2, true)}
	busy := MachineState{Busy: true, Reasons: []string{"on battery"}}
	plain := &queue.Task{Kind: queue.KindAgent, Created: time.Now()}
	rush := &queue.Task{Kind: queue.KindAgent, Project: t.TempDir(), Prompt: "x", CloudOKUSD: 5}
	if err := queue.Add(rush); err != nil {
		t.Fatal(err)
	}
	spentAll := cfg.Bedrock.DailyBudgetUSD

	if s, _, note := chooseModel(plain, cfg, busy, 1, true, true, spentAll); s != nil || !strings.Contains(note, "today's budget") {
		t.Fatalf("ordinary work waits for the machine, and the budget is spent: %v %q", s, note)
	}
	if s, _, _ := chooseModel(rush, cfg, busy, 1, true, true, spentAll); s == nil || s.Name != "cloud-small" {
		t.Fatalf("with an allowance it goes to the cloud at once, whatever the day's spend: %v", s)
	}
	if s, _, _ := chooseModel(rush, cfg, MachineState{}, 1, false, true, 0); s == nil || s.Name != "cloud-small" {
		t.Error("nor does it wait for the local model to be free")
	}

	// The parts of a task share its allowance.
	part := &queue.Task{Kind: queue.KindAgent, Project: rush.Project, Prompt: "y", Parent: rush.ID}
	queue.Add(part)
	if id, usd := queue.AllowanceOf(part); id != rush.ID || usd != 5 || !queue.CloudAllowed(part, cfg) {
		t.Errorf("a part uses the task's allowance: %s %v", id, usd)
	}

	// Once the allowance is spent it is ordinary local work again.
	spend(t, 4.9, rush.ID)
	if s, _, note := chooseModel(part, cfg, busy, 1, true, true, 0); s != nil || !strings.Contains(note, "$5.00 allowance") {
		t.Errorf("allowance spent: %v %q", s, note)
	}

	// The daily budget doesn't count it: other work still has the day's money.
	spend(t, 0.5, "")
	if s, _, _ := chooseModel(plain, cfg, busy, cfg.Overflow.QueueDepth, true, true, 0.5); s == nil {
		t.Error("ordinary work still overflows on the day's budget")
	}

	// A task's own "local-only" wins over an allowance.
	private := &queue.Task{Kind: queue.KindAgent, Cloud: "never", CloudOKUSD: 5}
	if queue.CloudAllowed(private, cfg) {
		t.Error("local-only stays local")
	}
}
