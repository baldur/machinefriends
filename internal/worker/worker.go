package worker

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/llm"
	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/ui"
)

// The worker: one per machine (`machinefriends worker`). It decides which
// queued task runs where, starts task processes, pauses local work when the
// machine gets busy, and overflows to the cloud when the queue backs up.

type WorkerState struct {
	PID        int          `json:"pid"`
	Started    time.Time    `json:"started"`
	Heartbeat  time.Time    `json:"heartbeat"`
	Machine    MachineState `json:"machine"`
	Running    []string     `json:"running"`
	SpentToday float64      `json:"spent_today"`
	Budget     float64      `json:"budget"`
}

func workerStatePath() string { return filepath.Join(config.Home(), "worker.json") }

// ReadWorkerState returns the worker's last state, and whether it looks alive.
func ReadWorkerState() (WorkerState, bool) {
	var st WorkerState
	data, err := os.ReadFile(workerStatePath())
	if err != nil || json.Unmarshal(data, &st) != nil {
		return st, false
	}
	alive := time.Since(st.Heartbeat) < 2*time.Minute && syscall.Kill(st.PID, 0) == nil
	return st, alive
}

type RunningTask struct {
	pid     int
	spec    config.ModelSpec
	cloud   bool
	adopted bool // started by an earlier worker; watched by polling its pid
	lease   bool // a lease: the client's own process, watched by its pid
	light   bool // a light chore's command: runs no model, takes no local slot
}

type exitMsg struct {
	id  string
	pid int
}

type Worker struct {
	Running map[string]*RunningTask
	exited  chan exitMsg
	Used    map[string]bool // local models this worker loaded
	log     *os.File
	started time.Time

	lastSample time.Time // machine samples for `machinefriends usage`
	lastFree   time.Time // when the machine was last free, for capabilities

	autoTried map[string]time.Time // when auto-apply last looked at a task
	inbox     *inboxWatch          // what the person has been told about
	tasks     []*queue.Task        // as the last round of scheduling read them
}

func (w *Worker) logf(format string, args ...any) {
	line := time.Now().Format("15:04:05") + " " + fmt.Sprintf(format, args...) + "\n"
	if w.log != nil {
		w.log.WriteString(line)
	}
	fmt.Print(line)
}

// RunWorker runs the scheduling loop. With once, it returns when nothing is
// running and nothing more can start.
func RunWorker(once bool) error {
	if err := os.MkdirAll(config.Home(), 0755); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(config.Home(), "worker.lock"), os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return err
	}
	defer lock.Close()
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return errors.New("a worker is already running on this machine")
	}
	logFile, _ := os.OpenFile(filepath.Join(config.Home(), "worker.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	w := &Worker{Running: map[string]*RunningTask{}, exited: make(chan exitMsg, 16), Used: map[string]bool{}, log: logFile, started: time.Now(),
		autoTried: map[string]time.Time{}}
	w.logf("worker started (pid %d)", os.Getpid())

	// Stopping the worker asks its tasks to pause at their next turn (their
	// conversations are saved); a later worker resumes or adopts them.
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(stop)

	for {
		cfg, err := config.Load()
		if err != nil {
			w.logf("config: %v", err)
		}
		machine := SampleMachine(cfg.Busy)
		started := w.schedule(cfg, machine)
		w.tellInbox(cfg.Worker.NoNotifications)
		w.dailySummary(cfg)
		w.saveState(cfg, machine)
		w.recordSample(machine)
		if once && started == 0 && len(w.Running) == 0 {
			w.logf("nothing left to do")
			return nil
		}
		poll := time.Duration(max(cfg.Worker.PollSeconds, 1)) * time.Second
		select {
		case e := <-w.exited:
			w.reap(e.id, e.pid)
		case <-stop:
			for id := range w.Running {
				queue.Update(id, func(t *queue.Task) error {
					if t.Control == "" {
						t.Control = "pause"
					}
					return nil
				})
			}
			w.logf("worker stopping; %d running task(s) asked to pause", len(w.Running))
			os.Remove(workerStatePath())
			if cfg, err := config.Load(); err == nil {
				if data, err := json.MarshalIndent(BuildCapabilities(cfg, WorkerState{}, false, w.lastFree), "", "  "); err == nil {
					config.WriteFileAtomic(capsPath(), data)
				}
			}
			return nil
		case <-time.After(poll):
		}
	}
}

func (w *Worker) saveState(cfg config.Config, m MachineState) {
	st := WorkerState{PID: os.Getpid(), Started: w.started, Heartbeat: time.Now(), Machine: m,
		SpentToday: llm.DailySpent(), Budget: cfg.Bedrock.DailyBudgetUSD}
	for id := range w.Running {
		st.Running = append(st.Running, id)
	}
	sort.Strings(st.Running)
	if data, err := json.MarshalIndent(st, "", "  "); err == nil {
		config.WriteFileAtomic(workerStatePath(), data)
	}
	if !m.Busy {
		w.lastFree = st.Heartbeat
	}
	w.writeCapabilities(cfg, st)
}

