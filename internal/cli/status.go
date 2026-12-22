package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/llm"
	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/ui"
	"github.com/baldur/machinefriends/internal/worker"
)

// Status is the at-a-glance view; --json gives the same for programs.
func Status(args []string) error {
	switch {
	case len(args) == 0:
		ui.Say("%s", StatusText())
		return nil
	case len(args) == 1 && args[0] == "--json":
		data, _ := json.MarshalIndent(statusReport(), "", "  ")
		fmt.Fprintln(os.Stdout, string(data))
		return nil
	}
	return errors.New("usage: machinefriends status [--json]")
}

// StatusText is the at-a-glance view of the worker, machine, budget, queue
// and standing orders.
func StatusText() string {
	var b strings.Builder
	cfg, _ := config.Load()
	now := time.Now()
	dot := func(color string) string { return color + "●" + ui.ColorReset + " " }
	st, alive := worker.ReadWorkerState()
	if alive {
		running := ""
		if n := len(st.Running); n > 0 {
			running = dim(" · ") + ui.ColorCyan + plural(n, "task", "tasks") + " in progress" + ui.ColorReset
		}
		fmt.Fprintf(&b, "%s%srunning%s%s%s\n", label("Worker"), dot(ui.ColorGreen), dim(" since "+Stamp(st.Started)), running, "")
	} else {
		fmt.Fprintf(&b, "%s%s%snot running%s%s\n", label("Worker"), dot(ui.ColorRed), ui.ColorRed, ui.ColorReset, dim(" · start it with machinefriends worker install"))
	}
	m := worker.SampleMachine(cfg.Busy)
	if m.Busy {
		fmt.Fprintf(&b, "%s%s%s%s\n", label("Machine"), dot(ui.ColorYellow), "busy", dim(strings.TrimPrefix(m.String(), "busy")))
	} else {
		fmt.Fprintf(&b, "%s%s%s\n", label("Machine"), dot(ui.ColorGreen), m)
	}
	spent, budget := llm.DailySpent(), cfg.Bedrock.DailyBudgetUSD
	cloud := money(spent)
	if budget > 0 && spent >= budget*0.8 {
		cloud = ui.ColorYellow + cloud + ui.ColorReset
	}
	extra := ""
	if a := llm.SpentToday() - spent; a >= 0.005 {
		extra = " · " + money(a) + " more from tasks' own allowances"
	}
	fmt.Fprintf(&b, "%s%s%s\n", label("Cloud"), cloud, dim(" of "+money(budget)+" today"+extra))
	tasks, _ := queue.List()
	b.WriteString(label("Queue") + queueCounts(tasks, now) + "\n")
	b.WriteString(label("Inbox") + inboxLine(tasks) + "\n")
	b.WriteString(label("Usage") + dim(worker.UsageLine(usageSince(now.Add(-24*time.Hour), now))) + "\n")
	if s := standingText(cfg, tasks, now, termWidth()); s != "" {
		b.WriteString("\n" + s)
	}
	return b.String()
}

// label is the left column of a status line, dim so the values stand out.
func label(name string) string { return "  " + ui.ColorDim + fmt.Sprintf("%-9s", name) + ui.ColorReset }

func dim(s string) string {
	if s == "" {
		return ""
	}
	return ui.ColorDim + s + ui.ColorReset
}

// bar is a progress bar of n cells, filled to pct.
func bar(pct, n int, color string) string {
	full := min(n, max(0, (pct*n+50)/100))
	if pct > 0 && full == 0 {
		full = 1
	}
	return color + strings.Repeat("━", full) + ui.ColorReset + ui.ColorDim + strings.Repeat("─", n-full) + ui.ColorReset
}

