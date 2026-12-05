package queue

import (
	"os"
	"sync"
	"testing"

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