func (w *Worker) reap(id string, pid int) {
	rt := w.Running[id]
	if rt == nil || rt.pid != pid {
		return // an exit from an older process of this task
	}
	delete(w.Running, id)
	if rt.lease {
		w.endLease(id, pid, "the lease program exited without ending its lease")
		return
	}
	queue.Update(id, func(t *queue.Task) error {
		if t.Status != queue.StatusRunning || t.PID != pid {
			return ErrSkip // the process recorded its outcome
		}
		if a := t.LastAttempt(); a != nil && a.Ended.IsZero() {
			a.Ended, a.Outcome, a.Summary = time.Now(), "crashed", "the task process exited unexpectedly"
		}
		cfg, _ := config.Load()
		applyOutcome(t, "crashed", "the task process exited unexpectedly", rt.spec, cfg)
		t.PID = 0
		return nil
	})
	t, _ := queue.Read(id)
	if t != nil {
		w.logf("task %s finished an attempt on %s: %s %s", id, rt.spec.Name, t.Status, t.Note)
	}
}

// schedule makes one round of decisions and returns how many tasks started.
func (w *Worker) schedule(cfg config.Config, m MachineState) int {
	tasks, err := queue.List()
	if err != nil {
		w.logf("queue: %v", err)
		return 0
	}
	w.tasks = tasks
	byID := map[string]*queue.Task{}
	for _, t := range tasks {
		byID[t.ID] = t
	}

	// Adopted task processes are watched by pid.
	for id, rt := range w.Running {
		if rt.lease && !processAlive(rt.pid) || rt.adopted && !rt.lease && !isTaskProcess(rt.pid, id) {
			w.reap(id, rt.pid)
		}
	}
	// Tasks still running from an earlier worker are adopted; tasks marked
	// running with no process left are requeued.
	for _, t := range tasks {
		if t.Status == queue.StatusRunning && w.Running[t.ID] == nil && t.Kind == queue.KindLease {
			if processAlive(t.PID) {
				w.Running[t.ID] = &RunningTask{pid: t.PID, spec: leaseSpec, adopted: true, lease: true}
				w.logf("adopted lease %s (pid %d)", t.ID, t.PID)
			} else {
				w.endLease(t.ID, t.PID, "the lease program exited while no worker was watching")
			}
			continue
		}
		if t.Status == queue.StatusRunning && w.Running[t.ID] == nil && t.PID != 0 && isTaskProcess(t.PID, t.ID) {
			spec := config.ModelSpec{Name: "unknown"}
			if a := t.LastAttempt(); a != nil {
				if s, ok := cfg.Spec(a.Model); ok {
					spec = s
				} else {
					spec.Name = a.Model
				}
			}
			w.Running[t.ID] = &RunningTask{pid: t.PID, spec: spec, cloud: spec.Cloud(), adopted: true}
			w.logf("adopted running task %s (pid %d)", t.ID, t.PID)
			continue
		}
		if t.Status == queue.StatusRunning && w.Running[t.ID] == nil {
			w.logf("task %s was left running; requeueing", t.ID)
			pid := t.PID
			queue.Update(t.ID, func(t *queue.Task) error {
				if t.Status != queue.StatusRunning || t.PID != pid {
					return ErrSkip
				}
				if a := t.LastAttempt(); a != nil && a.Ended.IsZero() {
					a.Ended, a.Outcome = time.Now(), "crashed"
				}
				t.Status, t.PID, t.Note, t.Control = queue.StatusQueued, 0, "requeued after an interrupted run", ""
				return nil
			})
			t.Status = queue.StatusQueued
		}
	}

	// Cancellation and pausing of running tasks.
	for id, rt := range w.Running {
		t := byID[id]
		if t == nil {
			continue
		}
		if t.Control == "cancel" {
			w.logf("cancelling %s", id)
			if rt.lease {
				syscall.Kill(rt.pid, syscall.SIGTERM) // the client's process, not its group
			} else {
				syscall.Kill(-rt.pid, syscall.SIGTERM)
			}
			continue
		}
		// A lease is another program's work: it can't be paused, which is
		// why it has a time limit.
		if !rt.cloud && !rt.lease && m.Busy && t.Control == "" && !(lightCommand(cfg, t) && m.OnlyInUse()) {
			w.logf("pausing %s: %s", id, m)
			queue.Update(id, func(t *queue.Task) error { t.Control = "pause"; return nil })
		}
	}
	w.unloadIfNeeded(m)

	if w.enqueueStanding(cfg, tasks) > 0 {
		tasks, _ = queue.List()
		w.tasks = tasks
		byID = map[string]*queue.Task{}
		for _, t := range tasks {
			byID[t.ID] = t
		}
	}

	// Split tasks finish when their parts have.
	for _, t := range tasks {
		if t.Status == queue.StatusSplit {
			w.finishSplit(t, byID)
		}
	}

	w.autoApply(tasks)
	w.unblock(cfg, tasks, time.Now())
	focus := ActiveFocus(cfg, tasks, time.Now())

	// Candidates: queued tasks whose dependency has finished.
	var waiting []*queue.Task
	for _, t := range tasks {
		depBlocked := t.Status == queue.StatusBlocked && t.After != "" && strings.HasPrefix(t.Note, "the task it builds on")
		if (t.Status != queue.StatusQueued && !depBlocked) || w.Running[t.ID] != nil {
			continue
		}
		if t.After != "" {
			dep := byID[t.After]
			switch {
			case dep == nil || dep.Status == queue.StatusReview || dep.Status == queue.StatusDone:
				if depBlocked { // its dependency was retried and finished
					w.SetNote(t, queue.StatusQueued, "")
					t.Status = queue.StatusQueued
				}
			case dep.Status == queue.StatusFailed || dep.Status == queue.StatusBlocked || dep.Status == queue.StatusCancelled:
				w.SetNote(t, queue.StatusBlocked, "the task it builds on ("+dep.ID+") did not finish: "+dep.Status)
				continue
			default:
				w.SetNote(t, queue.StatusQueued, "waiting for "+dep.ID+" to finish first")
				continue
			}
		}
		if why := waitingOn(t, byID); why != "" {
			w.SetNote(t, queue.StatusQueued, why)
			continue
		}
		if why := HeldBy(focus, t); why != "" && t.Status == queue.StatusQueued {
			w.SetNote(t, queue.StatusQueued, why)
			continue
		}
		waiting = append(waiting, t)
	}
	now := time.Now()
	share, background := sharing(Outlooks(cfg, tasks, now))
	orderWaiting(waiting, MachineTime(cfg, tasks, now.Add(-24*time.Hour), now), share, background, now)

	var use localUse
	cloud := 0
	for _, rt := range w.Running {
		if rt.cloud {
			cloud++
		} else {
			use.addRunning(rt)
		}
	}
	spent := llm.DailySpent()
	started := 0
	for i, t := range waiting {
		depth := len(waiting) - i // tasks waiting, this one included
		light := lightCommand(cfg, t)
		localFree := use.free(cfg, t, light)
		spec, status, note := chooseModel(t, cfg, m, depth, localFree,
			cloud < cfg.Worker.CloudParallel, spent)
		if spec == nil {
			w.SetNote(t, status, note)
			continue
		}
		if t.Kind == queue.KindLease {
			if w.grantLease(t, m) {
				started++
				use.slots++ // a lease runs its own model
				use.models++
			}
			continue
		}
		if t.Kind == queue.KindCommand && !light {
			// The command may run its own model (and may check that no
			// other model is loaded), so make room first. No local model
			// task is running (localFree above), so nothing is cut off.
			w.unloadModels("before " + t.Title)
		}
		if !spec.Cloud() && t.Kind != queue.KindCommand && !ollamaUp() {
			w.SetNote(t, queue.StatusQueued, "waiting: Ollama isn't running")
			continue
		}
		if err := w.Start(t, *spec); err != nil {
			if !errors.Is(err, ErrSkip) {
				w.SetNote(t, queue.StatusQueued, "could not start: "+err.Error())
			}
			continue
		}
		started++
		if spec.Cloud() {
			cloud++
			continue
		}
		if rt := w.Running[t.ID]; rt != nil {
			rt.light = light
			use.addRunning(rt)
		}
	}
	return started
}

