package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// EnsureStateDir creates the state directory with a .gitignore that ignores
// everything in it, so it never shows up in the user's git status.
func EnsureStateDir() error {
	if err := os.MkdirAll(StateDir, 0755); err != nil {
		return err
	}
	gi := filepath.Join(StateDir, ".gitignore")
	if _, err := os.Stat(gi); os.IsNotExist(err) {
		os.WriteFile(gi, []byte("*\n"), 0644)
	}
	return nil
}

var logMu sync.Mutex

// LogEvent appends one JSON line to the history log.
func LogEvent(entry map[string]any) {
	logMu.Lock()
	defer logMu.Unlock()
	if err := EnsureStateDir(); err != nil {
		return
	}
	f, err := os.OpenFile(filepath.Join(StateDir, "history"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return
	}
	defer f.Close()
	entry["timestamp"] = time.Now().Format(time.RFC3339)
	if b, err := json.Marshal(entry); err == nil {
		f.Write(append(b, '\n'))
	}
}

const (
	StateDir = ".mf"
	// Version is MachineFriends' version; ContractVersion is the version of
	// the contract with client programs (docs/clients.md): the capabilities
	// JSON, submit/show/lease output and exit codes. A client may rely on
	// fields of the same major contract version.
	Version         = "0.14.0"
	ContractVersion = "1.0.0"
	SessionPath     = ".mf/session.json"
)

// AgentLabel is the worker's LaunchAgent; LaunchAgentPath is its plist,
// present once `machinefriends worker install` has run.
const AgentLabel = "com.machinefriends.worker"

func LaunchAgentPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", AgentLabel+".plist")
}
