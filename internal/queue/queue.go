package queue

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/tools"
)

// The work queue: one JSON file per task in ~/.machinefriends/queue. The
// worker, task processes, the TUI and the CLI all read and change it, so
// every change happens under an exclusive lock (flock) and files are
// replaced atomically.

// Task statuses.
const (
	StatusQueued     = "queued"      // waiting to be scheduled (Note says why)
	StatusRunning    = "running"     // a task process is working on it
	StatusReview     = "review"      // finished with changes on a branch: a person decides
	StatusDone       = "done"        // finished (answer, or nothing to change)
	StatusFailed     = "failed"      // gave up; see attempts
	StatusCancelled  = "cancelled"   // stopped by a person
	StatusNeedsInput = "needs-input" // the model asked a question (Note)
	StatusSplit      = "split"       // broken into child tasks; done when they are
	StatusBlocked    = "blocked"     // no allowed model is strong enough
)

// Task kinds.
const (
	KindAgent   = "agent"   // coding work in a git worktree of the project
	KindChat    = "chat"    // a question; the answer is the result
	KindCommand = "command" // run a command (e.g. a chore's tick) when the machine is free
	KindData    = "data"    // work on input files (text or images); results are files
	KindLease   = "lease"   // a turn on the machine for another program's own GPU work
)

// Pipeline stages. A task (other than a command) goes through them in
// order, one task process per stage, so the worker can pick a fitting model
// for each: understand (write a contract), confirm (another model agrees it
// is the task), execute (do it), evaluate (another model judges the result
// against the contract; it may send it back to execute).
const (
	StageUnderstand = "understand"
	StageConfirm    = "confirm"
	StageExecute    = "execute"
	StageEvaluate   = "evaluate"
)

// Verdicts on a finished task.
const (
	VerdictAccepted  = "accepted"
	VerdictRejected  = "rejected"
	VerdictUncertain = "uncertain"
)

// Contract is what the understanding model says the task is. Every later
// stage works against it: the confirmer checks it, the executor produces its
// output, the evaluator judges the result by its success criteria.
type Contract struct {
	Goal    string   `json:"goal"`
	Output  string   `json:"output,omitempty"`  // what the result looks like
	Success []string `json:"success,omitempty"` // criteria the evaluator checks
	Needs   []string `json:"needs,omitempty"`   // capabilities, e.g. "vision"
	// Data tasks: "per_item" (one result per input file, with Fields) or
	// "whole" (one result from all inputs together).
	Mode   string            `json:"mode,omitempty"`
	Fields map[string]string `json:"fields,omitempty"` // per-item result fields: description, "a|b|c" or "number"
}

// Review is one evaluation of a result.
type Review struct {
	Model    string   `json:"model"`
	Verdict  string   `json:"verdict"` // accept, revise, reject
	Summary  string   `json:"summary,omitempty"`
	Problems []string `json:"problems,omitempty"`
}

type Attempt struct {
	Model   string         `json:"model"`
	Role    string         `json:"role,omitempty"`    // the stage this attempt ran
	Options map[string]any `json:"options,omitempty"` // sampling options it used
	Started time.Time      `json:"started"`
	Ended   time.Time      `json:"ended,omitempty"`
	Outcome string         `json:"outcome,omitempty"` // done, review, escalate, split, clarify, paused, stuck, failed, crashed, cancelled, budget
	Summary string         `json:"summary,omitempty"`
	InTok   int            `json:"in_tokens,omitempty"`
	OutTok  int            `json:"out_tokens,omitempty"`
	Cost    float64        `json:"cost,omitempty"`
}

type Progress struct {
	Turn    int       `json:"turn"`
	Action  string    `json:"action"`
	Tokens  int       `json:"tokens"`
	Updated time.Time `json:"updated"`
}

