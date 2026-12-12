package worker

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/testkit"
)

func leaseTask(t *testing.T, pid int, l queue.Lease) *queue.Task {
	t.Helper()
	l.ClientPID, l.Minutes = pid, 5
	task := &queue.Task{Kind: queue.KindLease, Title: "lease: embed", Project: t.TempDir(), Source: "lease:embed", Lease: &l, Cloud: "never"}
	if err := queue.Add(task); err != nil {
		t.Fatal(err)
	}
	return task
}

func newWorker() *Worker { return &Worker{Running: map[string]*RunningTask{}, Used: map[string]bool{}} }

// plenty of free memory, unless a test says otherwise
func freeMachine(t *testing.T, memsize, usedPages string) {
	prev := sysOutput
	t.Cleanup(func() { sysOutput = prev })
	sysOutput = func(name string, args ...string) (string, error) {
		switch {
		case name == "sysctl" && len(args) > 1 && args[1] == "hw.memsize":
			return memsize, nil
		case name == "vm_stat":
			return "Mach Virtual Memory Statistics: (page size of 16384 bytes)\nPages active: " + usedPages + ".\n", nil
		}
		return "", nil
	}
}

func TestALeaseGetsTheLocalSlotInTurn(t *testing.T) {
	cfg := testkit.Home(t)
	freeMachine(t, "17179869184", "1000")
	w := newWorker()
	first := leaseTask(t, os.Getpid(), queue.Lease{})
	second := leaseTask(t, os.Getpid(), queue.Lease{})
	if n := w.schedule(cfg, MachineState{}); n != 1 {
		t.Fatalf("one lease at a time on the local slot, started %d", n)
	}
	got, _ := queue.Read(first.ID)
	if got.Status != queue.StatusRunning || got.PID != os.Getpid() || got.Lease.Granted.IsZero() || len(got.Attempts) != 1 {
		t.Fatalf("the first lease is granted: %+v", got)
	}
	other, _ := queue.Read(second.ID)
	if other.Status != queue.StatusQueued || !strings.Contains(other.Note, "running local task") {
		t.Errorf("the second waits for the slot: %s %q", other.Status, other.Note)
	}
	// The lease program ends its lease; the slot frees once it has gone.
	queue.Update(first.ID, func(t *queue.Task) error { t.Status, t.PID = queue.StatusDone, 0; return nil })
	delete(w.Running, first.ID)
	if n := w.schedule(cfg, MachineState{}); n != 1 {
		t.Error("then the next lease gets its turn")
	}
}

func TestALeaseWaitsForTheMachineUnlessNow(t *testing.T) {
	cfg := testkit.Home(t)
	freeMachine(t, "17179869184", "1000")
	busy := MachineState{Busy: true, Reasons: []string{"you're using the computer"}}
	w := newWorker()
	polite := leaseTask(t, os.Getpid(), queue.Lease{})
	if n := w.schedule(cfg, busy); n != 0 {
		t.Fatal("a lease waits for you to step away")
	}
	queue.Update(polite.ID, func(t *queue.Task) error { t.Status = queue.StatusCancelled; return nil })
	leaseTask(t, os.Getpid(), queue.Lease{Now: true})
	if n := w.schedule(cfg, busy); n != 1 {
		t.Fatal("a --now lease only waits for the slot")
	}
	for id, rt := range w.Running {
		if cur, _ := queue.Read(id); cur.Control != "" || !rt.lease {
			t.Errorf("a lease is never paused: %q", cur.Control)
		}
	}
}

func TestALeaseWaitsForMemory(t *testing.T) {
	cfg := testkit.Home(t)
	freeMachine(t, "17179869184", "786432") // 16 GB, 12 GB in use
	w := newWorker()
	l := leaseTask(t, os.Getpid(), queue.Lease{MemoryBytes: 8 << 30})
	if n := w.schedule(cfg, MachineState{}); n != 0 {
		t.Fatal("not granted without the memory it asked for")
	}
	got, _ := queue.Read(l.ID)
	if !strings.Contains(got.Note, "needs 8.0 GB free memory, 4.0 GB free") {
		t.Errorf("the note says why: %q", got.Note)
	}
}

