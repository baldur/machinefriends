package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/llm"
	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/ui"
	"github.com/baldur/machinefriends/internal/worker"
)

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
	<string>` + config.AgentLabel + `</string>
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
		if err := os.MkdirAll(filepath.Dir(config.LaunchAgentPath()), 0755); err != nil {
			return err
		}
		if err := os.MkdirAll(config.Home(), 0755); err != nil {
			return err
		}
		if err := config.WriteFileAtomic(config.LaunchAgentPath(), []byte(plist)); err != nil {
			return err
		}
		launchctl("bootout", domain()+"/"+config.AgentLabel) // not loaded yet is fine
		if err := launchctl("bootstrap", domain(), config.LaunchAgentPath()); err != nil {
			return err
		}
		ui.Say("installed %s\nthe worker runs %s in the background from now on, and at every login\ncheck on it with: machinefriends status\n", config.LaunchAgentPath(), bin)
		return nil
	case "uninstall":
		launchctl("bootout", domain()+"/"+config.AgentLabel)
		if err := os.Remove(config.LaunchAgentPath()); err != nil && !os.IsNotExist(err) {
			return err
		}
		ui.Say("the worker no longer starts at login (queued tasks stay queued)\n")
		return nil
	case "restart":
		if _, err := os.Stat(config.LaunchAgentPath()); err != nil {
			return errors.New("no LaunchAgent installed: machinefriends worker install")
		}
		if err := launchctl("kickstart", "-k", domain()+"/"+config.AgentLabel); err != nil {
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
		tasks, _ := queue.List()
		if len(args) > 1 && args[1] == "--json" {
			views, _, _ := orderViews(cfg, tasks, time.Now())
			if views == nil {
				views = []orderView{}
			}
			data, _ := json.MarshalIndent(views, "", "  ")
			fmt.Fprintln(os.Stdout, string(data))
			return nil
		}
		ui.Say("%s", choreListText(cfg, tasks, time.Now()))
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
	case "set":
		if len(args) < 3 {
			return errors.New(choreSetHelp)
		}
		i := slices.IndexFunc(cfg.Standing, func(o config.StandingOrder) bool { return o.Name == args[1] })
		if i < 0 {
			return fmt.Errorf("no standing order called %q (machinefriends chore list)", args[1])
		}
		o := cfg.Standing[i]
		for _, kv := range args[2:] {
			if err := setOrder(&o, kv); err != nil {
				return err
			}
		}
		if o.Model != "" {
			if spec, ok := cfg.Spec(o.Model); !ok || !spec.Cloud() {
				return fmt.Errorf("model: %q isn't a cloud model in %s (it is for spending the order's allowance)", o.Model, config.Path())
			}
		}
		cfg.Standing[i] = o
		if err := config.Save(cfg); err != nil {
			return err
		}
		for _, r := range cfg.Orders() {
			if r.Name == o.Name {
				ui.Say("%s: %s · %s\n", r.Name, schedule(r), sharingLine(r, o, nil))
			}
		}
		return nil
	}
	return fmt.Errorf("chore [list | add PATH [--off] | on NAME | off NAME | set NAME KEY=VALUE... | remove NAME], got %q", args[0])
}

const choreSetHelp = `chore set NAME KEY=VALUE...
  share=N         N times the machine time of an order with share 1
  share=auto      follow the machine time it still needs, so orders with an
                  end finish together
  background      run only when no other work wants the machine
                  (foreground undoes it)
  every=MIN       minutes between runs
  at=HH:MM        once a day from this time instead
  priority=N      higher goes first (0 = the chore's own)
  ok=USD          money of its own for cloud models, apart from the daily
                  budget, shared by all its tasks: they use the cloud rather
                  than wait (the same as machinefriends ok NAME USD)
  model=NAME      the cloud model its tasks do the work with while ok lasts
  light           its own command may run while you use the Mac (not on
                  battery or under memory pressure)
  KEY=            back to what the chore itself says`