// localUse counts what runs locally. A light chore's command (gathering,
// preparing batches) runs no model and takes no local slot. Any other
// command may run its own model, so it runs alone: it waits for local model
// work to end (the worker unloads models before it), and nothing local
// starts beside it.
type localUse struct{ slots, models, commands int }

func (u *localUse) addRunning(rt *RunningTask) {
	switch {
	case rt.light:
	case rt.spec.Model == "command":
		u.slots++
		u.commands++
	default:
		u.slots++
		u.models++
	}
}

// free reports whether t may start locally now, as far as other local
// work goes.
func (u localUse) free(cfg config.Config, t *queue.Task, light bool) bool {
	switch {
	case light:
		return true
	case u.commands > 0 || u.slots >= cfg.Worker.LocalParallel:
		return false
	case t.Kind == queue.KindCommand:
		return u.models == 0
	}
	return true
}

// SetNote changes a task's status and note, but only if nobody changed its
// status since this round read it (a cancel must not be overwritten).
func (w *Worker) SetNote(t *queue.Task, status, note string) {
	if t.Status == status && t.Note == note {
		return
	}
	seen := t.Status
	queue.Update(t.ID, func(t *queue.Task) error {
		if t.Status != seen {
			return ErrSkip
		}
		t.Status, t.Note = status, note
		return nil
	})
}

