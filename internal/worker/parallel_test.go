package worker

import (
	"strings"
	"testing"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/testkit"
)

func TestLocalSlots(t *testing.T) {
	cfg := testkit.Home(t)
	model := &queue.Task{Kind: queue.KindData}
	cmd := &queue.Task{Kind: queue.KindCommand}
	running := func(rts ...*RunningTask) localUse {
		var u localUse
		for _, rt := range rts {
			u.addRunning(rt)
		}
		return u
	}
	onModel := &RunningTask{spec: config.ModelSpec{Name: "local-big", Model: "big"}}
	aCommand := &RunningTask{spec: config.ModelSpec{Name: "command", Model: "command"}}
	aLightCommand := &RunningTask{spec: config.ModelSpec{Name: "command", Model: "command"}, light: true}

	cfg.Worker.LocalParallel = 1
	if running(onModel).free(cfg, model, false) {
		t.Error("one local slot: a second model task waits")
	}
	if !running(aLightCommand).free(cfg, model, false) {
		t.Error("a light command takes no slot")
	}
	if !running(onModel).free(cfg, cmd, true) {
		t.Error("a light command runs beside model work")
	}

	cfg.Worker.LocalParallel = 2
	if !running(onModel).free(cfg, model, false) {
		t.Error("two local slots: a second model task starts")
	}
	if running(onModel, onModel).free(cfg, model, false) {
		t.Error("but not a third")
	}
	if running(onModel).free(cfg, cmd, false) {
		t.Error("a command that may run its own model never starts beside model work (models are unloaded before it)")
	}
	if running(aCommand).free(cfg, model, false) || running(aCommand).free(cfg, cmd, false) {
		t.Error("and nothing local starts beside it")
	}
	if !running(aCommand).free(cfg, cmd, true) {
		t.Error("except a light command")
	}
}

// With two local slots, a chore's tick (not light) that comes due while a
// model task runs waits, and the running task's model stays loaded.
func TestACommandNeverUnloadsARunningTasksModel(t *testing.T) {
	cfg := testkit.Home(t)
	cfg.Worker.LocalParallel = 2
	freeMachine(t, "17179869184", "1000")
	w := newWorker()
	w.Running["running"] = &RunningTask{pid: 1, spec: config.ModelSpec{Name: "local-big", Model: "big"}}
	w.Used["big"] = true
	tick := &queue.Task{Kind: queue.KindCommand, Title: "chore tick", Project: t.TempDir(), Source: "standing:chore",
		Command: []string{"true"}, Cloud: "never"}
	if err := queue.Add(tick); err != nil {
		t.Fatal(err)
	}
	if n := w.schedule(cfg, MachineState{}); n != 0 {
		t.Fatalf("the tick waits, started %d", n)
	}
	if !w.Used["big"] {
		t.Error("the running task's model was unloaded")
	}
	got, _ := queue.Read(tick.ID)
	if got.Status != queue.StatusQueued || !strings.Contains(got.Note, "running local task") {
		t.Errorf("it says why: %s %q", got.Status, got.Note)
	}
}

func TestASpecsThinkingGoesToItsAgent(t *testing.T) {
	if a := agentFor(config.ModelSpec{Name: "quick", Model: "m", Think: "off"}, 5); a.Think != "off" {
		t.Errorf("think = %q", a.Think)
	}
}

// A role's think (config or --set) sets the thinking for that role, wins
// over the model entry's own, and is never sent to Ollama as an option.
func TestARolesThinkSetting(t *testing.T) {
	spec := config.ModelSpec{Name: "quick", Model: "m", Think: "off", Options: map[string]any{"num_predict": 100}}
	if a := roleAgent(spec, map[string]any{"temperature": 0.1}, 1); a.Think != "off" {
		t.Errorf("the model's own: %q", a.Think)
	}
	for v, want := range map[any]string{"low": "low", false: "off", true: "on", "default": ""} {
		a := roleAgent(spec, map[string]any{"think": v}, 1)
		if a.Think != want {
			t.Errorf("think %v: %q, want %q", v, a.Think, want)
		}
		if _, sent := a.Options["think"]; sent {
			t.Errorf("think %v sent as an Ollama option", v)
		}
	}
}