type Task struct {
	ID          string    `json:"id"`
	Title       string    `json:"title"`
	Prompt      string    `json:"prompt"`
	Project     string    `json:"project"` // absolute path
	Kind        string    `json:"kind"`
	Command     []string  `json:"command,omitempty"`
	Priority    int       `json:"priority"`
	Cloud       string    `json:"cloud,omitempty"` // "allow", "never", "" = project/global default
	Model       string    `json:"model,omitempty"` // pin to a model (spec name or model id)
	MinStrength int       `json:"min_strength,omitempty"`
	Assessed    bool      `json:"assessed,omitempty"`
	Status      string    `json:"status"`
	Note        string    `json:"note,omitempty"`
	Control     string    `json:"control,omitempty"` // "pause" or "cancel", read by the task process
	Parent      string    `json:"parent,omitempty"`
	Children    []string  `json:"children,omitempty"`
	Group       string    `json:"group,omitempty"`       // same prompt sent to several models
	After       string    `json:"after,omitempty"`       // a task that must finish first; its branch is this task's base
	Source      string    `json:"source,omitempty"`      // whose work it is, for fair shares: "standing:photos"; empty means its project
	WaitFor     string    `json:"wait_for,omitempty"`    // don't start before this task has finished, however it ended
	Backlog     *Backlog  `json:"backlog,omitempty"`     // what a command reported is left of its work
	Next        string    `json:"next,omitempty"`        // a command's request to its standing order: "now", or a task ID to run after
	NoProgress  bool      `json:"no_progress,omitempty"` // a command reported that it made no progress
	Lease       *Lease    `json:"lease,omitempty"`       // for KindLease
	Created     time.Time `json:"created"`
	Updated     time.Time `json:"updated"`
	PID         int       `json:"pid,omitempty"`
	Attempts    []Attempt `json:"attempts,omitempty"`
	Progress    Progress  `json:"progress"`
	Result      string    `json:"result,omitempty"`
	Branch      string    `json:"branch,omitempty"`
	Base        string    `json:"base,omitempty"`         // commit the branch started from
	CloudAfter  time.Time `json:"cloud_after,omitempty"`  // no cloud models before this (budget reached)
	CloudOKUSD  float64   `json:"cloud_ok_usd,omitempty"` // its own allowance for cloud models, apart from the daily budget (submit --ok)

	// The pipeline (see the Stage constants).
	Stage         string                    `json:"stage,omitempty"`
	Rigor         string                    `json:"rigor,omitempty"`    // "quick" skips confirm; "" or "standard"
	Settings      map[string]map[string]any `json:"settings,omitempty"` // per-role sampling options, e.g. execute: temperature
	Contract      *Contract                 `json:"contract,omitempty"`
	Understood    string                    `json:"understood_by,omitempty"`  // model that wrote the contract
	Confirmed     string                    `json:"confirmed_by,omitempty"`   // model that agreed with it
	Executor      string                    `json:"executed_by,omitempty"`    // model that produced the current result
	Rounds        map[string]int            `json:"rounds,omitempty"`         // retries per stage (confirm, revise)
	Feedback      string                    `json:"feedback,omitempty"`       // the evaluator's notes for the next execution
	Objection     string                    `json:"objection,omitempty"`      // why the confirmer disagreed with the last contract
	UnderstandMin int                       `json:"understand_min,omitempty"` // strength needed to write the contract
	Inputs        []string                  `json:"inputs,omitempty"`         // what was attached (copied to TaskDir/inputs)
	Schema        map[string]string         `json:"schema,omitempty"`         // per-item result fields given by the submitter
	Artifacts     []string                  `json:"artifacts,omitempty"`      // result files
	Judged        []string                  `json:"judged,omitempty"`         // models that evaluated the current result
	Passes        []string                  `json:"passes,omitempty"`         // models that did per-item passes (thorough: two)
	Decision      string                    `json:"decision,omitempty"`       // the submitter's judgement: good or bad (apply, discard, mark)
	Applied       time.Time                 `json:"applied,omitzero"`         // when apply ran (a data task's results handed to the project's apply command)
	AppliedCommit string                    `json:"applied_commit,omitempty"` // the commit auto-apply made in the project
	Reverted      string                    `json:"reverted,omitempty"`       // the commit that undid AppliedCommit
	Assumptions   []string                  `json:"assumptions,omitempty"`    // questions it went ahead without asking (see MayAssume)
	Checks        string                    `json:"checks,omitempty"`         // "passed", "none" (code tasks)
	Reviews       []Review                  `json:"reviews,omitempty"`
	Verdict       string                    `json:"verdict,omitempty"`
	Confidence    float64                   `json:"confidence,omitempty"`
	Evidence      []string                  `json:"evidence,omitempty"`
}