// chooseModel picks the model for a queued task, or explains why it waits.
// Local models are preferred when the machine is free; cloud models are
// used when no local model is strong enough, or when the machine is busy
// and the queue has backed up (or a task waited too long).
func chooseModel(t *queue.Task, cfg config.Config, m MachineState, depth int, localFree, cloudFree bool, spent float64) (*config.ModelSpec, string, string) {
	busyNote := "waiting: machine " + m.String()
	if t.Kind == queue.KindCommand {
		switch {
		case m.Busy && !(lightCommand(cfg, t) && m.OnlyInUse()):
			return nil, queue.StatusQueued, busyNote
		case !localFree:
			return nil, queue.StatusQueued, "waiting for the running local task"
		}
		return &config.ModelSpec{Name: "command", Model: "command"}, "", ""
	}
	if t.Kind == queue.KindLease {
		switch {
		case m.Busy && (t.Lease == nil || !t.Lease.Now):
			return nil, queue.StatusQueued, busyNote
		case !localFree:
			return nil, queue.StatusQueued, "waiting for the running local task"
		}
		return &leaseSpec, "", ""
	}

	cloudOK := queue.CloudAllowed(t, cfg) && !time.Now().Before(t.CloudAfter)
	budgetLeft := spent < cfg.Bedrock.DailyBudgetUSD*0.95
	// A task with its own allowance (submit --ok) pays from it instead, and
	// doesn't wait for the local model: it was asked for quickly.
	al := queue.AllowanceOf(t, cfg)
	allowance := al.USD
	if allowance > 0 {
		budgetLeft = llm.AllowanceSpent(al.ID) < allowance*0.95
	}
	budgetNote := "today's budget is spent"
	if allowance > 0 {
		budgetNote = fmt.Sprintf("its $%.2f allowance is spent", allowance)
	}
	minS := max(1, t.MinStrength)

	// Each stage has its own needs. Understanding may need a stronger model
	// than usual after a dispute; checking roles must be at least as strong
	// as the model they check and preferably independent of it. A pin
	// (--model) is for the execution.
	stage := t.CurrentStage()
	var avoid []string // models whose work this stage checks or repeats
	switch stage {
	case queue.StageUnderstand:
		minS = max(minS, t.UnderstandMin)
	case queue.StageConfirm:
		minS, avoid = max(1, strengthOf(cfg, t.Understood)), []string{t.Understood}
	case queue.StageEvaluate:
		minS = max(1, strengthOf(cfg, t.Executor))
		avoid = append(append([]string{t.Executor}, t.Passes...), t.Judged...)
	case queue.StageExecute:
		if len(t.Passes) > 0 { // a second, independent pass
			avoid = t.Passes
		}
	}
	avoided := func(name string) bool { return slices.Contains(avoid, name) }
	// Work on images needs a model that can see; vision-only models are kept
	// for that work.
	vision := t.NeedsVision() && (stage == queue.StageExecute || stage == queue.StageEvaluate)
	fits := func(s config.ModelSpec) bool { return (!vision || s.Vision) && (vision || !s.VisionOnly) }

	var locals, clouds []config.ModelSpec
	var keptForImages []string // strong enough, but vision_only
	health := loadHealth()
	var downNotes []string
	usable := func(s config.ModelSpec) bool {
		if down, why := unavailable(s.Name, health); down {
			downNotes = append(downNotes, s.Name+" unavailable ("+ui.TruncRunes(why, 80)+")")
			return false
		}
		return true
	}
	pinned, pinOK := config.ModelSpec{}, false
	if t.Model != "" && stage == queue.StageExecute {
		configured := true
		if pinned, configured = cfg.Spec(t.Model); !configured {
			// A model that isn't in the config: trust the person who pinned it.
			pinned = config.ModelSpec{Name: t.Model, Model: t.Model, Strength: minS, Ctx: 32768, Vision: vision}
		}
		// A pin is ignored once the task needs a stronger model than it, or
		// one that can see images when it can't.
		pinOK = pinned.Strength >= minS && (!vision || pinned.Vision)
	}
	if pinOK && usable(pinned) {
		s := pinned
		if s.Cloud() {
			clouds = append(clouds, s)
		} else {
			locals = append(locals, s)
		}
	} else {
		for _, s := range cfg.SortedModels() {
			if s.Strength >= minS && !vision && s.VisionOnly && (cloudOK || !s.Cloud()) {
				keptForImages = append(keptForImages, s.Name)
			}
			if s.Strength < minS || !fits(s) || !usable(s) {
				continue
			}
			if s.Cloud() {
				clouds = append(clouds, s)
			} else {
				locals = append(locals, s)
			}
		}
		sort.SliceStable(clouds, func(i, j int) bool {
			if clouds[i].Strength != clouds[j].Strength {
				return clouds[i].Strength < clouds[j].Strength
			}
			pi, pj := cfg.Price(strings.TrimPrefix(clouds[i].Model, config.BedrockPrefix)), cfg.Price(strings.TrimPrefix(clouds[j].Model, config.BedrockPrefix))
			return pi.OutputPerM < pj.OutputPerM
		})
	}
	sortByIndependence(locals, avoid, cfg)
	sortByIndependence(clouds, avoid, cfg)
	if vision && len(locals) == 0 && len(clouds) == 0 {
		return nil, queue.StatusBlocked, fmt.Sprintf("needs a model that can see images (strength %d+); set \"vision\": true on one in %s", minS, config.Path())
	}

	// A standing order's allowance may name the model to do the work with
	// while it lasts.
	if al.Model != "" && stage == queue.StageExecute && t.Model == "" && cloudOK && budgetLeft && cloudFree {
		if p, ok := cfg.Spec(al.Model); ok && p.Cloud() && p.Strength >= minS && (!vision || p.Vision) && !avoided(p.Name) && fits(p) && usable(p) {
			return &p, "", ""
		}
	}

	// A role's preferred models come first whenever one can be used now.
	if !pinOK {
		for _, name := range cfg.RolePrefer(stage, t.Kind) {
			p, ok := cfg.Spec(name)
			if !ok || p.Strength < minS || avoided(p.Name) || !fits(p) || !usable(p) {
				continue
			}
			if p.Cloud() && cloudOK && budgetLeft && cloudFree || !p.Cloud() && !m.Busy && localFree {
				return &p, "", ""
			}
		}
	}

	if len(locals) > 0 && !m.Busy && localFree {
		// A checker that would be the very model it checks: an independent
		// cloud model is worth its small cost, when allowed.
		if avoided(locals[0].Name) && len(clouds) > 0 && !avoided(clouds[0].Name) && cloudOK && budgetLeft && cloudFree {
			return &clouds[0], "", ""
		}
		return &locals[0], "", ""
	}

	since := t.Created
	if a := t.LastAttempt(); a != nil && !a.Ended.IsZero() {
		since = a.Ended
	}
	waited := time.Since(since)
	overflow := allowance > 0 || depth >= max(cfg.Overflow.QueueDepth, 1) || waited.Minutes() >= cfg.Overflow.MaxWaitMinutes
	needCloud := len(locals) == 0

	if len(clouds) > 0 && cloudOK && budgetLeft && cloudFree && (needCloud || overflow) {
		return &clouds[0], "", ""
	}

	switch {
	case len(locals) == 0 && len(clouds) == 0 && len(downNotes) > 0:
		return nil, queue.StatusQueued, fmt.Sprintf("waiting: needs strength %d; %s", minS, strings.Join(downNotes, "; "))
	case len(locals) == 0 && len(clouds) == 0 && len(keptForImages) > 0:
		return nil, queue.StatusBlocked, fmt.Sprintf("needs strength %d; %s would do, but %s set to vision_only (images only) in %s",
			minS, strings.Join(keptForImages, " and "), map[bool]string{true: "is", false: "are"}[len(keptForImages) == 1], config.Path())
	case len(locals) == 0 && len(clouds) == 0 && !cloudOK:
		return nil, queue.StatusBlocked, fmt.Sprintf("needs strength %d; no local model is that strong, and this task is local-only", minS)
	case len(locals) == 0 && len(clouds) == 0:
		return nil, queue.StatusBlocked, fmt.Sprintf("needs strength %d; no configured model is that strong", minS)
	case needCloud && !cloudOK:
		return nil, queue.StatusBlocked, fmt.Sprintf("needs strength %d, which only cloud models have, and this task is local-only", minS)
	case needCloud && !budgetLeft:
		return nil, queue.StatusQueued, fmt.Sprintf("waiting: needs a cloud model (strength %d) but %s", minS, budgetNote)
	case needCloud:
		return nil, queue.StatusQueued, "waiting for a free cloud slot"
	case !localFree && !m.Busy:
		return nil, queue.StatusQueued, "waiting for the local model (another task is running)"
	}
	note := busyNote
	switch {
	case !cloudOK:
		note += " (local-only task)"
	case !budgetLeft:
		note += " (cloud: " + budgetNote + ")"
	case len(clouds) > 0:
		note += fmt.Sprintf(" (goes to the cloud when %d tasks wait or after %.0f min)", cfg.Overflow.QueueDepth, cfg.Overflow.MaxWaitMinutes)
	}
	if !m.Busy {
		note = "waiting for the local model (another task is running)"
	}
	return nil, queue.StatusQueued, note
}

