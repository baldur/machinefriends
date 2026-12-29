package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Bedrock support: a slot or queued task whose model is "bedrock:<model id>"
// talks to Amazon Bedrock's Converse API with the default AWS credentials.
// Every call is checked against a daily budget before it is made and
// recorded in a spend ledger after.

const BedrockPrefix = "bedrock:"

func IsBedrock(model string) bool { return strings.HasPrefix(model, BedrockPrefix) }

// Global configuration and state live in ~/.machinefriends (override with
// MF_HOME): config.json, the work queue, task folders, the spend ledger.
// Per-project state stays in the project's .mf/ folder.

func Home() string {
	if h := os.Getenv("MF_HOME"); h != "" {
		if abs, err := filepath.Abs(h); err == nil {
			return abs // task processes change directory; a relative path would move
		}
		return h
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".machinefriends")
}

// ModelSpec is one model the scheduler may use for queued work.
type ModelSpec struct {
	Name     string         `json:"name"`     // short name, e.g. "local-coder"
	Model    string         `json:"model"`    // Ollama name, or "bedrock:<model id>"
	Strength int            `json:"strength"` // capability rank, 1 (small) .. 5 (strongest)
	Ctx      int            `json:"ctx"`      // context window to use
	Options  map[string]any `json:"options,omitempty"`
	Family   string         `json:"family,omitempty"` // model family; guessed from the name if empty
	Vision   bool           `json:"vision,omitempty"` // can look at images
	// VisionOnly keeps a vision model for work with images, so it isn't
	// picked (and loaded) for plain text or code.
	VisionOnly bool `json:"vision_only,omitempty"`
	// Think sets a reasoning model's thinking for work done with this spec:
	// "" the model's own default, "off" (answer straight away: much
	// faster), "on", or a level the model offers ("low", "high"...;
	// `ollama show` lists them). Models that don't think ignore it.
	Think string `json:"think,omitempty"`
}

// ModelFamily is the family a model belongs to (qwen, mistral, openai,
// anthropic, llama...). Checking roles prefer a different family from the
// model whose work they check, so they don't share its blind spots.
func (m ModelSpec) ModelFamily() string {
	if m.Family != "" {
		return strings.ToLower(m.Family)
	}
	name := strings.ToLower(strings.TrimPrefix(m.Model, BedrockPrefix))
	if IsBedrock(m.Model) {
		for _, region := range []string{"eu.", "us.", "apac.", "global."} {
			name = strings.TrimPrefix(name, region)
		}
		if i := strings.IndexByte(name, '.'); i > 0 {
			return name[:i] // provider: qwen, mistral, openai, anthropic...
		}
	}
	end := strings.IndexFunc(name, func(r rune) bool { return r < 'a' || r > 'z' })
	if end > 0 {
		return name[:end]
	}
	return name
}

// RoleConfig holds a pipeline role's sampling options (temperature, top_p,
// ...), applied on top of the model's own options.
type RoleConfig struct {
	Options map[string]any `json:"options"`
	// Prefer lists models (config names) to use for this role first,
	// whenever one is usable for the task: strong enough, allowed (a
	// local-only task never gets a cloud model), within budget, not the
	// model whose work is being checked. Otherwise the usual choice applies.
	Prefer []string `json:"prefer,omitempty"`
}

// Cloud reports whether the model runs off this machine. Besides Bedrock,
// Ollama can serve hosted models (names ending in ":cloud" or "-cloud"):
// those go through the local Ollama but run on Ollama's servers, so they
// count as cloud for local-only tasks.
func (m ModelSpec) Cloud() bool { return IsRemote(m.Model) }

// IsRemote reports whether a model name refers to a model that runs off
// this machine.
func IsRemote(model string) bool {
	name := strings.ToLower(model)
	return IsBedrock(model) || strings.HasSuffix(name, ":cloud") || strings.HasSuffix(name, "-cloud")
}