// MayAssume reports whether the task goes ahead with a cautious assumption
// instead of waiting for an answer to its first question: data tasks, and
// work queued by a standing order (a chore), except code changes.
func (t *Task) MayAssume() bool {
	return t.Kind == KindData || strings.HasPrefix(t.Source, "standing:") && t.Kind != KindAgent
}

// CurrentStage is the stage the task runs next.
func (t *Task) CurrentStage() string {
	switch {
	case t.Stage != "":
		return t.Stage
	case t.Kind == KindCommand || t.Assessed:
		return StageExecute
	}
	return StageUnderstand
}

func (t *Task) LastAttempt() *Attempt {
	if len(t.Attempts) == 0 {
		return nil
	}
	return &t.Attempts[len(t.Attempts)-1]
}

func (t *Task) Cost() float64 {
	c := 0.0
	for _, a := range t.Attempts {
		c += a.Cost
	}
	return c
}

// Finished reports whether the task needs no more scheduling.
// MaxInputBytes limits the input files of one data task.
const MaxInputBytes = 2 << 30

// Lease is a turn on the machine for a program MachineFriends doesn't run
// itself (`machinefriends lease -- CMD`): the worker grants it like a local
// task, the lease process runs CMD, and the turn ends when that exits.
type Lease struct {
	MemoryBytes int64     `json:"memory_bytes,omitempty"` // memory CMD expects to use
	Minutes     float64   `json:"minutes"`                // CMD is stopped after this long
	Now         bool      `json:"now,omitempty"`          // don't wait for the person to step away
	ClientPID   int       `json:"client_pid"`             // the lease process, watched by the worker
	Granted     time.Time `json:"granted,omitempty"`
}

// Backlog is how much work a recurring command says it has left.
type Backlog struct {
	Remaining int    `json:"remaining"`
	Done      int    `json:"done,omitempty"`
	Unit      string `json:"unit,omitempty"` // "photos", "files"
}

// SourceOf names whose work a task is: its Source, or else its project.
// The worker shares machine time fairly between sources.
func SourceOf(t *Task) string {
	if t.Source != "" {
		return t.Source
	}
	if strings.HasPrefix(t.Group, "standing:") { // queued before tasks had a source
		return t.Group
	}
	return "project:" + t.Project
}

func (t *Task) Finished() bool {
	switch t.Status {
	case StatusReview, StatusDone, StatusFailed, StatusCancelled:
		return true
	}
	return false
}

func queueDir() string             { return filepath.Join(config.Home(), "queue") }
func TaskDir(id string) string     { return filepath.Join(config.Home(), "tasks", id) }
func taskFile(id string) string    { return filepath.Join(queueDir(), id+".json") }
func TaskLog(id string) string     { return filepath.Join(TaskDir(id), "log.txt") }
func WorktreeDir(id string) string { return filepath.Join(TaskDir(id), "worktree") }

// CacheDir is the task's own build caches (Go's, XDG_CACHE_HOME), kept
// while its worktree is.
func CacheDir(id string) string { return filepath.Join(TaskDir(id), "cache") }