// orderView is one standing order as status shows it, worked out once for
// the text and for --json.
type orderView struct {
	Name        string    `json:"name"`
	On          bool      `json:"on"`
	Every       string    `json:"every"`
	WaitsLonger string    `json:"waits_longer,omitempty"` // the interval while it backs off
	Why         string    `json:"why_longer,omitempty"`
	LastRun     time.Time `json:"last_run,omitzero"`
	LastStatus  string    `json:"last_status,omitempty"`
	Failing     bool      `json:"failing"`
	Goal        string    `json:"goal,omitempty"`
	Remaining   *int      `json:"remaining,omitempty"`
	Done        int       `json:"done,omitempty"`
	Unit        string    `json:"unit,omitempty"`
	Percent     int       `json:"percent"` // -1 when unknown
	Ongoing     bool      `json:"ongoing,omitempty"`
	HoursLeft   float64   `json:"machine_hours_left,omitempty"`
	DaysLeft    float64   `json:"days_left,omitempty"`
	Minutes24h  float64   `json:"machine_minutes_24h"`
	Part24h     float64   `json:"part_24h"` // of all machine time in the last 24 h
	Aim         float64   `json:"aim"`      // its part of the orders' time
	Held        bool      `json:"held,omitempty"`
	Background  bool      `json:"background,omitempty"`
	BatchesDone int       `json:"batches_done_24h"`
	BatchesBad  int       `json:"batches_failed_24h"`
	StuckSince  time.Time `json:"no_change_since,omitzero"`
	Said        string    `json:"last_run_said,omitempty"`
	Problem     string    `json:"problem,omitempty"`
	CloudOKUSD  float64   `json:"cloud_ok_usd,omitempty"` // its own money for cloud models
	CloudSpent  float64   `json:"cloud_ok_spent_usd,omitempty"`
	CloudModel  string    `json:"cloud_model,omitempty"`
	Light       bool      `json:"light,omitempty"`
	RecentPace  bool      `json:"days_left_from_recent_pace,omitempty"` // days_left from the last 3 hours, not machine time
}

func orderViews(cfg config.Config, tasks []*queue.Task, now time.Time) (views []orderView, other map[string]time.Duration, total time.Duration) {
	used := worker.MachineTime(cfg, tasks, now.Add(-24*time.Hour), now)
	for _, d := range used {
		total += d
	}
	outlooks := map[string]*worker.Outlook{}
	for _, ol := range worker.Outlooks(cfg, tasks, now) {
		outlooks[ol.Name] = ol
	}
	orders := cfg.Orders()
	var ordersTime time.Duration // what the orders got in the last day, which their aims share out
	for _, o := range orders {
		ordersTime += used["standing:"+o.Name]
	}
	for _, o := range orders {
		group := "standing:" + o.Name
		v := orderView{Name: o.Name, On: o.Enabled, Every: orderEvery(o), Goal: o.Goal, Percent: -1, Problem: o.Problem,
			Minutes24h: used[group].Minutes()}
		if total > 0 {
			v.Part24h = float64(used[group]) / float64(total)
		}
		delete(used, group) // what's left is other work
		var last, backlog *queue.Task
		runs, batches := worker.OrderTasks(tasks, group)
		for _, t := range runs {
			if last == nil || t.Updated.After(last.Updated) {
				last = t
			}
			if t.Backlog != nil && (backlog == nil || t.Updated.After(backlog.Updated)) {
				backlog = t
			}
		}
		if backlog != nil {
			bl := backlog.Backlog
			r := bl.Remaining
			v.Remaining, v.Done, v.Unit = &r, bl.Done, bl.Unit
			if bl.Done > 0 {
				v.Percent = 100 * bl.Done / (bl.Done + bl.Remaining)
			}
			if r == 0 {
				v.Percent = 100
			}
		}
		if last != nil {
			v.LastRun, v.LastStatus = last.Updated, last.Status
			v.Said = last.Result
			if v.Said == "" {
				v.Said = last.Note
			}
			v.Said = strings.Join(strings.Fields(v.Said), " ")
			v.Failing = last.Status == queue.StatusFailed
		}
		v.BatchesDone, v.BatchesBad = batchCounts(batches, now.Add(-24*time.Hour))
		if worker.FailedInARow(batches) >= 2 {
			v.Failing = true
		}
		if since, ok := unchangedSince(runs); ok && now.Sub(since) >= 2*time.Hour {
			v.StuckSince = since
		}
		if f, why := worker.Backoff(runs, batches); f > 1 && o.Enabled && o.At == "" {
			v.WaitsLonger = dur(time.Duration(worker.BackedOff(o.IntervalMinutes, runs, batches) * float64(time.Minute)))
			v.Why = why
		}
		if ol := outlooks[o.Name]; ol != nil {
			v.Held, v.Background, v.Aim, v.Ongoing, v.HoursLeft = ol.Held && o.Enabled, ol.Background, ol.Aim, ol.Ongoing, ol.HoursLeft
			if ol.HoursLeft > 0 && ol.Aim > 0 && ordersTime > 0 {
				v.DaysLeft = ol.HoursLeft / (ol.Aim * ordersTime.Hours())
			}
		}
		if raw, ok := cfg.Order(o.Name); ok {
			v.CloudOKUSD, v.CloudModel, v.Light = raw.OKUSD, raw.Model, raw.Light
			// Work done mostly in the cloud: its recent pace says more than
			// the machine time it used.
			if ol := outlooks[o.Name]; raw.OKUSD > 0 && ol != nil && ol.PerHour > 0 && v.Remaining != nil {
				v.DaysLeft, v.RecentPace = float64(*v.Remaining)/ol.PerHour/24, true
			}
			if raw.OKUSD > 0 {
				v.CloudSpent = llm.AllowanceSpent("standing:" + o.Name)
			}
		}
		views = append(views, v)
	}
	return views, used, total
}

