package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/tools"
	"github.com/baldur/machinefriends/internal/ui"
	"github.com/baldur/machinefriends/internal/worker"
)

// The commands other programs use to find and use MachineFriends; their
// output is the client contract in docs/clients.md.

// ExitNoWorker: `lease` found no worker running, so nothing was run.
const ExitNoWorker = 8

// CapabilitiesCmd is `machinefriends capabilities [--json]`.
func CapabilitiesCmd(args []string) error {
	asJSON := len(args) > 0 && args[0] == "--json"
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	st, alive := worker.ReadWorkerState()
	c := worker.BuildCapabilities(cfg, st, alive, worker.LastFree(time.Now()))
	if asJSON {
		data, _ := json.MarshalIndent(c, "", "  ")
		fmt.Println(string(data))
		return nil
	}
	state := "not running"
	if c.Worker.Running {
		state = "running, machine busy (" + strings.Join(c.Worker.BusyReasons, ", ") + ")"
		if c.Worker.MachineFreeNow {
			state = "running, machine free"
		}
	}
	ui.Say("MachineFriends %s (client contract %s)\n", c.Version, c.ContractVersion)
	ui.Say("  worker: %s; installed at login: %v; %d queued\n", state, c.Worker.Installed, c.Worker.Queued)
	ui.Say("  task kinds: %s; inputs: %s\n", strings.Join(c.TaskKinds, ", "), strings.Join(c.Inputs, ", "))
	ui.Say("  strongest model: %d on this Mac, %d with cloud; local-only is enforced\n", c.MaxStrength["local"], c.MaxStrength["any"])
	ui.Say("  leases: other programs' GPU work in turn (machinefriends lease -- CMD)\n")
	ui.Say("  details: machinefriends capabilities --json\n")
	return nil
}

// Lease is `machinefriends lease [flags] -- CMD ...`: wait for a turn on the
// machine, run CMD, and end the turn when it exits.
func Lease(args []string) error {
	l := &queue.Lease{Minutes: 30, ClientPID: os.Getpid()}
	priority, _ := strconv.Atoi(os.Getenv("MF_PRIORITY"))
	source, title, report := os.Getenv("MF_SOURCE"), "", ""
	var waitMax time.Duration
	var argv []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			argv = args[i+1:]
			break
		}
		value := func() (string, error) {
			if i+1 >= len(args) {
				return "", fmt.Errorf("%s needs a value", a)
			}
			i++
			return args[i], nil
		}
		var v string
		var err error
		switch a {
		case "--now":
			l.Now = true
			continue
		case "--memory", "--minutes", "--priority", "--source", "--title", "--wait-max", "--report":
			if v, err = value(); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unknown flag %s (lease [--memory 8G] [--minutes 30] [--now] [--priority N] [--source NAME] [--wait-max MIN] [--report FILE] -- CMD ...)", a)
		}
		switch a {
		case "--memory":
			if l.MemoryBytes, err = worker.ParseMemory(v); err != nil {
				return err
			}
		case "--minutes":
			if l.Minutes, err = strconv.ParseFloat(v, 64); err != nil || l.Minutes <= 0 {
				return errors.New("--minutes needs a number above 0")
			}
		case "--priority":
			if priority, err = strconv.Atoi(v); err != nil {
				return errors.New("--priority needs a number")
			}
		case "--source":
			source = v
		case "--title":
			title = v
		case "--report":
			report = v
		case "--wait-max":
			m, err := strconv.ParseFloat(v, 64)
			if err != nil || m <= 0 {
				return errors.New("--wait-max needs minutes")
			}
			waitMax = time.Duration(m * float64(time.Minute))
		}
	}
	if len(argv) == 0 {
		return errors.New("usage: machinefriends lease [flags] -- CMD [ARGS...]")
	}
	// CMD owns stdout and stderr; MachineFriends' own messages go to stderr,
	// prefixed, and to --report as JSON.
	say := func(format string, a ...any) { fmt.Fprintf(os.Stderr, "machinefriends: "+format+"\n", a...) }
	rep := leaseReport{Command: argv}
	finish := func(code int) error {
		rep.ExitCode = code
		if report != "" {
			data, _ := json.MarshalIndent(rep, "", "  ")
			os.WriteFile(report, append(data, '\n'), 0644)
		}
		if code != 0 {
			return ExitError{code}
		}
		return nil
	}
	if _, alive := worker.ReadWorkerState(); !alive {
		rep.Outcome = "no_worker"
		say("no worker is running, so %s was not run (run it yourself, or start the worker)", argv[0])
		return finish(ExitNoWorker)
	}
	if source == "" {
		source = "lease:" + filepath.Base(argv[0])
	}
	if title == "" {
		title = "lease: " + ui.TruncRunes(strings.Join(argv, " "), 60)
	}
	cwd, _ := os.Getwd()
	t := &queue.Task{Kind: queue.KindLease, Title: title, Prompt: strings.Join(argv, " "), Project: cwd, Command: argv,
		Priority: priority, Source: source, Cloud: "never", Lease: l, Assessed: true}
	if err := queue.Add(t); err != nil {
		return err
	}
	rep.ID = t.ID
	queued := time.Now()

	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)
	giveUp := func(outcome, note string, code int) error {
		queue.Update(t.ID, func(t *queue.Task) error {
			if t.Finished() {
				return worker.ErrSkip
			}
			t.Status, t.Note, t.PID = queue.StatusCancelled, note, 0
			if a := t.LastAttempt(); a != nil && a.Ended.IsZero() {
				a.Ended, a.Outcome, a.Summary = time.Now(), "cancelled", note
			}
			return nil
		})
		rep.Outcome = outcome
		say("%s", note)
		return finish(code)
	}

	// Wait for the turn.
	say("lease %s queued; waiting for a turn", t.ID)
	for {
		cur, err := queue.Read(t.ID)
		if err != nil {
			return err
		}
		if cur.Status == queue.StatusRunning && cur.Lease != nil && !cur.Lease.Granted.IsZero() {
			break
		}
		if cur.Finished() {
			rep.Outcome = cur.Status
			say("lease %s ended before its turn: %s %s", t.ID, cur.Status, cur.Note)
			return finish(ExitNotDone)
		}
		if waitMax > 0 && time.Since(queued) > waitMax {
			return giveUp("timeout", fmt.Sprintf("no turn within %s; %s was not run", waitMax, argv[0]), ExitTimeout)
		}
		select {
		case <-sigs:
			return giveUp("cancelled", "stopped while waiting; "+argv[0]+" was not run", 130)
		case <-time.After(time.Second):
		}
	}
	rep.WaitedSeconds = time.Since(queued).Seconds()
	say("lease %s granted after %s; running %s", t.ID, time.Since(queued).Round(time.Second), argv[0])

	// Run CMD, within the lease's time limit.
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(l.Minutes*float64(time.Minute)))
	defer cancel()
	c := exec.CommandContext(ctx, argv[0], argv[1:]...)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	c.Env = append(os.Environ(), "MF_LEASE_ID="+t.ID, "MF_SOURCE="+source, "MF_PRIORITY="+strconv.Itoa(priority))
	tools.SetProcessGroup(c)
	c.WaitDelay = 5 * time.Second
	started := time.Now()
	if err := c.Start(); err != nil {
		endLease(t.ID, "failed", "could not start: "+err.Error(), started)
		rep.Outcome = "failed"
		say("could not start %s: %v", argv[0], err)
		return finish(127)
	}
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	var stopped os.Signal
	var err error
