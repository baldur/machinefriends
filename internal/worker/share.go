package worker

import (
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/queue"
)

// How standing orders share the Mac: a focus (only some run), background
// orders (only when nothing else wants the machine), and shares (weights
// in the fair share of machine time), fixed or following the machine time
// an order still needs.

// rateWindow is how far back an order's progress is read to estimate its
// rate (units per machine-hour).
const rateWindow = 72 * time.Hour

// paceWindow is how far back an order's recent pace (per hour of the clock)
// is read: for work done mostly off the Mac (cloud models), where machine
// time says little about how fast it goes.
const paceWindow = 3 * time.Hour

// Outlook is how one standing order stands for sharing the machine.
type Outlook struct {
	Name       string
	HasBacklog bool
	Remaining  int
	Unit       string
	Ongoing    bool    // its remaining work went up: new work keeps arriving, so it never ends
	Rate       float64 // units per machine-hour; 0 when unknown
	HoursLeft  float64 // machine-hours to finish at that rate; 0 when unknown
	PerHour    float64 // units done per hour of the clock over the last paceWindow; 0 when unknown
	Weight     float64 // its share, after share_auto
	Background bool
	Held       bool    // another focus holds it
	Aim        float64 // its part of the machine among the orders that compete for it; 0 when it doesn't
}

// Done reports whether the order's goal is reached.
func (o Outlook) Done() bool { return o.HasBacklog && o.Remaining == 0 }

// latestBacklog is the most recent progress report of an order's runs.
func latestBacklog(tasks []*queue.Task, group string) *queue.Backlog {
	var at time.Time
	var bl *queue.Backlog
	for _, t := range tasks {
		if t.Group == group && t.Backlog != nil && t.Updated.After(at) {
			at, bl = t.Updated, t.Backlog
		}
	}
	return bl
}

// ActiveFocus is the standing orders a focus narrows the work to, or nil
// when there is none (none set, it ended, or with "until done" every order
// in it reached its goal).
func ActiveFocus(cfg config.Config, tasks []*queue.Task, now time.Time) []string {
	f := cfg.Focus
	if f == nil || len(f.Orders) == 0 || (!f.Ends.IsZero() && !now.Before(f.Ends)) {
		return nil
	}
	var out []string
	for _, name := range f.Orders {
		if f.Until == "done" {
			if bl := latestBacklog(tasks, "standing:"+name); bl != nil && bl.Remaining == 0 {
				continue
			}
		}
		out = append(out, name)
	}
	return out
}

// HeldBy says which focus holds a task back, or "" when it may run: only
// standing orders' work is held; tasks submitted by hand and other
// programs' work run as usual.
func HeldBy(focus []string, t *queue.Task) string {
	name, ok := strings.CutPrefix(queue.SourceOf(t), "standing:")
	if focus == nil || !ok || slices.Contains(focus, name) {
		return ""
	}
	return "held: focus on " + strings.Join(focus, ", ")
}

// Outlooks works out each standing order's progress, rate and share.
func Outlooks(cfg config.Config, tasks []*queue.Task, now time.Time) []*Outlook {
	focus := ActiveFocus(cfg, tasks, now)
	used := map[string][]*queue.Task{}
	for _, t := range tasks {
		if t.Group != "" {
			used[t.Group] = append(used[t.Group], t)
		}
	}
	var out []*Outlook
	var auto []*Outlook
	for _, o := range cfg.Orders() {
		if o.Name == "" {
			continue
		}
		group := "standing:" + o.Name
		ol := &Outlook{Name: o.Name, Background: o.Background, Weight: o.Share}
		if ol.Weight <= 0 {
			ol.Weight = 1
		}
		ol.Held = !o.Enabled || (focus != nil && !slices.Contains(focus, o.Name))
		progress(cfg, tasks, used[group], group, now, ol)
		if o.ShareAuto {
			auto = append(auto, ol)
		}
		out = append(out, ol)
	}
	autoWeights(auto)
	var sum float64
	for _, ol := range out {
		if ol.competes() {
			sum += ol.Weight
		}
	}
	for _, ol := range out {
		if ol.competes() && sum > 0 {
			ol.Aim = ol.Weight / sum
		}
	}
	return out
}

func (o *Outlook) competes() bool { return !o.Held && !o.Background && !o.Done() }

// progress fills in an order's backlog and, from its reports over the last
// rateWindow and the machine time its source used meanwhile, its rate.
func progress(cfg config.Config, all, runs []*queue.Task, group string, now time.Time, ol *Outlook) {
	var rs []*queue.Task
	for _, t := range runs {
		if t.Backlog != nil {
			rs = append(rs, t)
		}
	}
	if len(rs) == 0 {
		return
	}
	sort.Slice(rs, func(i, j int) bool { return rs[i].Updated.Before(rs[j].Updated) })
	latest := rs[len(rs)-1]
	ol.HasBacklog, ol.Remaining, ol.Unit = true, latest.Backlog.Remaining, latest.Backlog.Unit
	first := latest
	rises := 0
	for i := len(rs) - 1; i > 0 && rs[i-1].Updated.After(now.Add(-rateWindow)); i-- {
		first = rs[i-1]
		if rs[i].Backlog.Remaining > rs[i-1].Backlog.Remaining {
			rises++
		}
	}
	// One rise can be a fresh inventory; new work arriving rises again and again.
	ol.Ongoing = rises >= 2
	for _, r := range rs {
		if r.Updated.After(now.Add(-paceWindow)) {
			if h := latest.Updated.Sub(r.Updated).Hours(); h >= 0.25 && r.Backlog.Remaining > latest.Backlog.Remaining {
				ol.PerHour = float64(r.Backlog.Remaining-latest.Backlog.Remaining) / h
			}
			break
		}
	}
	moved := first.Backlog.Remaining - latest.Backlog.Remaining
	spent := MachineTime(cfg, all, first.Updated, latest.Updated)[group]
	if ol.Ongoing || moved <= 0 || spent < 10*time.Minute || ol.Remaining == 0 {
		return
	}
	ol.Rate = float64(moved) / spent.Hours()
	ol.HoursLeft = float64(ol.Remaining) / ol.Rate
}

// autoWeights shares out the share_auto orders' weight (1 each, as if they
// had no share) in proportion to the machine time each still needs, so they
// finish at about the same time. One with no estimate yet (or that never
// ends) keeps 1.
func autoWeights(auto []*Outlook) {
	var known []*Outlook
	var hours float64
	for _, ol := range auto {
		if ol.HoursLeft > 0 {
			known = append(known, ol)
			hours += ol.HoursLeft
		}
	}
	for _, ol := range known {
		ol.Weight = float64(len(known)) * ol.HoursLeft / hours
	}
}

// sharing is what orderWaiting needs from the outlooks: each source's
// weight, and the background ones.
func sharing(outlooks []*Outlook) (share map[string]float64, background map[string]bool) {
	share, background = map[string]float64{}, map[string]bool{}
	for _, ol := range outlooks {
		share["standing:"+ol.Name] = ol.Weight
		if ol.Background {
			background["standing:"+ol.Name] = true
		}
	}
	return share, background
}