// standingText is the standing orders, one block each for those that run:
// how the last run went, progress towards the goal and the time left,
// machine time against its aim, and what the last run said; then the ones
// held, in the background or off in a line each, and the machine time of
// other work.
func standingText(cfg config.Config, tasks []*queue.Task, now time.Time, width int) string {
	views, other, total := orderViews(cfg, tasks, now)
	w := min(width, 110)
	var b strings.Builder
	if len(views) > 0 {
		b.WriteString(heading("Standing orders", len(views), ""))
		if f := worker.ActiveFocus(cfg, tasks, now); f != nil {
			fmt.Fprintf(&b, "  %s◎ focus%s %s%s\n", ui.ColorYellow, ui.ColorReset, focusText(*cfg.Focus, f), dim(" · other orders held · machinefriends focus off"))
		}
	}
	var held, off []orderView
	for _, v := range views {
		switch {
		case !v.On && v.Problem == "":
			off = append(off, v)
			continue
		case v.Held:
			held = append(held, v)
			continue
		}
		b.WriteString("\n" + orderBlock(v, now, w))
	}
	if len(held) > 0 {
		b.WriteString("\n")
		for _, v := range held {
			fmt.Fprintf(&b, "  %s⏸%s %s%s\n", ui.ColorDim, ui.ColorReset, v.Name, dim(" held by the focus"+progressWords(v)))
		}
	}
	if len(off) > 0 {
		names := make([]string, len(off))
		for i, v := range off {
			names[i] = v.Name
		}
		b.WriteString("\n" + dim("  off  "+strings.Join(names, " · ")) + "\n")
	}
	type src struct {
		name string
		d    time.Duration
	}
	var list []src
	for s, d := range other {
		if d > 0 {
			list = append(list, src{filepath.Base(strings.TrimPrefix(strings.TrimPrefix(s, "standing:"), "project:")), d})
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].d > list[j].d })
	if len(list) > 0 && total > 0 {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(heading("Other work", len(list), "machine time, last 24 h"))
		for _, x := range list {
			fmt.Fprintf(&b, "  %-22s %s %s\n", ui.TruncRunes(x.name, 22), dur(x.d), dim(fmt.Sprintf("%d%%", int(100*x.d/total))))
		}
	}
	return b.String()
}

