package worker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/llm"
	"github.com/baldur/machinefriends/internal/queue"
)

// Capabilities is what MachineFriends offers other programs on this Mac
// (`machinefriends capabilities --json`, and capabilities.json, which the
// worker rewrites with every heartbeat). Its shape is part of the client
// contract (docs/clients.md): fields are only added within a major
// ContractVersion.
type Capabilities struct {
	Version         string            `json:"version"`
	ContractVersion string            `json:"contract_version"`
	Written         time.Time         `json:"written"`
	Worker          WorkerCaps        `json:"worker"`
	TaskKinds       []string          `json:"task_kinds"`
	Inputs          []string          `json:"inputs"`
	SchemaFeatures  []string          `json:"schema_features"`
	Features        []string          `json:"features"`
	Models          []ModelCaps       `json:"models"`
	MaxStrength     map[string]int    `json:"max_strength"`
	Privacy         PrivacyCaps       `json:"privacy"`
	Cloud           CloudCaps         `json:"cloud"`
	Limits          LimitCaps         `json:"limits"`
	Memory          MemoryCaps        `json:"memory"`
	Commands        map[string]string `json:"commands"`
}

type WorkerCaps struct {
	Installed      bool       `json:"installed"` // starts at login (worker install)
	Running        bool       `json:"running"`   // a fresh heartbeat from a live process
	Heartbeat      *time.Time `json:"heartbeat,omitempty"`
	MachineFreeNow bool       `json:"machine_free_now"` // local work would start now
	BusyReasons    []string   `json:"busy_reasons,omitempty"`
	LastFree       *time.Time `json:"last_free,omitempty"` // within the last day
	Queued         int        `json:"queued"`
	RunningTasks   int        `json:"running_tasks"`
}

type ModelCaps struct {
	Name       string   `json:"name"`
	Model      string   `json:"model"`
	Strength   int      `json:"strength"`
	Local      bool     `json:"local"`
	Vision     bool     `json:"vision"`
	VisionOnly bool     `json:"vision_only,omitempty"`
	Preferred  []string `json:"preferred_for,omitempty"` // roles that pick it first
}

type PrivacyCaps struct {
	LocalOnlyEnforced bool   `json:"local_only_enforced"`
	LocalOnlyFlag     string `json:"local_only_flag"`
	NetworkListener   bool   `json:"network_listener"`
}

type CloudCaps struct {
	Configured    bool    `json:"configured"`
	BudgetUSD     float64 `json:"budget_usd_today"`
	SpentUSDToday float64 `json:"spent_usd_today"`
}

type LimitCaps struct {
	TaskMinutes    int   `json:"task_minutes"`
	MaxInputs      *int  `json:"max_inputs"` // null: no limit on the number of input files
	MaxInputBytes  int64 `json:"max_input_bytes"`
	MaxItemChars   int   `json:"max_item_chars"`   // text per item sent to a model
	MaxWholeChars  int   `json:"max_whole_chars"`  // text of all inputs of a "whole" task
	MaxWholeImages int   `json:"max_whole_images"` // images of a "whole" task
	ImageMaxSide   int   `json:"image_max_side"`   // images are scaled down to this
}

type MemoryCaps struct {
	TotalBytes int64 `json:"total_bytes"`
	FreeBytes  int64 `json:"free_bytes"`
}

func capsPath() string { return filepath.Join(config.Home(), "capabilities.json") }

// BuildCapabilities describes this installation. st and alive are the
// worker's last state; lastFree is when the machine was last free (zero if
// unknown).
func BuildCapabilities(cfg config.Config, st WorkerState, alive bool, lastFree time.Time) Capabilities {
	c := Capabilities{
		Version: config.Version, ContractVersion: config.ContractVersion, Written: time.Now(),
		TaskKinds:      []string{"code", "chat", "data_per_item", "data_whole"},
		Inputs:         []string{"text", "image"},
		SchemaFeatures: []string{"enum", "number", "description"},
		Features:       []string{"lease", "wait", "local_only", "after", "priority", "source"},
		MaxStrength:    map[string]int{"local": 0, "any": 0},
		Privacy:        PrivacyCaps{LocalOnlyEnforced: true, LocalOnlyFlag: "--local-only", NetworkListener: false},
		Cloud:          CloudCaps{BudgetUSD: cfg.Bedrock.DailyBudgetUSD, SpentUSDToday: llm.SpentToday()},
		Limits: LimitCaps{TaskMinutes: cfg.Worker.TaskMinutes, MaxInputBytes: queue.MaxInputBytes, MaxItemChars: maxItemChars,
			MaxWholeChars: maxWholeChars, MaxWholeImages: maxWholeImgs, ImageMaxSide: imageMaxSide},
		Memory: MemoryCaps{TotalBytes: sysInt("hw.memsize"), FreeBytes: freeMemory()},
		Commands: map[string]string{
			"capabilities": "machinefriends capabilities --json",
			"submit":       "machinefriends submit --json [--wait] [--local-only] [--kind chat|data] ...",
			"show":         "machinefriends show ID --json",
			"wait":         "machinefriends wait ID --json [--timeout MIN]",
			"lease":        "machinefriends lease [--memory 8G] [--minutes 30] [--now] -- CMD ...",
		},
	}
	_, err := os.Stat(config.LaunchAgentPath())
	c.Worker = WorkerCaps{Installed: err == nil, Running: alive, Queued: 0}
	if alive {
		hb := st.Heartbeat
		c.Worker.Heartbeat = &hb
		c.Worker.MachineFreeNow = !st.Machine.Busy
		c.Worker.BusyReasons = st.Machine.Reasons
		c.Worker.RunningTasks = len(st.Running)
	}
	if !lastFree.IsZero() {
		c.Worker.LastFree = &lastFree
	}
	if tasks, err := queue.List(); err == nil {
		for _, t := range tasks {
			if t.Status == queue.StatusQueued {
				c.Worker.Queued++
			}
		}
	}
	for _, s := range cfg.SortedModels() {
		m := ModelCaps{Name: s.Name, Model: s.Model, Strength: s.Strength, Local: !s.Cloud(), Vision: s.Vision, VisionOnly: s.VisionOnly}
		for role, rc := range cfg.Roles {
			if slices.Contains(rc.Prefer, s.Name) {
				m.Preferred = append(m.Preferred, role)
			}
		}
		slices.Sort(m.Preferred)
		c.Models = append(c.Models, m)
		c.MaxStrength["any"] = max(c.MaxStrength["any"], s.Strength)
		if m.Local {
			c.MaxStrength["local"] = max(c.MaxStrength["local"], s.Strength)
		} else {
			c.Cloud.Configured = true
		}
	}
	return c
}

// writeCapabilities refreshes capabilities.json; called with every heartbeat
// so a client can tell a stale file (a stopped worker) by `written`.
func (w *Worker) writeCapabilities(cfg config.Config, st WorkerState) {
	if data, err := json.MarshalIndent(BuildCapabilities(cfg, st, true, w.lastFree), "", "  "); err == nil {
		config.WriteFileAtomic(capsPath(), data)
	}
}

// LastFree is when the machine was last free according to the samples of
// the last day (zero if never).
func LastFree(now time.Time) time.Time {
	var last time.Time
	for _, s := range ReadSamples(now.Add(-24*time.Hour), now) {
		if s.Free && s.At.After(last) {
			last = s.At
		}
	}
	return last
}