// lightCommand reports whether a command task is a standing order's that
// was set light: it may run while the person uses the Mac.
func lightCommand(cfg config.Config, t *queue.Task) bool {
	name, ok := strings.CutPrefix(queue.SourceOf(t), "standing:")
	if !ok || t.Kind != queue.KindCommand {
		return false
	}
	o, ok := cfg.Order(name)
	return ok && o.Light
}

func (w *Worker) Start(t *queue.Task, spec config.ModelSpec) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(queue.TaskDir(t.ID), 0755); err != nil {
		return err
	}
	out, err := os.OpenFile(queue.TaskLog(t.ID), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	// Claim the task under the lock: only a task that is still queued (or
	// re-queued from a dependency block) and not being cancelled may start.
	if _, err := queue.Update(t.ID, func(cur *queue.Task) error {
		if cur.Status != queue.StatusQueued || cur.Control == "cancel" {
			return ErrSkip
		}
		cur.Status, cur.Note, cur.PID = queue.StatusRunning, "starting on "+spec.Name, 0
		return nil
	}); err != nil {
		out.Close()
		return err
	}
	cmd := exec.Command(exe, "run-task", t.ID, "--model", spec.Name)
	cmd.Stdout, cmd.Stderr = out, out
	cmd.Env = os.Environ()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		out.Close()
		queue.Update(t.ID, func(cur *queue.Task) error { cur.Status = queue.StatusQueued; return nil })
		return err
	}
	pid := cmd.Process.Pid
	queue.Update(t.ID, func(cur *queue.Task) error {
		if cur.Status == queue.StatusRunning && cur.PID == 0 {
			cur.PID, cur.Note = pid, "started on "+spec.Name
		}
		return nil
	})
	w.Running[t.ID] = &RunningTask{pid: pid, spec: spec, cloud: spec.Cloud()}
	if !spec.Cloud() && spec.Model != "command" {
		w.Used[spec.Model] = true
	}
	w.logf("started %s on %s: %s", t.ID, spec.Name, t.Title)
	go func(id string) {
		cmd.Wait()
		out.Close()
		w.exited <- exitMsg{id, pid}
	}(t.ID)
	return nil
}