// Price is USD per million tokens.
type Price struct {
	InputPerM  float64 `json:"input_per_m"`
	OutputPerM float64 `json:"output_per_m"`
	Estimate   bool    `json:"estimate,omitempty"` // not from the AWS price list; check it
}

type BusyConfig struct {
	PauseOnHeavyApps      bool     `json:"pause_on_heavy_apps"`
	HeavyApps             []string `json:"heavy_apps"`
	PauseWhenActive       bool     `json:"pause_when_active"`
	ActiveMinutes         float64  `json:"active_minutes"` // input within this many minutes = active
	PauseOnBattery        bool     `json:"pause_on_battery"`
	PauseOnMemoryPressure bool     `json:"pause_on_memory_pressure"`
}

type Config struct {
	Models  []ModelSpec `json:"models"`
	Bedrock struct {
		Region         string           `json:"region"`
		DailyBudgetUSD float64          `json:"daily_budget_usd"`
		MaxTokens      int              `json:"max_tokens"` // reply cap when a slot sets none
		Prices         map[string]Price `json:"prices"`
	} `json:"bedrock"`
	Busy     BusyConfig `json:"busy"`
	Overflow struct {
		QueueDepth     int     `json:"queue_depth"`      // queued tasks before overflowing to the cloud
		MaxWaitMinutes float64 `json:"max_wait_minutes"` // or a task waited this long
	} `json:"overflow"`
	Worker struct {
		PollSeconds   int `json:"poll_seconds"`
		LocalParallel int `json:"local_parallel"`
		CloudParallel int `json:"cloud_parallel"`
		MaxTurns      int `json:"max_turns"`
		TaskMinutes   int `json:"task_minutes"` // hard time limit per attempt
		MaxAttempts   int `json:"max_attempts"`
		MaxRevisions  int `json:"max_revisions"` // times an evaluator may send a result back
		// The chip's memory bandwidth in GB/s, to compare `usage` with; known
		// Apple chips are filled in, newer ones may need it.
		MemoryBandwidthGBs float64 `json:"memory_bandwidth_gbs,omitempty"`
		// NoNotifications turns off the macOS notification the worker shows
		// when something new needs you (see `machinefriends inbox`).
		NoNotifications bool `json:"no_notifications,omitempty"`
		// UnblockHours: a task queued by a standing order that has waited
		// this long for an answer, or been blocked, is cancelled so the
		// order carries on. 0 means 6; negative turns it off.
		UnblockHours float64 `json:"unblock_hours,omitempty"`
		// SummaryAt is when the daily summary notification is sent ("08:00"
		// by default; "off" turns it off): what each standing order got done
		// in the last 24 hours and what is stuck.
		SummaryAt string `json:"summary_at,omitempty"`
	} `json:"worker"`
	// Roles: sampling options per pipeline stage (understand, confirm,
	// execute, evaluate), optionally per task kind as "execute:chat".
	Roles        map[string]RoleConfig `json:"roles"`
	DefaultCloud string                `json:"default_cloud"` // "allow" or "never" for tasks that don't say
	// Sandbox runs a task's commands (tests, builds) under macOS's
	// sandbox-exec: writes only to the task's worktree and caches, no keys or
	// credentials, no network beyond this machine unless the project allows.
	Sandbox bool `json:"sandbox"`
	// SandboxDenyPorts are ports sandboxed commands may not connect to, on
	// this machine or elsewhere, on top of Ollama's (always), e.g. local
	// services with data a task shouldn't see.
	SandboxDenyPorts []int `json:"sandbox_deny_ports,omitempty"`
	// SandboxReadable are folders in the home folder every task's commands
	// may read, on top of the worktree and the usual toolchain folders, e.g.
	// a toolchain installed somewhere unusual.
	SandboxReadable []string        `json:"sandbox_readable,omitempty"`
	ExecAllow       []string        `json:"exec_allow"` // extra command prefixes unattended tasks may run
	Standing        []StandingOrder `json:"standing"`   // recurring work the worker queues by itself
	// Focus: only these standing orders run until it ends (see Focus).
	Focus *Focus `json:"focus,omitempty"`
}