func TestALeaseEndsWhenItsProgramDies(t *testing.T) {
	cfg := testkit.Home(t)
	freeMachine(t, "17179869184", "1000")
	client := exec.Command("sleep", "30")
	if err := client.Start(); err != nil {
		t.Fatal(err)
	}
	w := newWorker()
	l := leaseTask(t, client.Process.Pid, queue.Lease{})
	w.schedule(cfg, MachineState{})
	client.Process.Kill()
	client.Wait()
	w.schedule(cfg, MachineState{})
	got, _ := queue.Read(l.ID)
	if got.Status != queue.StatusFailed || len(w.Running) != 0 || !strings.Contains(got.Note, "exited without ending its lease") {
		t.Errorf("the lease ends and frees the slot: %s %q, running %d", got.Status, got.Note, len(w.Running))
	}
	gone := leaseTask(t, client.Process.Pid, queue.Lease{})
	w.schedule(cfg, MachineState{})
	if cur, _ := queue.Read(gone.ID); cur.Status != queue.StatusFailed {
		t.Errorf("a lease whose program has gone before its turn is not granted: %s", cur.Status)
	}
}

func TestLeasesCountTowardFairShares(t *testing.T) {
	cfg := testkit.Home(t)
	now := time.Now()
	l := &queue.Task{Kind: queue.KindLease, Source: "lease:whisper", Attempts: []queue.Attempt{{Model: "lease", Started: now.Add(-time.Hour), Ended: now.Add(-30 * time.Minute)}}}
	if got := MachineTime(cfg, []*queue.Task{l}, now.Add(-24*time.Hour), now); got["lease:whisper"] != 30*time.Minute {
		t.Errorf("a lease's time counts for its source: %v", got)
	}
}

func TestParseMemory(t *testing.T) {
	for in, want := range map[string]int64{"8G": 8 << 30, "8gb": 8 << 30, "512M": 512 << 20, "1.5": 3 << 29} {
		if got, err := ParseMemory(in); err != nil || got != want {
			t.Errorf("%s = %d %v, want %d", in, got, err, want)
		}
	}
	if _, err := ParseMemory("lots"); err == nil {
		t.Error("nonsense is refused")
	}
}

func TestCapabilitiesDescribeTheInstallation(t *testing.T) {
	cfg := testkit.Home(t)
	freeMachine(t, "17179869184", "1000")
	cfg.Models = []config.ModelSpec{testkit.Spec("small", 2, false), testkit.Spec("cloudy", 4, true)}
	st := WorkerState{PID: os.Getpid(), Heartbeat: time.Now(), Machine: MachineState{Busy: true, Reasons: []string{"on battery"}}}
	c := BuildCapabilities(cfg, st, true, time.Time{})
	if c.ContractVersion != config.ContractVersion || !c.Worker.Running || c.Worker.MachineFreeNow || c.Worker.BusyReasons[0] != "on battery" {
		t.Errorf("worker: %+v", c.Worker)
	}
	if c.MaxStrength["local"] != 2 || c.MaxStrength["any"] != 4 || !c.Cloud.Configured || !c.Privacy.LocalOnlyEnforced || c.Privacy.NetworkListener {
		t.Errorf("models and privacy: %+v %+v %+v", c.MaxStrength, c.Cloud, c.Privacy)
	}
	if c.Limits.MaxInputs != nil || c.Limits.MaxInputBytes != queue.MaxInputBytes || c.Memory.TotalBytes != 16<<30 {
		t.Errorf("limits: %+v %+v", c.Limits, c.Memory)
	}
	if off := BuildCapabilities(cfg, WorkerState{}, false, time.Time{}); off.Worker.Running || off.Worker.MachineFreeNow {
		t.Error("without a worker nothing is running or free")
	}
}