func NewTaskID() string {
	b := make([]byte, 2)
	rand.Read(b)
	return time.Now().Format("0102-150405") + "-" + hex.EncodeToString(b)
}

// WithLock runs fn while holding the queue's exclusive lock.
func WithLock(fn func() error) error {
	if err := os.MkdirAll(queueDir(), 0755); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(queueDir(), ".lock"), os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return fn()
}

func Read(id string) (*Task, error) {
	data, err := os.ReadFile(taskFile(id))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("no task %q", id)
		}
		return nil, err
	}
	var t Task
	if err := json.Unmarshal(data, &t); err != nil {
		return nil, fmt.Errorf("task %s: %w", id, err)
	}
	return &t, nil
}

func writeTask(t *Task) error {
	t.Updated = time.Now()
	data, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(taskFile(t.ID), data)
}

// Add stores a new task.
func Add(t *Task) error {
	if t.ID == "" {
		t.ID = NewTaskID()
	}
	if t.Kind == "" {
		t.Kind = KindAgent
	}
	if t.Status == "" {
		t.Status = StatusQueued
	}
	if t.Title == "" {
		t.Title = TitleFrom(t.Prompt)
	}
	t.Created = time.Now()
	return WithLock(func() error { return writeTask(t) })
}

// Update changes a task under the lock: fn gets the current version.
func Update(id string, fn func(t *Task) error) (*Task, error) {
	var out *Task
	err := WithLock(func() error {
		t, err := Read(id)
		if err != nil {
			return err
		}
		if err := fn(t); err != nil {
			return err
		}
		out = t
		return writeTask(t)
	})
	return out, err
}

// Find accepts a full ID or a unique suffix/prefix (IDs are long).
func Find(ref string) (*Task, error) {
	if t, err := Read(ref); err == nil {
		return t, nil
	}
	tasks, err := List()
	if err != nil {
		return nil, err
	}
	var match []*Task
	for _, t := range tasks {
		if strings.HasSuffix(t.ID, ref) || strings.HasPrefix(t.ID, ref) {
			match = append(match, t)
		}
	}
	switch len(match) {
	case 0:
		return nil, fmt.Errorf("no task %q", ref)
	case 1:
		return match[0], nil
	}
	return nil, fmt.Errorf("%q matches %d tasks; use more of the ID", ref, len(match))
}

// List returns all tasks, newest first.
func List() ([]*Task, error) {
	entries, err := os.ReadDir(queueDir())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []*Task
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".json") || strings.HasPrefix(name, ".") {
			continue
		}
		t, err := Read(strings.TrimSuffix(name, ".json"))
		if err == nil {
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out, nil
}

func TitleFrom(prompt string) string {
	s := strings.Join(strings.Fields(prompt), " ")
	if r := []rune(s); len(r) > 60 {
		s = string(r[:57]) + "..."
	}
	return s
}

// --- project settings ---