wait:
	for {
		select {
		case s := <-sigs:
			stopped = s
			syscall.Kill(-c.Process.Pid, s.(syscall.Signal)) // pass it on to CMD and its children
		case err = <-done:
			break wait
		}
	}
	took := time.Since(started).Round(time.Second)
	code := c.ProcessState.ExitCode()
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		rep.Outcome = "timeout"
		endLease(t.ID, "failed", fmt.Sprintf("%s stopped at the lease's limit of %g minutes", argv[0], l.Minutes), started)
		say("%s stopped at the lease's limit of %g minutes", argv[0], l.Minutes)
		return finish(ExitTimeout)
	case stopped != nil:
		rep.Outcome = "cancelled"
		endLease(t.ID, "cancelled", fmt.Sprintf("%s stopped (%s) after %s", argv[0], stopped, took), started)
	case err == nil:
		rep.Outcome = "done"
		endLease(t.ID, "done", fmt.Sprintf("%s finished after %s", argv[0], took), started)
	default:
		rep.Outcome = "failed"
		endLease(t.ID, "failed", fmt.Sprintf("%s exited %d after %s", argv[0], code, took), started)
	}
	if code < 0 {
		code = 1
	}
	return finish(code)
}

// leaseReport is what `lease --report FILE` writes.
type leaseReport struct {
	ID            string   `json:"id,omitempty"`
	Command       []string `json:"command"`
	Outcome       string   `json:"outcome"` // done, failed, timeout, cancelled, no_worker
	WaitedSeconds float64  `json:"waited_seconds"`
	ExitCode      int      `json:"exit_code"`
}

// endLease records how the lease's command ended; the worker sees the lease
// finished and frees its slot.
func endLease(id, outcome, summary string, started time.Time) {
	queue.Update(id, func(t *queue.Task) error {
		if a := t.LastAttempt(); a != nil && a.Ended.IsZero() {
			a.Ended, a.Outcome, a.Summary = time.Now(), outcome, summary
		}
		t.Status, t.Result, t.Note, t.PID = queue.StatusDone, summary, summary, 0
		if outcome == "failed" {
			t.Status = queue.StatusFailed
		} else if outcome == "cancelled" {
			t.Status = queue.StatusCancelled
		}
		return nil
	})
}