// Focus narrows the standing orders to a few: the others queue nothing and
// their waiting tasks are held. Tasks submitted by hand and other programs'
// work run as usual. It ends at Ends, or, with Until "done", for each
// order once its goal is reached (all of them reached ends the focus).
type Focus struct {
	Orders []string  `json:"orders"`
	Until  string    `json:"until,omitempty"` // "done"
	Ends   time.Time `json:"ends,omitzero"`
}

// StandingOrder is recurring work: the worker queues a new task from it
// whenever the previous one has finished and the interval has passed (and,
// like any task, runs it only when the machine allows). Either inline:
//
//	{"name": "nightly-report", "project": "~/code/my-app",
//	 "command": ["./scripts/report.sh"], "interval_minutes": 1440, "enabled": true}
//
// or pointing at a chore, a project that describes itself in the "chore"
// block of its own .machinefriends.json (see ChoreManifest):
//
//	{"chore": "~/code/my-chores/photo-labels", "enabled": true}
type StandingOrder struct {
	Chore           string   `json:"chore,omitempty"` // a chore project; its manifest fills in the rest
	Name            string   `json:"name,omitempty"`
	Project         string   `json:"project,omitempty"`
	Kind            string   `json:"kind,omitempty"` // command (default), agent or chat
	Command         []string `json:"command,omitempty"`
	Prompt          string   `json:"prompt,omitempty"`
	Cloud           string   `json:"cloud,omitempty"` // commands always run locally
	IntervalMinutes float64  `json:"interval_minutes"`
	At              string   `json:"at,omitempty"` // "05:00": once a day from this local time (instead of the interval)
	Priority        int      `json:"priority"`     // negative = after everything else
	Enabled         bool     `json:"enabled"`
	Goal            string   `json:"goal,omitempty"`  // what it's working towards, e.g. "label every photo"
	Share           float64  `json:"share,omitempty"` // weight in the fair share of machine time (default 1)
	// ShareAuto: the share follows the machine time the order still needs,
	// so orders with a defined end finish at about the same time.
	ShareAuto bool `json:"share_auto,omitempty"`
	// Background: runs only when no other work wants the machine.
	Background bool `json:"background,omitempty"`
	// OKUSD: money of its own for cloud models, apart from the daily budget,
	// shared by every task the order queues; they use the cloud rather than
	// wait (machinefriends ok NAME 50). Model: the model they do the work
	// with while that lasts. Light: its own command is light enough to run
	// while you use the Mac (not on battery or under memory pressure).
	OKUSD float64 `json:"ok_usd,omitempty"`
	Model string  `json:"model,omitempty"`
	Light bool    `json:"light,omitempty"`

	Problem string `json:"-"` // why a chore couldn't be read (set by Orders)
}

// ChoreManifest is the "chore" block of a chore project's
// .machinefriends.json: everything the worker needs to run it, kept with
// the chore's code instead of in your config.
//
//	{"cloud": "never",
//	 "chore": {"name": "photo-labels", "command": ["python3", "chore.py", "tick"],
//	           "interval_minutes": 30, "priority": -5, "goal": "label every photo"}}
type ChoreManifest struct {
	Name            string   `json:"name"`
	Command         []string `json:"command"`
	IntervalMinutes float64  `json:"interval_minutes"`
	At              string   `json:"at,omitempty"`
	Priority        int      `json:"priority"`
	Goal            string   `json:"goal,omitempty"`
	Share           float64  `json:"share,omitempty"`
	Background      bool     `json:"background,omitempty"`
}

// ReadChore reads the chore manifest in dir/.machinefriends.json.
func ReadChore(dir string) (ChoreManifest, error) {
	var pc struct {
		Chore *ChoreManifest `json:"chore"`
	}
	path := filepath.Join(ExpandHome(dir), ".machinefriends.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return ChoreManifest{}, fmt.Errorf("no %s", path)
	}
	if err := json.Unmarshal(data, &pc); err != nil {
		return ChoreManifest{}, fmt.Errorf("%s: %w", path, err)
	}
	if pc.Chore == nil || len(pc.Chore.Command) == 0 {
		return ChoreManifest{}, fmt.Errorf("%s has no \"chore\" block with a command", path)
	}
	m := *pc.Chore
	if m.Name == "" {
		m.Name = filepath.Base(ExpandHome(dir))
	}
	return m, nil
}