// enqueueStanding queues a task for each standing order that is due: none
// of its tasks is unfinished and the last one finished an interval ago.
// waitingOn says why a task can't start yet because of its WaitFor task
// (empty when it can). Any end counts, failure included: the waiting task
// (a chore's next tick) deals with the outcome itself.
func waitingOn(t *queue.Task, byID map[string]*queue.Task) string {
	if t.WaitFor == "" {
		return ""
	}
	dep := byID[t.WaitFor]
	if dep == nil {
		return ""
	}
	switch dep.Status {
	case queue.StatusQueued, queue.StatusRunning, queue.StatusSplit:
		return "waiting for " + dep.ID + " (" + dep.Title + ") to finish"
	}
	return ""
}

// MachineTime adds up, per source, how long its tasks ran on this Mac
// between from and to (cloud models don't use the Mac).
func MachineTime(cfg config.Config, tasks []*queue.Task, from, to time.Time) map[string]time.Duration {
	used := map[string]time.Duration{}
	for _, t := range tasks {
		for _, a := range t.Attempts {
			if a.Started.IsZero() {
				continue
			}
			if spec, ok := cfg.Spec(a.Model); ok && spec.Cloud() {
				continue
			}
			start, end := a.Started, a.Ended
			if end.IsZero() {
				end = to
			}
			if start.Before(from) {
				start = from
			}
			if end.After(to) {
				end = to
			}
			if end.After(start) {
				used[queue.SourceOf(t)] += end.Sub(start)
			}
		}
	}
	return used
}

// starveAfter is how long a task may wait for its turn before it goes ahead
// of higher-priority work: priority decides who goes first, not who never
// goes (a chore that always has its next batch queued would otherwise keep
// lower-priority work waiting for weeks).
const starveAfter = 6 * time.Hour

// waitedSince is when a task last started waiting for a turn: when it was
// queued, or when its last attempt ended (e.g. paused).
func waitedSince(t *queue.Task) time.Time {
	since := t.Created
	if a := t.LastAttempt(); a != nil && a.Ended.After(since) {
		since = a.Ended
	}
	return since
}

// orderWaiting sorts the queue: background orders' tasks after all other
// work; then tasks that have waited longer than starveAfter first (oldest
// first), then higher priority first; within a priority, the source that
// has had the least machine time lately (divided by its share) goes next,
// so no one kind of work takes over; then oldest first.
func orderWaiting(waiting []*queue.Task, used map[string]time.Duration, share map[string]float64, background map[string]bool, now time.Time) {
	load := func(t *queue.Task) float64 {
		s := queue.SourceOf(t)
		w := share[s]
		if w <= 0 {
			w = 1
		}
		return used[s].Seconds() / w
	}
	starved := func(t *queue.Task) bool { return now.Sub(waitedSince(t)) >= starveAfter }
	sort.SliceStable(waiting, func(i, j int) bool {
		a, b := waiting[i], waiting[j]
		if ba, bb := background[queue.SourceOf(a)], background[queue.SourceOf(b)]; ba != bb {
			return bb
		}
		if sa, sb := starved(a), starved(b); sa != sb {
			return sa
		} else if sa {
			return waitedSince(a).Before(waitedSince(b))
		}
		if a.Priority != b.Priority {
			return a.Priority > b.Priority
		}
		if la, lb := load(a), load(b); la != lb {
			return la < lb
		}
		return a.Created.Before(b.Created)
	})
}