// progressWords is an order's progress in a few words: " · 71% · 11,780
// emails left".
func progressWords(v orderView) string {
	if v.Remaining == nil {
		return ""
	}
	if *v.Remaining == 0 {
		return " · goal reached"
	}
	s := ""
	if v.Percent >= 0 {
		s += fmt.Sprintf(" · %d%%", v.Percent)
	}
	return s + fmt.Sprintf(" · %s %s left", num(*v.Remaining), v.Unit)
}

// orderBlock is one running order:
//
//	✓ s3-vault  every 60 min · last run 04:34
//	  ━━━━━━━───────────── 34%  12,600 items left · about 7 days
//	  machine 3h10m today (17%) · aim 50%
//	  26 batches done · submitted 24 photos and videos …
func orderBlock(v orderView, now time.Time, w int) string {
	var b strings.Builder
	glyph := " "
	if v.LastStatus != "" {
		glyph = Glyph(v.LastStatus)
	}
	if v.Failing {
		glyph = Glyph(queue.StatusFailed)
	}
	if v.Problem != "" {
		glyph = Glyph(queue.StatusBlocked)
	}
	head := "every " + v.Every
	if v.At() {
		head = v.Every
	}
	if v.WaitsLonger != "" {
		head += ui.ColorYellow + " → " + v.WaitsLonger + ui.ColorReset + ui.ColorDim
	}
	if !v.LastRun.IsZero() {
		head += " · last run " + When(v.LastRun)
	} else {
		head += " · not run yet"
	}
	tag := ""
	if v.Background {
		tag = "  " + ui.ColorBlue + "background" + ui.ColorReset
	}
	fmt.Fprintf(&b, "  %s %s%s%s%s  %s\n", glyph, ui.ColorBold, v.Name, ui.ColorReset, tag, dim(head))
	if v.Problem != "" {
		fmt.Fprintf(&b, "    %scan't run: %s%s\n", ui.ColorRed, v.Problem, ui.ColorReset)
		return b.String()
	}

	// Progress.
	switch {
	case v.Remaining != nil && *v.Remaining == 0:
		fmt.Fprintf(&b, "    %s %s\n", bar(100, 20, ui.ColorGreen), ui.ColorGreen+"goal reached"+ui.ColorReset)
	case v.Remaining != nil:
		color := ui.ColorGreen
		if !v.StuckSince.IsZero() {
			color = ui.ColorYellow
		}
		if v.Failing {
			color = ui.ColorRed
		}
		pct := "    "
		if v.Percent >= 0 {
			pct = fmt.Sprintf("%3d%%", v.Percent)
		}
		left := fmt.Sprintf("%s %s left", num(*v.Remaining), v.Unit)
		switch {
		case v.Ongoing:
			left += dim(" · new ones keep coming")
		case v.DaysLeft > 0 && v.RecentPace:
			left += dim(" · about " + daysWords(v.DaysLeft) + " at the last 3 hours' pace")
		case v.DaysLeft > 0:
			left += dim(" · about " + daysWords(v.DaysLeft))
		case v.HoursLeft > 0:
			left += dim(" · about " + dur(time.Duration(v.HoursLeft*float64(time.Hour))) + " of machine time")
		}
		fmt.Fprintf(&b, "    %s %s  %s\n", bar(max(v.Percent, 0), 20, color), pct, left)
	case v.Goal != "":
		fmt.Fprintf(&b, "    %s\n", dim("goal: "+ui.TruncRunes(v.Goal, w-10)))
	}

	// Machine time against its aim.
	machine := "machine " + dur(time.Duration(v.Minutes24h*float64(time.Minute))) + " in 24 h"
	if v.Part24h > 0 {
		machine += fmt.Sprintf(" (%d%%)", int(100*v.Part24h+0.5))
	}
	if v.Aim > 0 {
		machine += " · aim " + ui.ColorCyan + fmt.Sprintf("%d%%", int(100*v.Aim+0.5)) + ui.ColorReset
	}
	fmt.Fprintf(&b, "    %s\n", dim(machine))
	if v.CloudOKUSD > 0 {
		c := "cloud " + money(v.CloudSpent) + " of its own " + money(v.CloudOKUSD)
		if v.CloudModel != "" {
			c += " · works on " + v.CloudModel
		}
		if v.Light {
			c += " · light"
		}
		fmt.Fprintf(&b, "    %s\n", ui.ColorCyan+c+ui.ColorReset)
	}

	// How it is really going.
	var notes []string
	if v.BatchesDone+v.BatchesBad > 0 {
		p := fmt.Sprintf("24 h: %s done, %s failed", plural(v.BatchesDone, "batch", "batches"), num(v.BatchesBad))
		if v.BatchesBad > v.BatchesDone {
			p = ui.ColorRed + p + ui.ColorReset
		}
		notes = append(notes, p)
	}
	if !v.StuckSince.IsZero() {
		notes = append(notes, ui.ColorYellow+"no change since "+When(v.StuckSince)+ui.ColorReset)
	}
	if v.Why != "" {
		notes = append(notes, ui.ColorYellow+v.Why+"; waiting longer"+ui.ColorReset)
	}
	if len(notes) > 0 {
		fmt.Fprintf(&b, "    %s\n", strings.Join(notes, dim(" · ")))
	}
	if v.Said != "" {
		said := v.Said
		if v.Failing {
			said = ui.ColorRed + said + ui.ColorReset
		} else {
			said = dim(said)
		}
		fmt.Fprintf(&b, "    %s\n", truncANSI(said, w-4))
	}
	return b.String()
}