// ProjectConfig is an optional .machinefriends.json in a project's root.
type ProjectConfig struct {
	Cloud string   `json:"cloud,omitempty"` // "never" keeps the project's tasks on this machine
	Exec  []string `json:"exec,omitempty"`  // command prefixes tasks may run, e.g. "pnpm test"
	Model string   `json:"model,omitempty"` // default model spec for this project
	Test  string   `json:"test,omitempty"`  // checks a task must pass before it may finish
	// Network lets a task's commands (tests, builds) reach the internet,
	// e.g. to download dependencies. Off by default: only this machine.
	Network bool `json:"network,omitempty"`
	// Apply is the command `machinefriends apply` runs for the project's data
	// tasks, e.g. ["python3", "chore.py", "apply"]. It gets the results in
	// MF_RESULTS (results.jsonl) and decides itself what to do with them.
	Apply []string `json:"apply,omitempty"`
	// Setup runs once in each new task worktree before the model starts,
	// in the task's sandbox with the project's network setting, e.g.
	// "pnpm install --frozen-lockfile --offline". If it fails, the attempt
	// fails without calling a model.
	Setup        string  `json:"setup,omitempty"`
	SetupMinutes float64 `json:"setup_minutes,omitempty"` // limit for setup, default 10
	// SetupWritable are folders only the setup command may write to, on top
	// of the task's sandbox, e.g. ["~/Library/pnpm"] for pnpm's store. The
	// model's commands and the test check never get them: code a model wrote
	// must not change packages every project on the Mac installs.
	SetupWritable []string `json:"setup_writable,omitempty"`
	CheckMinutes  float64  `json:"check_minutes,omitempty"` // limit for the test check, default 2
	// PassEnv names environment variables the task's sandboxed commands get
	// on top of the short default list (PATH, HOME, LANG, Go's and
	// toolchains' settings...), e.g. ["NODE_OPTIONS"]. Everything else in the
	// worker's environment (tokens, cloud keys) is left out.
	PassEnv []string `json:"pass_env,omitempty"`
	// DenyPorts are ports on this machine the task's commands may not
	// connect to, on top of Ollama's and the config's sandbox_deny_ports,
	// e.g. a development database.
	DenyPorts []int `json:"deny_ports,omitempty"`
	// Readable are folders in the home folder the task's commands may read,
	// on top of the worktree and toolchains, e.g. ["~/.config/mytool"].
	Readable []string `json:"readable,omitempty"`
	// Writable are folders the task's commands (and the test check) may
	// write to, e.g. a cache a tool insists on. They are shared with
	// everything else that uses them, so a task's code can change them.
	Writable []string `json:"writable,omitempty"`
	// AutoApply lets the worker commit a code task's change to the project
	// without waiting for review, when the task is accepted, its checks
	// passed and its confidence is high enough. It never pushes. Absent:
	// every change waits for `machinefriends apply`.
	AutoApply *AutoApply `json:"auto_apply,omitempty"`
	// QuestionHours lets a code task that asked a question go ahead with a
	// cautious assumption after this many hours without an answer. 0: it
	// waits for the answer.
	QuestionHours float64 `json:"question_hours,omitempty"`
}

// AutoApply is a project's rule for committing changes by itself; {} takes
// the defaults.
type AutoApply struct {
	MinConfidence float64 `json:"min_confidence,omitempty"` // default 0.8
	Branch        string  `json:"branch,omitempty"`         // only while this branch is checked out
}

// Threshold is the confidence a change needs to be applied by itself.
func (a AutoApply) Threshold() float64 {
	if a.MinConfidence > 0 {
		return a.MinConfidence
	}
	return 0.8
}

// SetupWritablePaths are SetupWritable with ~ expanded. A relative path, or
// one that would open up the whole disk or home folder, is an error.
func (pc ProjectConfig) SetupWritablePaths() ([]string, error) {
	return config.ExpandFolders("setup_writable", pc.SetupWritable)
}

// ReadablePaths and WritablePaths are Readable and Writable, expanded the
// same way.
func (pc ProjectConfig) ReadablePaths() ([]string, error) {
	return config.ExpandFolders("readable", pc.Readable)
}

func (pc ProjectConfig) WritablePaths() ([]string, error) {
	return config.ExpandFolders("writable", pc.Writable)
}

// SetupTimeout is the time limit for the project's setup command.
func (pc ProjectConfig) SetupTimeout() time.Duration { return minutes(pc.SetupMinutes, 10) }

// CheckTimeout is the time limit for the test check before <done>.
func (pc ProjectConfig) CheckTimeout() time.Duration { return minutes(pc.CheckMinutes, 2) }

func minutes(m, def float64) time.Duration {
	if m <= 0 {
		m = def
	}
	return time.Duration(m * float64(time.Minute))
}

// TestCommand is what an unattended task must pass before <done> counts:
// the project's "test" setting, or go test for Go modules.
func (pc ProjectConfig) TestCommand(dir string) string {
	if pc.Test != "" {
		return pc.Test
	}
	if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
		return "go test ./..."
	}
	return ""
}

