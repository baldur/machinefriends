package worker

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/queue"
)

// Leases: a turn on the machine for a program MachineFriends doesn't run
// itself (an embedding job, a transcription), so it doesn't fight queued work
// for memory. `machinefriends lease -- CMD` queues a lease task and waits;
// the worker grants it like a local task (in queue order, with fair shares),
// and the lease process then runs CMD and ends the lease when CMD exits. The
// worker holds the local slot meanwhile and watches the lease process: if it
// dies, the lease ends.

// leaseSpec is the "model" a lease runs on: none, but it takes the local slot.
var leaseSpec = config.ModelSpec{Name: "lease", Model: "lease"}

// grantLease gives t its turn, making room in memory first if it asked for
// some. It reports whether the lease was granted.
func (w *Worker) grantLease(t *queue.Task, m MachineState) bool {
	if t.Lease == nil || !processAlive(t.Lease.ClientPID) {
		w.endLease(t.ID, 0, "the lease program went away before its turn")
		return false
	}
	if need := t.Lease.MemoryBytes; need > 0 {
		if free := freeMemory(); free < need {
			w.unloadModels("to make room for " + t.Title)
			if free = freeMemory(); free < need {
				w.SetNote(t, queue.StatusQueued, fmt.Sprintf("waiting: needs %s free memory, %s free", gb(need), gb(free)))
				return false
			}
		}
	}
	pid := t.Lease.ClientPID
	now := time.Now()
	_, err := queue.Update(t.ID, func(t *queue.Task) error {
		if t.Status != queue.StatusQueued || t.Lease == nil {
			return ErrSkip // cancelled meanwhile
		}
		t.Status, t.PID, t.Note, t.Lease.Granted = queue.StatusRunning, pid, "granted", now
		t.Attempts = append(t.Attempts, queue.Attempt{Model: leaseSpec.Name, Role: "lease", Started: now})
		return nil
	})
	if err != nil {
		return false
	}
	w.Running[t.ID] = &RunningTask{pid: pid, spec: leaseSpec, adopted: true, lease: true}
	w.logf("granted lease %s to pid %d: %s", t.ID, pid, t.Title)
	return true
}

// endLease records the end of a lease whose program didn't (it crashed or
// was killed). pid 0 matches a lease that was never granted.
func (w *Worker) endLease(id string, pid int, why string) {
	queue.Update(id, func(t *queue.Task) error {
		if t.Finished() || t.PID != pid {
			return ErrSkip // the lease program recorded its own end
		}
		if a := t.LastAttempt(); a != nil && a.Ended.IsZero() {
			a.Ended, a.Outcome, a.Summary = time.Now(), "failed", why
		}
		t.Status, t.Note, t.PID = queue.StatusFailed, why, 0
		return nil
	})
	w.logf("lease %s ended: %s", id, why)
}

// freeMemory is the memory not in use (total less active, wired and
// compressed), in bytes.
func freeMemory() int64 {
	total := sysInt("hw.memsize")
	out, err := sysOutput("vm_stat")
	if err != nil || total <= 0 {
		return 0
	}
	return total - int64(memUsed(out, total)/100*float64(total))
}

func gb(b int64) string {
	return strconv.FormatFloat(float64(b)/(1<<30), 'f', 1, 64) + " GB"
}

// ParseMemory reads 8G, 8GB, 512M or 512MB (a plain number is gigabytes).
func ParseMemory(s string) (int64, error) {
	u := strings.ToUpper(strings.TrimSpace(s))
	mult := float64(1 << 30)
	switch {
	case strings.HasSuffix(u, "GB"), strings.HasSuffix(u, "G"):
		u = strings.TrimRight(u, "GB")
	case strings.HasSuffix(u, "MB"), strings.HasSuffix(u, "M"):
		u, mult = strings.TrimRight(u, "MB"), 1<<20
	}
	n, err := strconv.ParseFloat(u, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("memory %q: use e.g. 8G or 512M", s)
	}
	return int64(n * mult), nil
}
