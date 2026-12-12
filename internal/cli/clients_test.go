package cli

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/testkit"
	"github.com/baldur/machinefriends/internal/worker"
)

// stdout runs f and returns what it printed to stdout.
func stdout(t *testing.T, f func()) string {
	t.Helper()
	r, w, _ := os.Pipe()
	prev := os.Stdout
	os.Stdout = w
	f()
	os.Stdout = prev
	w.Close()
	out, _ := io.ReadAll(r)
	return string(out)
}

// aliveWorker makes this test process look like a running worker.
func aliveWorker(t *testing.T) {
	t.Helper()
	data, _ := json.Marshal(worker.WorkerState{PID: os.Getpid(), Heartbeat: time.Now()})
	os.WriteFile(filepath.Join(config.Home(), "worker.json"), data, 0644)
}

func TestCapabilitiesJSONIsTheContract(t *testing.T) {
	testkit.Home(t)
	var c worker.Capabilities
	out := stdout(t, func() { CapabilitiesCmd([]string{"--json"}) })
	if err := json.Unmarshal([]byte(out), &c); err != nil {
		t.Fatalf("capabilities --json is JSON: %v\n%s", err, out)
	}
	if c.ContractVersion != config.ContractVersion || c.Version != config.Version || c.Worker.Running {
		t.Errorf("versions, and no worker here: %+v", c)
	}
	if !strings.Contains(strings.Join(c.TaskKinds, ","), "data_per_item") || c.Commands["lease"] == "" {
		t.Errorf("kinds and commands: %v %v", c.TaskKinds, c.Commands)
	}
}

func TestSubmitJSONReturnsTheTaskAtOnce(t *testing.T) {
	testkit.Home(t)
	dir := t.TempDir()
	out := stdout(t, func() {
		if err := Submit([]string{"--json", "--kind", "chat", "--project", dir, "why is the sky blue?"}); err != nil {
			t.Error(err)
		}
	})
	var e Envelope
	if err := json.Unmarshal([]byte(out), &e); err != nil || e.ID == "" || e.State != queue.StatusQueued || e.ContractVersion != config.ContractVersion {
		t.Errorf("the id and state come back without waiting: %v %+v\n%s", err, e, out)
	}
}

func TestALeaseWithoutAWorkerRunsNothing(t *testing.T) {
	testkit.Home(t)
	dir := t.TempDir()
	report := filepath.Join(dir, "report.json")
	err := Lease([]string{"--report", report, "--", "touch", filepath.Join(dir, "ran")})
	var ee ExitError
	if !errors.As(err, &ee) || ee.Code != ExitNoWorker {
		t.Fatalf("exit %d without a worker: %v", ExitNoWorker, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil {
		t.Error("the command must not run: the client falls back to running it itself")
	}
	if b, _ := os.ReadFile(report); !strings.Contains(string(b), `"no_worker"`) {
		t.Errorf("the report says so: %s", b)
	}
}

// grantWhenQueued stands in for the worker: it grants the first lease it sees.
func grantWhenQueued(t *testing.T) {
	go func() {
		for i := 0; i < 200; i++ {
			tasks, _ := queue.List()
			for _, x := range tasks {
				if x.Kind == queue.KindLease && x.Status == queue.StatusQueued {
					queue.Update(x.ID, func(t *queue.Task) error {
						t.Status, t.PID, t.Lease.Granted = queue.StatusRunning, t.Lease.ClientPID, time.Now()
						t.Attempts = append(t.Attempts, queue.Attempt{Model: "lease", Role: "lease", Started: time.Now()})
						return nil
					})
					return
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()
}

func TestALeaseRunsItsCommandAndEnds(t *testing.T) {
	testkit.Home(t)
	aliveWorker(t)
	grantWhenQueued(t)
	dir := t.TempDir()
	report := filepath.Join(dir, "report.json")
	if err := Lease([]string{"--memory", "2G", "--source", "braingym", "--report", report, "--",
		"sh", "-c", `echo "$MF_SOURCE $MF_LEASE_ID" > ` + filepath.Join(dir, "ran")}); err != nil {
		t.Fatal(err)
	}
	var r leaseReport
	b, _ := os.ReadFile(report)
	json.Unmarshal(b, &r)
	if r.Outcome != "done" || r.ExitCode != 0 || r.ID == "" {
		t.Fatalf("report: %s", b)
	}
	if ran, _ := os.ReadFile(filepath.Join(dir, "ran")); string(ran) != "braingym "+r.ID+"\n" {
		t.Errorf("CMD sees its source and lease id: %q", ran)
	}
	got, _ := queue.Read(r.ID)
	if got.Status != queue.StatusDone || got.PID != 0 || got.Lease.MemoryBytes != 2<<30 || got.LastAttempt().Ended.IsZero() || got.Source != "braingym" {
		t.Errorf("the lease is recorded as done, its time counted: %+v", got)
	}
	err := Retry([]string{r.ID})
	if err == nil || !strings.Contains(err.Error(), "can't be retried") {
		t.Errorf("a lease isn't retried: %v", err)
	}
}

func TestALeaseStopsItsCommandAtTheLimit(t *testing.T) {
	testkit.Home(t)
	aliveWorker(t)
	grantWhenQueued(t)
	start := time.Now()
	err := Lease([]string{"--minutes", "0.01", "--", "sleep", "30"})
	var ee ExitError
	if !errors.As(err, &ee) || ee.Code != ExitTimeout || time.Since(start) > 15*time.Second {
		t.Errorf("stopped at the limit with exit %d: %v after %s", ExitTimeout, err, time.Since(start))
	}
}

func TestALeaseGivesUpWaiting(t *testing.T) {
	testkit.Home(t)
	aliveWorker(t)
	dir := t.TempDir()
	err := Lease([]string{"--wait-max", "0.03", "--", "touch", filepath.Join(dir, "ran")})
	var ee ExitError
	if !errors.As(err, &ee) || ee.Code != ExitTimeout {
		t.Fatalf("exit %d when no turn comes: %v", ExitTimeout, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil {
		t.Error("nothing ran")
	}
	tasks, _ := queue.List()
	if len(tasks) != 1 || tasks[0].Status != queue.StatusCancelled {
		t.Errorf("the queued lease is withdrawn: %+v", tasks)
	}
}