func (w *Worker) enqueueStanding(cfg config.Config, tasks []*queue.Task) int {
	added := 0
	focus := ActiveFocus(cfg, tasks, time.Now())
	for _, o := range cfg.Orders() {
		if !o.Enabled || o.Name == "" || (focus != nil && !slices.Contains(focus, o.Name)) {
			continue
		}
		group := "standing:" + o.Name
		var last, lastCreated time.Time
		var latest, before *queue.Task
		var runs []*queue.Task
		pending := false
		for _, t := range tasks {
			if t.Group != group {
				continue
			}
			if !t.Finished() {
				pending = true
				break
			}
			runs = append(runs, t)
			if t.Updated.After(last) {
				last = t.Updated
			}
			if t.Created.After(lastCreated) {
				lastCreated, latest, before = t.Created, t, latest
			} else if before == nil || t.Created.After(before.Created) {
				before = t
			}
		}
		// A tick that went well can ask for the next one straight away
		// ("now") or as soon as a task it submitted has finished. Two ticks
		// in a row asking for the same thing with the same progress are
		// stuck, not working: wait for the interval instead.
		follow := latest != nil && latest.Status == queue.StatusDone && latest.Next != "" && !stalled(before, latest)
		if pending {
			continue
		}
		// An order whose runs keep failing or making no progress, or whose
		// batches keep failing, waits longer each time (see Backoff), and
		// doesn't chain straight into the next run.
		_, batches := OrderTasks(tasks, group)
		if FailedInARow(batches) >= minBatchFailures {
			follow = false
		}
		if o.At == "" {
			o.IntervalMinutes = BackedOff(o.IntervalMinutes, runs, batches)
		}
		if !(follow || standingDue(o, last, lastCreated, time.Now())) {
			continue
		}
		kind := o.Kind
		if kind == "" {
			kind = queue.KindCommand
		}
		prompt := o.Prompt
		if prompt == "" {
			prompt = strings.Join(o.Command, " ")
		}
		t := &queue.Task{Title: "standing: " + o.Name, Prompt: prompt, Project: config.ExpandHome(o.Project), Kind: kind,
			Command: o.Command, Cloud: o.Cloud, Priority: o.Priority, Group: group, Source: group}
		if follow && latest.Next != "now" {
			t.WaitFor = latest.Next
		}
		if err := queue.Add(t); err != nil {
			w.logf("standing order %s: %v", o.Name, err)
			continue
		}
		w.logf("queued %s from standing order %s", t.ID, o.Name)
		added++
	}
	return added
}

// maxBackoff caps how long an order's interval grows while it fails.
const maxBackoff = 6 * time.Hour

// OrderTasks splits a standing order's finished tasks into its runs (the
// ticks themselves) and its batches (work the ticks submitted).
func OrderTasks(tasks []*queue.Task, group string) (runs, batches []*queue.Task) {
	for _, t := range tasks {
		if !t.Finished() {
			continue
		}
		switch {
		case t.Group == group:
			runs = append(runs, t)
		case t.Source == group:
			batches = append(batches, t)
		}
	}
	return runs, batches
}

// FailedInARow counts the tasks that failed in a row, latest first
// (cancelled ones don't count either way).
func FailedInARow(ts []*queue.Task) int {
	rs := append([]*queue.Task(nil), ts...)
	sort.Slice(rs, func(i, j int) bool { return rs[i].Created.After(rs[j].Created) })
	n := 0
	for _, t := range rs {
		if t.Status == queue.StatusCancelled {
			continue
		}
		if t.Status != queue.StatusFailed {
			break
		}
		n++
	}
	return n
}

// Backoff is how many times its interval a standing order waits before its
// next run: doubled for each of its latest runs in a row that failed or
// made no progress (the same backlog as the run before, or "progress":
// false, and no follow-up asked for), or for each of the batches it
// submitted that failed in a row, whichever is more; up to 32 times
// (BackedOff caps it at 6 hours); 1 once things go well. why says what
// went wrong.
func Backoff(runs, batches []*queue.Task) (int, string) {
	rs := append([]*queue.Task(nil), runs...)
	sort.Slice(rs, func(i, j int) bool { return rs[i].Created.After(rs[j].Created) })
	n, failed := 0, 0
	for i, t := range rs {
		if t.Status == queue.StatusCancelled {
			continue
		}
		// The same work left as last time, nothing chained: stuck, or (at 0)
		// nothing to do.
		stuck := t.Status == queue.StatusDone && t.Next == "" && (t.NoProgress || t.Backlog != nil &&
			i+1 < len(rs) && rs[i+1].Backlog != nil && *rs[i+1].Backlog == *t.Backlog)
		if t.Status != queue.StatusFailed && !stuck {
			break // a run that went well ends the streak
		}
		if t.Status == queue.StatusFailed {
			failed++
		}
		n++
	}
	if b := FailedInARow(batches); b >= minBatchFailures && b > n {
		return 1 << min(b, 5), commas(b) + " batches in a row failed"
	}
	if n == 0 {
		return 1, ""
	}
	why := commas(n) + " runs in a row made no progress"
	if failed == n {
		why = commas(n) + " runs in a row failed"
	}
	return 1 << min(n, 5), why
}

// minBatchFailures is how many submitted batches must fail in a row before
// an order stops chaining its next run and backs off: one failure may be
// bad luck, and the chore tries the batch again.
const minBatchFailures = 2

