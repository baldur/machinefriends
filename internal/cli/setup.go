package cli

import (
	"errors"
	"fmt"
	"html"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/ui"
	"github.com/baldur/machinefriends/internal/worker"
)

const agentLabel = "com.machinefriends.worker"

func launchAgentPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", agentLabel+".plist")
}

// launchAgent is the LaunchAgent that keeps the worker running from login:
// in the background, restarted if it stops, with Homebrew's tools on PATH
// (ollama, git, the AWS CLI) since launchd starts with a bare one.
func launchAgent(binary, home, mfHome string) string {
	path := strings.Join([]string{filepath.Dir(binary), "/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"}, ":")
	esc := html.EscapeString
	env := fmt.Sprintf("\t\t<key>PATH</key>\n\t\t<string>%s</string>\n", esc(path))
	if os.Getenv("MF_HOME") != "" {
		env += fmt.Sprintf("\t\t<key>MF_HOME</key>\n\t\t<string>%s</string>\n", esc(mfHome))
	}
	log := filepath.Join(mfHome, "worker.out.log")
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>` + agentLabel + `</string>
	<key>ProgramArguments</key>
	<array>
		<string>` + esc(binary) + `</string>
		<string>worker</string>
	</array>
	<key>EnvironmentVariables</key>
	<dict>
` + env + `	</dict>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>ThrottleInterval</key>
	<integer>60</integer>
	<key>WorkingDirectory</key>
	<string>` + esc(home) + `</string>
	<key>StandardOutPath</key>
	<string>` + esc(log) + `</string>
	<key>StandardErrorPath</key>
	<string>` + esc(log) + `</string>
</dict>
</plist>
`
}

func launchctl(args ...string) error {
	out, err := exec.Command("launchctl", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("launchctl %s: %s", strings.Join(args, " "), strings.TrimSpace(string(out)))
	}
	return nil
}

func domain() string { return "gui/" + strconv.Itoa(os.Getuid()) }

func cliWorker(args []string) error {
	sub := ""
	if len(args) > 0 {
		sub = args[0]
	}
	switch sub {
	case "", "--once":
		return worker.RunWorker(sub == "--once")
	case "install":
		bin, err := os.Executable()
		if err != nil {
			return err
		}
		bin, _ = filepath.EvalSymlinks(bin)
		home, _ := os.UserHomeDir()
		plist := launchAgent(bin, home, config.Home())
		if len(args) > 1 && args[1] == "--print" {
			fmt.Print(plist)
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(launchAgentPath()), 0755); err != nil {
			return err
		}
		if err := os.MkdirAll(config.Home(), 0755); err != nil {
			return err
		}
		if err := config.WriteFileAtomic(launchAgentPath(), []byte(plist)); err != nil {
			return err
		}
		launchctl("bootout", domain()+"/"+agentLabel) // not loaded yet is fine
		if err := launchctl("bootstrap", domain(), launchAgentPath()); err != nil {
			return err
		}
		ui.Say("installed %s\nthe worker runs %s in the background from now on, and at every login\ncheck on it with: machinefriends status\n", launchAgentPath(), bin)
		return nil
	case "uninstall":
		launchctl("bootout", domain()+"/"+agentLabel)
		if err := os.Remove(launchAgentPath()); err != nil && !os.IsNotExist(err) {
			return err
		}
		ui.Say("the worker no longer starts at login (queued tasks stay queued)\n")
		return nil
	case "restart":
		if _, err := os.Stat(launchAgentPath()); err != nil {
			return errors.New("no LaunchAgent installed: machinefriends worker install")
		}
		if err := launchctl("kickstart", "-k", domain()+"/"+agentLabel); err != nil {
			return err
		}
		ui.Say("worker restarted\n")
		return nil
	}
	return fmt.Errorf("worker [--once | install [--print] | uninstall | restart], got %q", sub)
}

// Chore manages standing orders that point at chore projects.
func Chore(args []string) error {
	if len(args) == 0 {
		args = []string{"list"}
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	switch args[0] {
	case "list":
		orders := cfg.Orders()
		if len(orders) == 0 {
			ui.Say("no chores or standing orders yet: machinefriends chore add PATH\n")
		}
		tasks, _ := queue.List()
		lastRun := map[string]time.Time{}
		for _, t := range tasks {
			if t.Group != "" && t.Finished() && t.Updated.After(lastRun[t.Group]) {
				lastRun[t.Group] = t.Updated
			}
		}
		for _, o := range orders {
			state := "on"
			if !o.Enabled {
				state = "off"
			}
			from := "inline in config.json"
			if o.Chore != "" {
				from = o.Chore
			}
			last := "never run"
			if at, ok := lastRun["standing:"+o.Name]; ok {
				last = "last run " + When(at)
			}
			ui.Say("%-16s %-3s %s  %s  (%s)\n", o.Name, state, schedule(o), last, from)
			if o.Problem != "" {
				ui.Say("                 ! %s\n", o.Problem)
			} else if o.Goal != "" {
				ui.Say("                 goal: %s\n", o.Goal)
			}
		}
		return nil
	case "add":
		if len(args) < 2 {
			return errors.New("chore add PATH [--off]")
		}
		abs, err := filepath.Abs(config.ExpandHome(args[1]))
		if err != nil {
			return err
		}
		m, err := config.ReadChore(abs)
		if err != nil {
			return err
		}
		for _, o := range cfg.Orders() {
			if o.Name == m.Name {
				return fmt.Errorf("there is already a standing order called %q", m.Name)
			}
		}
		on := !(len(args) > 2 && args[2] == "--off")
		// The name is kept here too, so the order can still be managed if
		// the chore's manifest goes missing.
		cfg.Standing = append(cfg.Standing, config.StandingOrder{Chore: shortHome(abs), Name: m.Name, Enabled: on})
		if err := config.Save(cfg); err != nil {
			return err
		}
		ui.Say("added chore %s (%s, %s)\nthe worker picks it up within a minute; machinefriends status shows how it's doing\n",
			m.Name, schedule(config.StandingOrder{IntervalMinutes: m.IntervalMinutes, At: m.At}), map[bool]string{true: "on", false: "off"}[on])
		return nil
	case "on", "off", "remove":
		if len(args) < 2 {
			return fmt.Errorf("chore %s NAME", args[0])
		}
		orders := cfg.Orders()
		for i, o := range orders {
			if o.Name != args[1] {
				continue
			}
			switch args[0] {
			case "remove":
				cfg.Standing = append(cfg.Standing[:i], cfg.Standing[i+1:]...)
			default:
				cfg.Standing[i].Enabled = args[0] == "on"
			}
			if err := config.Save(cfg); err != nil {
				return err
			}
			ui.Say("%s: %s\n", args[1], map[string]string{"on": "on", "off": "off", "remove": "removed (its project is untouched)"}[args[0]])
			return nil
		}
		return fmt.Errorf("no standing order called %q (machinefriends chore list)", args[1])
	}
	return fmt.Errorf("chore [list | add PATH [--off] | on NAME | off NAME | remove NAME], got %q", args[0])
}

func schedule(o config.StandingOrder) string {
	if o.At != "" {
		return "daily at " + o.At
	}
	return fmt.Sprintf("every %.0f min", o.IntervalMinutes)
}

func shortHome(p string) string {
	home, _ := os.UserHomeDir()
	if rest, ok := strings.CutPrefix(p, home+"/"); ok {
		return "~/" + rest
	}
	return p
}