// Orders are the standing orders with chores read from their manifests;
// what the config says (enabled, or an override such as a priority or
// interval) wins over the manifest. A chore that can't be read is kept,
// disabled, with its Problem set.
func (c Config) Orders() []StandingOrder {
	out := make([]StandingOrder, 0, len(c.Standing))
	for _, o := range c.Standing {
		if o.Chore == "" {
			out = append(out, o)
			continue
		}
		m, err := ReadChore(o.Chore)
		r := o
		r.Project = o.Chore
		if err != nil {
			if r.Name == "" {
				r.Name = filepath.Base(ExpandHome(o.Chore))
			}
			r.Enabled, r.Problem = false, err.Error()
			out = append(out, r)
			continue
		}
		if r.Name == "" {
			r.Name = m.Name
		}
		if len(r.Command) == 0 {
			r.Command = m.Command
		}
		if r.IntervalMinutes == 0 && r.At == "" {
			r.IntervalMinutes, r.At = m.IntervalMinutes, m.At
		}
		if r.Priority == 0 {
			r.Priority = m.Priority
		}
		if r.Goal == "" {
			r.Goal = m.Goal
		}
		if r.Share == 0 && !r.ShareAuto {
			r.Share = m.Share
		}
		r.Background = r.Background || m.Background
		out = append(out, r)
	}
	return out
}

// Order finds a standing order by name as config.json has it (what chore
// set changed, without reading the chore's own manifest).
func (c Config) Order(name string) (StandingOrder, bool) {
	for _, o := range c.Standing {
		if o.Name == name {
			return o, true
		}
	}
	return StandingOrder{}, false
}

// ExpandHome turns a leading ~ into the home folder.
func ExpandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, strings.TrimPrefix(p, "~"))
	}
	return p
}

// ExpandFolders expands ~ in a setting's list of folders. A relative path,
// or one that would open up the whole disk or home folder, is an error.
func ExpandFolders(key string, list []string) ([]string, error) {
	home, _ := os.UserHomeDir()
	var out []string
	for _, p := range list {
		abs := filepath.Clean(ExpandHome(p))
		switch {
		case !filepath.IsAbs(abs):
			return nil, fmt.Errorf("%s %q: use an absolute path or one starting with ~/", key, p)
		case abs == "/" || abs == home || abs == filepath.Dir(home) || abs == filepath.Join(home, "Library"):
			return nil, fmt.Errorf("%s %q: too wide; name the folder itself, e.g. ~/Library/pnpm", key, p)
		}
		out = append(out, abs)
	}
	return out, nil
}

