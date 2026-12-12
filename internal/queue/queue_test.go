package queue

import (
	"encoding/json"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/baldur/machinefriends/internal/testkit"
)

func TestQueueLockingUnderConcurrency(t *testing.T) {
	testkit.Home(t)
	task := &Task{Prompt: "count", Project: "/tmp"}
	if err := Add(task); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 25; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			Update(task.ID, func(t *Task) error { t.Priority++; return nil })
		}()
	}
	wg.Wait()
	got, _ := Read(task.ID)
	if got.Priority != 25 {
		t.Errorf("lost updates: priority %d, want 25", got.Priority)
	}
	if found, err := Find(task.ID[len(task.ID)-4:]); err != nil || found.ID != task.ID {
		t.Errorf("findTask by suffix: %v", err)
	}
	if got.Title != "count" || got.Kind != KindAgent || got.Status != StatusQueued {
		t.Errorf("defaults: %+v", got)
	}
}

func TestCloudAllowed(t *testing.T) {
	cfg := testkit.Home(t)
	dir := t.TempDir()
	task := &Task{Project: dir, Kind: KindAgent}
	if !CloudAllowed(task, cfg) {
		t.Error("default config allows the cloud")
	}
	os.WriteFile(dir+"/.machinefriends.json", []byte(`{"cloud":"never"}`), 0644)
	if CloudAllowed(task, cfg) {
		t.Error("the project can keep its tasks local")
	}
	task.Cloud = "allow"
	if !CloudAllowed(task, cfg) {
		t.Error("the task's own setting wins")
	}
	if CloudAllowed(&Task{Kind: KindCommand, Cloud: "allow"}, cfg) {
		t.Error("command tasks always run locally")
	}
}

func TestProjectTimeLimits(t *testing.T) {
	var pc ProjectConfig
	if pc.CheckTimeout() != 2*time.Minute || pc.SetupTimeout() != 10*time.Minute {
		t.Errorf("defaults: check %s, setup %s", pc.CheckTimeout(), pc.SetupTimeout())
	}
	json.Unmarshal([]byte(`{"check_minutes": 8, "setup_minutes": 0.5}`), &pc)
	if pc.CheckTimeout() != 8*time.Minute || pc.SetupTimeout() != 30*time.Second {
		t.Errorf("from .machinefriends.json: check %s, setup %s", pc.CheckTimeout(), pc.SetupTimeout())
	}
}

func TestSetupWritablePaths(t *testing.T) {
	home, _ := os.UserHomeDir()
	got, err := ProjectConfig{SetupWritable: []string{"~/Library/pnpm", "/opt/cache/"}}.SetupWritablePaths()
	if err != nil || len(got) != 2 || got[0] != home+"/Library/pnpm" || got[1] != "/opt/cache" {
		t.Errorf("~ is expanded and paths cleaned: %v %v", got, err)
	}
	for _, bad := range []string{"node_modules", "~", "/", "~/"} {
		if _, err := (ProjectConfig{SetupWritable: []string{bad}}).SetupWritablePaths(); err == nil {
			t.Errorf("%q is refused", bad)
		}
	}
}