// setOrder applies one chore set KEY=VALUE to an order's entry in
// config.json; the chore's manifest is left alone, and an empty value
// clears the override.
func setOrder(o *config.StandingOrder, kv string) error {
	key, val, _ := strings.Cut(kv, "=")
	num := func() (float64, error) {
		if val == "" {
			return 0, nil
		}
		n, err := strconv.ParseFloat(val, 64)
		if err != nil || n < 0 {
			return 0, fmt.Errorf("%s: %q is not a number", key, val)
		}
		return n, nil
	}
	switch key {
	case "background":
		o.Background = true
	case "foreground":
		o.Background = false
	case "share":
		if val == "auto" {
			o.Share, o.ShareAuto = 0, true
			return nil
		}
		n, err := num()
		if err != nil {
			return err
		}
		o.Share, o.ShareAuto = n, false
	case "every":
		n, err := num()
		if err != nil {
			return err
		}
		o.IntervalMinutes, o.At = n, ""
	case "at":
		if val != "" {
			if _, err := time.Parse("15:04", val); err != nil {
				return fmt.Errorf("at: %q is not a time like 05:00", val)
			}
		}
		o.At = val
		if val != "" {
			o.IntervalMinutes = 0
		}
	case "ok":
		n, err := parseUSD(val)
		if val == "" {
			n, err = 0, nil
		}
		if err != nil {
			return fmt.Errorf("ok: %w", err)
		}
		o.OKUSD = n
	case "model":
		o.Model = val
	case "light":
		o.Light = val == "" && !strings.Contains(kv, "=") || val == "on" || val == "yes"
	case "priority":
		if val == "" {
			o.Priority = 0
			return nil
		}
		n, err := strconv.Atoi(val)
		if err != nil {
			return fmt.Errorf("priority: %q is not a whole number", val)
		}
		o.Priority = n
	default:
		return fmt.Errorf("unknown setting %q\n%s", key, choreSetHelp)
	}
	return nil
}

// choreListText is every standing order, one block each: whether it's on,
// its schedule and last run, how it shares the Mac, its goal and where it
// comes from.
func choreListText(cfg config.Config, tasks []*queue.Task, now time.Time) string {
	orders := cfg.Orders()
	if len(orders) == 0 {
		return "no chores or standing orders yet: machinefriends chore add PATH\n"
	}
	outlooks := map[string]*worker.Outlook{}
	for _, ol := range worker.Outlooks(cfg, tasks, now) {
		outlooks[ol.Name] = ol
	}
	raw := map[string]config.StandingOrder{}
	for _, o := range cfg.Standing {
		raw[o.Name] = o
	}
	lastRun := map[string]time.Time{}
	for _, t := range tasks {
		if t.Group != "" && t.Finished() && t.Updated.After(lastRun[t.Group]) {
			lastRun[t.Group] = t.Updated
		}
	}
	sort.SliceStable(orders, func(i, j int) bool { return orders[i].Enabled && !orders[j].Enabled }) // what's off goes last
	var b strings.Builder
	if f := worker.ActiveFocus(cfg, tasks, now); f != nil {
		fmt.Fprintf(&b, "%s◎ focus%s %s%s\n\n", ui.ColorYellow, ui.ColorReset, focusText(*cfg.Focus, f), dim(" · machinefriends focus off"))
	}
	for i, o := range orders {
		if i > 0 {
			b.WriteString("\n")
		}
		ol := outlooks[o.Name]
		state, color := "on", ui.ColorGreen
		switch {
		case o.Problem != "":
			state, color = "can't run", ui.ColorRed
		case !o.Enabled:
			state, color = "off", ui.ColorDim
		case ol != nil && ol.Held:
			state, color = "held by the focus", ui.ColorYellow
		case o.Background:
			state, color = "background", ui.ColorBlue
		}
		name := ui.ColorBold + o.Name + ui.ColorReset
		if !o.Enabled {
			name = dim(o.Name)
		}
		last := "never run"
		if at, ok := lastRun["standing:"+o.Name]; ok {
			last = "last run " + When(at)
		}
		fmt.Fprintf(&b, "%s●%s %s  %s%s%s  %s\n", color, ui.ColorReset, name, color, state, ui.ColorReset, dim(schedule(o)+" · "+last))
		if o.Problem != "" {
			fmt.Fprintf(&b, "  %s%s%s\n", ui.ColorRed, o.Problem, ui.ColorReset)
		}
		if o.Enabled {
			fmt.Fprintf(&b, "  %s\n", sharingLine(o, raw[o.Name], ol))
		}
		if o.Goal != "" {
			fmt.Fprintf(&b, "  %s\n", dim("goal: "+o.Goal))
		}
		from := "inline in config.json"
		if o.Chore != "" {
			from = o.Chore
		}
		fmt.Fprintf(&b, "  %s\n", dim(from))
	}
	return b.String()
}