// At reports whether the order runs daily at a time rather than every so often.
func (v orderView) At() bool { return strings.HasPrefix(v.Every, "daily") || v.Every == "off" }

// daysWords is a wall-clock estimate in words: "5 hours", "3 days", "2 weeks".
func daysWords(days float64) string {
	switch {
	case days*24 < 1.5:
		return "an hour"
	case days < 1:
		return fmt.Sprintf("%.0f hours", days*24)
	case days < 1.5:
		return "a day"
	case days < 14:
		return fmt.Sprintf("%.0f days", days)
	case days < 60:
		return fmt.Sprintf("%.0f weeks", days/7)
	}
	return fmt.Sprintf("%.0f months", days/30)
}

// statusReport is status for programs.
func statusReport() any {
	cfg, _ := config.Load()
	now := time.Now()
	st, alive := worker.ReadWorkerState()
	m := worker.SampleMachine(cfg.Busy)
	tasks, _ := queue.List()
	counts := map[string]int{}
	for _, t := range tasks {
		if t.Finished() && now.Sub(t.Updated) > 24*time.Hour {
			continue
		}
		counts[t.Status]++
	}
	waiting := 0
	for _, it := range worker.Inbox(tasks, now, worker.BrokenModels(now)...) {
		if it.Waiting() {
			waiting++
		}
	}
	views, other, _ := orderViews(cfg, tasks, now)
	otherMin := map[string]float64{}
	for s, d := range other {
		otherMin[s] = d.Minutes()
	}
	type focus struct {
		Orders []string  `json:"orders"`
		Until  string    `json:"until,omitempty"`
		Ends   time.Time `json:"ends,omitzero"`
	}
	var f *focus
	if active := worker.ActiveFocus(cfg, tasks, now); active != nil {
		f = &focus{Orders: active, Until: cfg.Focus.Until, Ends: cfg.Focus.Ends}
	}
	if views == nil {
		views = []orderView{}
	}
	workerJSON := map[string]any{"running": alive}
	if alive {
		workerJSON["since"], workerJSON["tasks_running"] = st.Started, len(st.Running)
	}
	return map[string]any{
		"version": config.Version,
		"worker":  workerJSON,
		"machine": map[string]any{"busy": m.Busy, "state": m.String()},
		"cloud": map[string]any{"spent_today_usd": llm.DailySpent(), "daily_budget_usd": cfg.Bedrock.DailyBudgetUSD,
			"allowances_spent_today_usd": llm.SpentToday() - llm.DailySpent()},
		"queue_24h":             counts,
		"inbox_waiting":         waiting,
		"focus":                 f,
		"standing_orders":       views,
		"other_machine_min_24h": otherMin,
	}
}