func LoadProjectConfig(dir string) ProjectConfig {
	var pc ProjectConfig
	if data, err := os.ReadFile(filepath.Join(dir, ".machinefriends.json")); err == nil {
		json.Unmarshal(data, &pc)
	}
	return pc
}

// Allowance is money a task may spend on cloud models apart from the daily
// budget: its own (submit --ok, ok ID), that of the task it is part of, or
// its standing order's (ok NAME), which all the order's tasks share.
type Allowance struct {
	ID    string  // who holds it: a task ID, or "standing:NAME"
	USD   float64 // 0: none
	Model string  // the model to work with while it lasts (a standing order's)
}

// AllowanceOf finds a task's allowance.
func AllowanceOf(t *Task, cfg config.Config) Allowance {
	for n, p := 0, t; p != nil && n < 10; n++ {
		if p.CloudOKUSD > 0 {
			return Allowance{ID: p.ID, USD: p.CloudOKUSD}
		}
		if p.Parent == "" {
			break
		}
		p, _ = Read(p.Parent)
	}
	if name, ok := strings.CutPrefix(SourceOf(t), "standing:"); ok {
		if o, ok := cfg.Order(name); ok && o.OKUSD > 0 && o.Enabled {
			return Allowance{ID: "standing:" + name, USD: o.OKUSD, Model: o.Model}
		}
	}
	return Allowance{}
}

// CloudAllowed decides whether a task may run on a cloud model: the task's
// own setting wins, then a project that keeps its data local, then an
// allowance (which says yes), then the project's setting, then the global
// default.
func CloudAllowed(t *Task, cfg config.Config) bool {
	if t.Kind == KindCommand {
		return false
	}
	project := LoadProjectConfig(t.Project).Cloud
	allowance := ""
	if AllowanceOf(t, cfg).USD > 0 && !isLocal(project) {
		allowance = "allow"
	}
	for _, v := range []string{t.Cloud, allowance, project, cfg.DefaultCloud} {
		switch v {
		case "never", "local", "local-only":
			return false
		case "allow", "ok", "cloud":
			return true
		}
	}
	return true
}

func isLocal(v string) bool { return v == "never" || v == "local" || v == "local-only" }

// GitRoot returns the top of the git repository containing dir.
func GitRoot(dir string) (string, error) {
	out, err := tools.RunGit(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", errors.New("not inside a git repository")
	}
	return strings.TrimSpace(out), nil
}

// Image file extensions vision models can take (after conversion).
var imageExts = map[string]bool{".jpg": true, ".jpeg": true, ".png": true, ".gif": true, ".webp": true, ".heic": true, ".heif": true, ".tif": true, ".tiff": true, ".bmp": true}

func IsImage(path string) bool { return imageExts[strings.ToLower(filepath.Ext(path))] }

func InputsDir(id string) string { return filepath.Join(TaskDir(id), "inputs") }
func OutDir(id string) string    { return filepath.Join(TaskDir(id), "out") }

// InputFiles lists a task's input files (relative to InputsDir), sorted,
// without hidden files.
func InputFiles(id string) []string {
	root := InputsDir(id)
	var out []string
	filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") && p != root {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.IsDir() {
			rel, _ := filepath.Rel(root, p)
			out = append(out, rel)
		}
		return nil
	})
	sort.Strings(out)
	return out
}

// NeedsVision reports whether the task's work involves looking at images.
func (t *Task) NeedsVision() bool {
	if t.Contract != nil {
		for _, n := range t.Contract.Needs {
			if strings.Contains(strings.ToLower(n), "vision") || strings.Contains(strings.ToLower(n), "image") {
				return true
			}
		}
	}
	if t.Kind == KindData {
		for _, f := range InputFiles(t.ID) {
			if IsImage(f) {
				return true
			}
		}
	}
	return false
}