// BackedOff is an order's interval in minutes after Backoff, at most 6
// hours (or the interval itself, if longer).
func BackedOff(minutes float64, runs, batches []*queue.Task) float64 {
	f, _ := Backoff(runs, batches)
	return min(minutes*float64(f), max(maxBackoff.Minutes(), minutes))
}

// stalled reports whether a chained tick repeated the one before it: the
// same follow-up asked for and the same backlog reported.
func stalled(before, latest *queue.Task) bool {
	if before == nil || before.Status != queue.StatusDone || before.Next != latest.Next {
		return false
	}
	if before.Backlog == nil || latest.Backlog == nil {
		return before.Backlog == nil && latest.Backlog == nil
	}
	return *before.Backlog == *latest.Backlog
}

// standingDue reports whether a standing order should queue another task:
// with "at", once a day from that local time (a run already queued since
// then counts); otherwise when the last task finished an interval ago.
func standingDue(o config.StandingOrder, lastFinished, lastCreated, now time.Time) bool {
	if o.At != "" {
		at, err := time.ParseInLocation("15:04", o.At, now.Location())
		if err != nil {
			return false
		}
		today := time.Date(now.Year(), now.Month(), now.Day(), at.Hour(), at.Minute(), 0, 0, now.Location())
		return !now.Before(today) && lastCreated.Before(today)
	}
	return now.Sub(lastFinished).Minutes() >= o.IntervalMinutes
}

// finishSplit closes a split task when all its parts are finished.
func (w *Worker) finishSplit(t *queue.Task, byID map[string]*queue.Task) {
	var last *queue.Task
	var parts []*queue.Task
	for _, id := range t.Children {
		c := byID[id]
		if c == nil {
			continue
		}
		switch c.Status {
		case queue.StatusReview, queue.StatusDone:
			last = c
			parts = append(parts, c)
		case queue.StatusFailed, queue.StatusBlocked, queue.StatusCancelled:
			w.SetNote(t, queue.StatusFailed, "part "+c.ID+" ended "+c.Status+": "+c.Note)
			return
		default:
			return // still in progress
		}
	}
	queue.Update(t.ID, func(t *queue.Task) error {
		t.Status, t.Note = queue.StatusDone, "all parts finished"
		if last != nil && last.Branch != "" {
			t.Status, t.Branch, t.Base = queue.StatusReview, last.Branch, ""
			t.Result = "all parts finished; branch " + last.Branch + " has the combined work"
		}
		splitVerdict(t, parts)
		return nil
	})
	w.logf("split task %s finished", t.ID)
}

// splitVerdict sums up the parts: the task is only as trustworthy as its
// weakest part.
func splitVerdict(t *queue.Task, parts []*queue.Task) {
	t.Verdict, t.Confidence, t.Evidence = queue.VerdictAccepted, 1, nil
	for _, p := range parts {
		switch {
		case p.Verdict == queue.VerdictUncertain || p.Verdict == "":
			t.Verdict = queue.VerdictUncertain
		}
		c := p.Confidence
		if p.Verdict == "" {
			c = 0.4
		}
		t.Confidence = min(t.Confidence, c)
		t.Evidence = append(t.Evidence, fmt.Sprintf("part %s: %s (%.2f)", p.ID, cmp.Or(p.Verdict, "no verdict"), c))
	}
	if len(parts) == 0 {
		t.Verdict, t.Confidence = queue.VerdictUncertain, 0.4
	}
}

// unloadIfNeeded frees memory for whatever made the machine busy: once no
// local task runs, models this worker loaded are unloaded from Ollama.
func (w *Worker) unloadIfNeeded(m MachineState) {
	if !m.Busy || m.FreeMemory || len(w.Used) == 0 {
		return
	}
	for _, rt := range w.Running {
		if !rt.cloud && !rt.light {
			return // still stopping
		}
	}
	w.unloadModels(m.String())
}

// unloadModels unloads the local models this worker loaded.
func (w *Worker) unloadModels(why string) {
	for model := range w.Used {
		body, _ := json.Marshal(map[string]any{"model": model, "keep_alive": 0})
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, llm.OllamaURL()+"/api/generate", bytes.NewReader(body))
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
			w.logf("unloaded %s (%s)", model, why)
		}
		cancel()
		delete(w.Used, model)
	}
}

// ErrSkip aborts a task update without an error worth reporting.
var ErrSkip = errors.New("skipped")

// isTaskProcess checks that pid is really the task process for id, so a
// reused pid (after a reboot) is never adopted or signalled.
func processAlive(pid int) bool { return pid > 0 && syscall.Kill(pid, 0) == nil }

func isTaskProcess(pid int, id string) bool {
	if pid <= 0 || syscall.Kill(pid, 0) != nil {
		return false
	}
	out, err := exec.Command("ps", "-o", "command=", "-p", strconv.Itoa(pid)).Output()
	return err == nil && strings.Contains(string(out), "run-task "+id)
}

func ollamaUp() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, llm.OllamaURL()+"/api/tags", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}