func Default() Config {
	var c Config
	c.Models = []ModelSpec{
		{Name: "local-coder", Model: "qwen3-coder:30b", Strength: 2, Ctx: 32768},
		{Name: "local-big", Model: "qwen3-next:80b-a3b-instruct-q4_K_M", Strength: 3, Ctx: 32768},
		{Name: "local-vision", Model: "qwen2.5vl:32b", Strength: 2, Ctx: 16384, Vision: true, VisionOnly: true},
		{Name: "cloud-coder", Model: "bedrock:qwen.qwen3-coder-30b-a3b-v1:0", Strength: 2, Ctx: 32768},
		{Name: "cloud-gemma", Model: "bedrock:google.gemma-3-12b-it", Strength: 2, Ctx: 32768, Vision: true, VisionOnly: true},
		{Name: "cloud-ministral", Model: "bedrock:mistral.ministral-3-14b-instruct", Strength: 2, Ctx: 32768, Vision: true, VisionOnly: true},
		{Name: "cloud-next", Model: "bedrock:qwen.qwen3-next-80b-a3b", Strength: 3, Ctx: 32768},
		{Name: "cloud-devstral", Model: "bedrock:mistral.devstral-2-123b", Strength: 4, Ctx: 65536},
		// Amazon's open-weights reasoning model (1.1T parameters, mixture of
		// experts): only through the global profile, and it refuses
		// temperature. Its reasoning counts as output, hence the longer reply.
		{Name: "cloud-ergo", Model: "bedrock:global.amazon.ergo-1.0", Strength: 4, Ctx: 65536,
			Options: map[string]any{"num_predict": 8192}},
		{Name: "cloud-sonnet", Model: "bedrock:anthropic.claude-3-5-sonnet-20241022-v2:0", Strength: 5, Ctx: 200000},
		// Claude models are left out: on Bedrock they need Anthropic's use-case
		// form approved first. Their prices stay below for anyone who adds them.
	}
	c.Bedrock.Region = "eu-west-1"
	c.Bedrock.DailyBudgetUSD = 2.00
	c.Bedrock.MaxTokens = 4096
	c.Bedrock.Prices = map[string]Price{
		// From the AWS Price List API, eu-west-1, on-demand (2026-12-05).
		"qwen.qwen3-coder-30b-a3b-v1:0":    {0.18, 0.70, false},
		"openai.gpt-oss-120b-1:0":          {0.18, 0.70, false},
		"openai.gpt-oss-20b-1:0":           {0.08, 0.23, false},
		"mistral.devstral-2-123b":          {0.48, 2.40, false},
		"zai.glm-4.7-flash":                {0.08, 0.48, false},
		"minimax.minimax-m2.5":             {0.36, 1.44, false},
		"global.amazon.ergo-1.0":           {1.10, 3.30, false},
		"google.gemma-3-12b-it":            {0.11, 0.34, false},
		"mistral.ministral-3-14b-instruct": {0.23, 0.23, false},
		// Not in the price list API yet: a conservative estimate.
		"qwen.qwen3-next-80b-a3b": {0.50, 2.00, true},
		// Anthropic models are sold through AWS Marketplace and missing from
		// the price list API: conservative estimates, check your bill.
		"eu.anthropic.claude-haiku-4-5-20251001-v1:0": {1.10, 5.50, true},
		"eu.anthropic.claude-sonnet-4-6":              {3.30, 16.50, true},
		"anthropic.claude-3-5-sonnet-20241022-v2:0":   {3.00, 15.00, true},
	}
	c.Busy = BusyConfig{
		PauseOnHeavyApps: true,
		HeavyApps: []string{"Final Cut Pro", "DaVinci Resolve", "Adobe Premiere Pro", "Adobe After Effects",
			"Logic Pro", "Blender", "Motion", "Compressor", "Cinema 4D", "Unreal Editor"},
		PauseWhenActive:       true,
		ActiveMinutes:         5,
		PauseOnBattery:        true,
		PauseOnMemoryPressure: true,
	}
	c.Overflow.QueueDepth = 3
	c.Overflow.MaxWaitMinutes = 30
	c.Worker.PollSeconds = 10
	c.Worker.LocalParallel = 1
	c.Worker.CloudParallel = 2
	c.Worker.MaxTurns = 30
	c.Worker.TaskMinutes = 60
	c.Worker.MaxAttempts = 4
	c.Worker.MaxRevisions = 2
	c.Roles = map[string]RoleConfig{
		"understand":   {Options: map[string]any{"temperature": 0.2}},                                 // read carefully, don't invent
		"confirm":      {Options: map[string]any{"temperature": 0.1}},                                 // a strict second opinion
		"execute":      {Options: map[string]any{"temperature": 0.3}},                                 // some freedom, still precise
		"execute:chat": {Options: map[string]any{"temperature": 0.7}},                                 // answers and writing
		"evaluate":     {Options: map[string]any{"temperature": 0.0}, Prefer: []string{"cloud-ergo"}}, // judge consistently, with Ergo when allowed
	}
	c.DefaultCloud = "allow"
	c.Sandbox = true
	return c
}