// sharingLine is how an order shares the machine, e.g. "share 3 → 50%,
// priority 0", with "(set)" on what config.json overrides.
func sharingLine(o, raw config.StandingOrder, ol *worker.Outlook) string {
	mark := func(set bool) string {
		if set && raw.Chore != "" {
			return " (set)"
		}
		return ""
	}
	var parts []string
	switch {
	case o.Background:
		parts = append(parts, "background"+mark(raw.Background))
	case o.ShareAuto:
		parts = append(parts, "share auto"+mark(true))
	default:
		share := o.Share
		if share <= 0 {
			share = 1
		}
		parts = append(parts, "share "+strconv.FormatFloat(share, 'g', 3, 64)+mark(raw.Share > 0))
	}
	if ol != nil {
		switch {
		case ol.Done():
			parts[0] += " · goal reached"
		case ol.Aim > 0:
			parts[0] += fmt.Sprintf(" → %d%% of the orders' time", int(100*ol.Aim+0.5))
		}
	}
	parts = append(parts, fmt.Sprintf("priority %d%s", o.Priority, mark(raw.Priority != 0)))
	if raw.Chore != "" && (raw.IntervalMinutes > 0 || raw.At != "") {
		parts = append(parts, "schedule (set)")
	}
	if raw.OKUSD > 0 {
		c := "cloud " + money(llm.AllowanceSpent("standing:"+raw.Name)) + " of " + money(raw.OKUSD)
		if raw.Model != "" {
			c += " on " + raw.Model
		}
		parts = append(parts, c)
	}
	if raw.Light {
		parts = append(parts, "light")
	}
	return strings.Join(parts, " · ")
}

// FocusCmd narrows the standing orders to a few for a while.
func FocusCmd(args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	tasks, _ := queue.List()
	now := time.Now()
	if len(args) == 0 {
		if f := worker.ActiveFocus(cfg, tasks, now); f != nil {
			ui.Say("focus: %s\n", focusText(*cfg.Focus, f))
		} else {
			ui.Say("no focus: every standing order that's on takes its share\n")
		}
		return nil
	}
	if args[0] == "off" {
		cfg.Focus = nil
		if err := config.Save(cfg); err != nil {
			return err
		}
		ui.Say("focus off: every standing order that's on takes its share again\n")
		return nil
	}
	f := config.Focus{}
	for i := 0; i < len(args); i++ {
		switch a := args[i]; a {
		case "--until", "--for":
			if i+1 >= len(args) {
				return fmt.Errorf("%s needs a value", a)
			}
			i++
			if a == "--until" {
				if args[i] != "done" {
					return fmt.Errorf("--until done is the only one (or --for 8h)")
				}
				f.Until = "done"
				continue
			}
			d, err := parseDays(args[i])
			if err != nil {
				return err
			}
			f.Ends = now.Add(d)
		default:
			found := false
			for _, o := range cfg.Orders() {
				if o.Name == a {
					found = true
					if !o.Enabled {
						return fmt.Errorf("%s is off: machinefriends chore on %s first", a, a)
					}
				}
			}
			if !found {
				return fmt.Errorf("no standing order called %q (machinefriends chore list)", a)
			}
			f.Orders = append(f.Orders, a)
		}
	}
	if len(f.Orders) == 0 {
		return errors.New(focusHelp)
	}
	cfg.Focus = &f
	if err := config.Save(cfg); err != nil {
		return err
	}
	ui.Say("focus: %s\nother standing orders queue nothing and their waiting tasks are held; your own tasks still run\n", focusText(f, f.Orders))
	return nil
}

const focusHelp = `focus NAME... [--until done | --for 8h]   only these standing orders run
focus off                                  every order takes its share again
focus                                      show the focus`

// focusText is the focus in words: "s3-vault, gdrive until each is done".
func focusText(f config.Focus, active []string) string {
	s := strings.Join(active, ", ")
	if f.Until == "done" {
		s += " until done"
	}
	if !f.Ends.IsZero() {
		s += " until " + Stamp(f.Ends)
	}
	return s
}

// parseDays is time.ParseDuration plus "2d".
func parseDays(s string) (time.Duration, error) {
	if n, ok := strings.CutSuffix(s, "d"); ok {
		if d, err := strconv.ParseFloat(n, 64); err == nil && d > 0 {
			return time.Duration(d * float64(24*time.Hour)), nil
		}
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%q is not a length of time like 8h or 2d", s)
	}
	return d, nil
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
