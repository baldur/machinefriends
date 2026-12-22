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
	if al := queue.AllowanceOf(part, cfg); al.ID != rush.ID || al.USD != 5 || !queue.CloudAllowed(part, cfg) {
		t.Errorf("a part uses the task's allowance: %+v", al)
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

func TestAStandingOrdersAllowanceAndModel(t *testing.T) {
	cfg := testkit.Home(t)
	ergo := testkit.Spec("cloud-ergo", 4, true)
	ergo.Vision = true
	cfg.Models = []config.ModelSpec{testkit.Spec("small", 2, false), testkit.Spec("cloud-small", 2, true), ergo}
	cfg.Standing = []config.StandingOrder{{Name: "s3", Enabled: true, OKUSD: 50, Model: "cloud-ergo"}}
	busy := MachineState{Busy: true, Reasons: []string{inUse}}
	batch := &queue.Task{ID: "b1", Kind: queue.KindData, Source: "standing:s3", Project: t.TempDir(), Stage: queue.StageExecute}

	if al := queue.AllowanceOf(batch, cfg); al.ID != "standing:s3" || al.USD != 50 || al.Model != "cloud-ergo" {
		t.Fatalf("the order's tasks share its allowance: %+v", al)
	}
	if s, _, _ := chooseModel(batch, cfg, busy, 1, true, true, 99); s == nil || s.Name != "cloud-ergo" {
		t.Fatalf("the work is done on the order's model, now: %v", s)
	}
	understand := *batch
	understand.Stage = queue.StageUnderstand
	if s, _, _ := chooseModel(&understand, cfg, busy, 1, true, true, 0); s == nil || s.Name != "cloud-small" {
		t.Errorf("the other stages pick their models as usual: %v", s)
	}

	// A project that keeps its data local stays local, allowance or not.
	os.WriteFile(filepath.Join(batch.Project, ".machinefriends.json"), []byte(`{"cloud": "never"}`), 0644)
	if queue.CloudAllowed(batch, cfg) {
		t.Error("project cloud: never wins")
	}
	os.Remove(filepath.Join(batch.Project, ".machinefriends.json"))

	spend(t, 48, "standing:s3")
	if s, _, _ := chooseModel(batch, cfg, busy, 1, true, true, 0); s != nil {
		t.Errorf("allowance spent: waits for the Mac again, got %v", s)
	}
	cfg.Standing[0].OKUSD = 0
	if queue.AllowanceOf(batch, cfg).USD != 0 {
		t.Error("ok NAME 0 takes it back")
	}
}

func TestALightCommandRunsWhileYouUseTheMac(t *testing.T) {
	cfg := testkit.Home(t)
	cfg.Standing = []config.StandingOrder{{Name: "s3", Enabled: true}}
	tick := &queue.Task{Kind: queue.KindCommand, Source: "standing:s3", Command: []string{"true"}}
	inUseOnly := MachineState{Busy: true, Reasons: []string{inUse}}
	battery := MachineState{Busy: true, Reasons: []string{inUse, "on battery"}}
	if s, _, _ := chooseModel(tick, cfg, inUseOnly, 1, true, true, 0); s != nil {
		t.Error("a chore's command waits for you to step away")
	}
	cfg.Standing[0].Light = true
	if s, _, _ := chooseModel(tick, cfg, inUseOnly, 1, true, true, 0); s == nil {
		t.Error("unless it is light")
	}
	if s, _, _ := chooseModel(tick, cfg, battery, 1, true, true, 0); s != nil {
		t.Error("but not on battery")
	}
}