func Path() string { return filepath.Join(Home(), "config.json") }

// Load reads config.json, writing the defaults on first use. Fields
// missing from the file keep their defaults.
func Load() (Config, error) {
	c := Default()
	data, err := os.ReadFile(Path())
	if os.IsNotExist(err) {
		return c, Save(c)
	}
	if err != nil {
		return c, err
	}
	// A list in the file replaces the default one. Unmarshalling into the
	// default list would reuse its entries, so a field the file leaves out
	// (say "vision": false, which isn't written) would keep the value of
	// the default model at the same place.
	defaults := c
	c.Models, c.Standing = nil, nil
	if err := json.Unmarshal(data, &c); err != nil {
		return Default(), fmt.Errorf("%s: %w", Path(), err)
	}
	if c.Models == nil {
		c.Models = defaults.Models
	}
	if c.Standing == nil {
		c.Standing = defaults.Standing
	}
	return c, nil
}

func Save(c Config) error {
	if err := os.MkdirAll(Home(), 0755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(Path(), data)
}

func (c Config) Spec(name string) (ModelSpec, bool) {
	for _, m := range c.Models {
		if strings.EqualFold(m.Name, name) || m.Model == name {
			return m, true
		}
	}
	return ModelSpec{}, false
}

// RolePrefer is the list of preferred models for a role and task kind.
func (c Config) RolePrefer(role, kind string) []string {
	if p := c.Roles[role+":"+kind].Prefer; len(p) > 0 {
		return p
	}
	return c.Roles[role].Prefer
}

// RoleOptions are the sampling options for a role and task kind: the
// role's, then the role-and-kind's ("execute:chat") on top.
func (c Config) RoleOptions(role, kind string) map[string]any {
	out := map[string]any{}
	for _, key := range []string{role, role + ":" + kind} {
		for k, v := range c.Roles[key].Options {
			out[k] = v
		}
	}
	return out
}

// UnblockAfter is how long a standing order's task may wait for an answer
// or stay blocked before it is cancelled; 0 means never.
func (c Config) UnblockAfter() time.Duration {
	switch h := c.Worker.UnblockHours; {
	case h < 0:
		return 0
	case h == 0:
		return 6 * time.Hour
	default:
		return time.Duration(h * float64(time.Hour))
	}
}

// SummaryTime is today's time for the daily summary, or false when it is
// turned off.
func (c Config) SummaryTime(now time.Time) (time.Time, bool) {
	at := c.Worker.SummaryAt
	if at == "off" {
		return time.Time{}, false
	}
	t, err := time.ParseInLocation("15:04", at, now.Location())
	if err != nil {
		t, _ = time.ParseInLocation("15:04", "08:00", now.Location())
	}
	y, m, d := now.Date()
	return time.Date(y, m, d, t.Hour(), t.Minute(), 0, 0, now.Location()), true
}

func (c Config) MaxStrength() int {
	n := 0
	for _, m := range c.Models {
		n = max(n, m.Strength)
	}
	return n
}

// Price returns the price of a Bedrock model; unknown models are priced
// like the most expensive known one so the budget stays safe.
func (c Config) Price(modelID string) Price {
	if p, ok := c.Bedrock.Prices[modelID]; ok {
		return p
	}
	worst := Price{3.30, 16.50, true}
	for _, p := range c.Bedrock.Prices {
		if p.OutputPerM > worst.OutputPerM {
			worst = p
		}
	}
	worst.Estimate = true
	return worst
}

// SortedModels returns the pool cheapest-first within each strength.
func (c Config) SortedModels() []ModelSpec {
	out := append([]ModelSpec(nil), c.Models...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Strength < out[j].Strength })
	return out
}

// WriteFileAtomic writes via a temporary file and rename, so readers never
// see half a file.
func WriteFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Cost is the price of a call with in input and out output tokens.
func (p Price) Cost(in, out int) float64 {
	return float64(in)*p.InputPerM/1e6 + float64(out)*p.OutputPerM/1e6
}
