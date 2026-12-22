package worker

import (
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/baldur/machinefriends/internal/config"
)

// MachineState says whether local model work should run now. The checks are
// macOS ones (ps, ioreg, pmset, sysctl) and need no special rights.
type MachineState struct {
	Busy           bool     `json:"busy"`
	Reasons        []string `json:"reasons,omitempty"`
	HeavyApps      []string `json:"heavy_apps,omitempty"`
	IdleSeconds    float64  `json:"idle_seconds"`
	OnBattery      bool     `json:"on_battery"`
	MemoryPressure int      `json:"memory_pressure"` // 1 normal, 2 warning, 4 critical
	// FreeMemory is true when the busy reasons leave room for a model to
	// stay loaded (only "you're active"); heavy apps or memory pressure mean
	// the model should be unloaded too.
	FreeMemory bool `json:"-"`
}

// sysOutput runs a system command; tests replace it.
var sysOutput = func(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).Output()
	return string(out), err
}

var reIdle = regexp.MustCompile(`"HIDIdleTime" = (\d+)`)

func SampleMachine(cfg config.BusyConfig) MachineState {
	var st MachineState
	st.IdleSeconds = -1
	st.FreeMemory = true

	if out, err := sysOutput("ps", "-axo", "comm="); err == nil {
		seen := map[string]bool{}
		for _, line := range strings.Split(out, "\n") {
			name := filepath.Base(strings.TrimSpace(line))
			for _, app := range cfg.HeavyApps {
				if app != "" && strings.HasPrefix(strings.ToLower(name), strings.ToLower(app)) && !seen[app] {
					seen[app] = true
					st.HeavyApps = append(st.HeavyApps, app)
				}
			}
		}
	}
	if out, err := sysOutput("ioreg", "-c", "IOHIDSystem"); err == nil {
		if m := reIdle.FindStringSubmatch(out); m != nil {
			if ns, err := strconv.ParseFloat(m[1], 64); err == nil {
				st.IdleSeconds = ns / 1e9
			}
		}
	}
	if out, err := sysOutput("pmset", "-g", "batt"); err == nil {
		st.OnBattery = strings.Contains(out, "'Battery Power'")
	}
	st.MemoryPressure = 1
	if out, err := sysOutput("sysctl", "-n", "kern.memorystatus_vm_pressure_level"); err == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(out)); err == nil {
			st.MemoryPressure = n
		}
	}

	if cfg.PauseOnHeavyApps && len(st.HeavyApps) > 0 {
		st.Reasons = append(st.Reasons, "running "+strings.Join(st.HeavyApps, ", "))
		st.FreeMemory = false
	}
	if cfg.PauseWhenActive && st.IdleSeconds >= 0 && st.IdleSeconds < cfg.ActiveMinutes*60 {
		st.Reasons = append(st.Reasons, inUse)
	}
	if cfg.PauseOnBattery && st.OnBattery {
		st.Reasons = append(st.Reasons, "on battery")
	}
	if cfg.PauseOnMemoryPressure && st.MemoryPressure >= 2 {
		st.Reasons = append(st.Reasons, "memory pressure")
		st.FreeMemory = false
	}
	st.Busy = len(st.Reasons) > 0
	return st
}

// OnlyInUse reports whether the only thing keeping the Mac busy is that
// someone is using it (no heavy app, battery or memory pressure).
const inUse = "you're using the computer"

func (st MachineState) OnlyInUse() bool {
	return st.Busy && len(st.Reasons) == 1 && st.Reasons[0] == inUse
}

func (st MachineState) String() string {
	if !st.Busy {
		return "free"
	}
	return "busy: " + strings.Join(st.Reasons, "; ")
}
