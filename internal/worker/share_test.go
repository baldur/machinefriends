package worker

import (
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/testkit"
)

// run is a finished run of an order that reported its backlog and ran on
// the Mac for the given time, ending at end.
func run(order string, end time.Time, ran time.Duration, remaining int) *queue.Task {
	return &queue.Task{Group: "standing:" + order, Source: "standing:" + order, Status: queue.StatusDone, Updated: end,
		Backlog:  &queue.Backlog{Remaining: remaining, Unit: "items"},
		Attempts: []queue.Attempt{{Model: "command", Started: end.Add(-ran), Ended: end}}}
}

func TestFocusHoldsTheOtherOrders(t *testing.T) {
	now := time.Now()
	cfg := config.Config{Focus: &config.Focus{Orders: []string{"s3", "drive"}, Until: "done"}}
	if f := ActiveFocus(cfg, nil, now); strings.Join(f, ",") != "s3,drive" {
		t.Fatalf("focus: %v", f)
	}
	mail := &queue.Task{Source: "standing:gmail"}
	if HeldBy(ActiveFocus(cfg, nil, now), mail) == "" {
		t.Error("an order outside the focus is held")
	}
	if HeldBy(ActiveFocus(cfg, nil, now), &queue.Task{Project: "/p"}) != "" || HeldBy(ActiveFocus(cfg, nil, now), &queue.Task{Source: "lease:embed"}) != "" {
		t.Error("tasks submitted by hand and other programs' work still run")
	}
	if HeldBy(ActiveFocus(cfg, nil, now), &queue.Task{Source: "standing:s3"}) != "" {
		t.Error("the focused order runs")
	}

	// Until done: each order leaves the focus when its goal is reached.
	tasks := []*queue.Task{run("s3", now.Add(-time.Hour), time.Minute, 0)}
	if f := ActiveFocus(cfg, tasks, now); strings.Join(f, ",") != "drive" {
		t.Errorf("s3 is done: %v", f)
	}
	tasks = append(tasks, run("drive", now.Add(-time.Hour), time.Minute, 0))
	if f := ActiveFocus(cfg, tasks, now); f != nil || HeldBy(f, mail) != "" {
		t.Errorf("all done ends the focus: %v", f)
	}

	cfg.Focus = &config.Focus{Orders: []string{"s3"}, Ends: now.Add(-time.Minute)}
	if ActiveFocus(cfg, nil, now) != nil {
		t.Error("a focus for 8h ends")
	}
}

func TestTheSchedulerHoldsWorkOutsideTheFocus(t *testing.T) {
	cfg := testkit.Home(t)
	freeMachine(t, "17179869184", "1000")
	w := newWorker()
	held := leaseTask(t, os.Getpid(), queue.Lease{})
	queue.Update(held.ID, func(t *queue.Task) error { t.Source = "standing:gmail"; return nil })
	cfg.Focus = &config.Focus{Orders: []string{"s3"}}
	if n := w.schedule(cfg, MachineState{}); n != 0 {
		t.Fatal("nothing outside the focus starts")
	}
	got, _ := queue.Read(held.ID)
	if got.Status != queue.StatusQueued || !strings.Contains(got.Note, "held: focus on s3") {
		t.Fatalf("it waits and says why: %s %q", got.Status, got.Note)
	}
	cfg.Focus = nil
	if n := w.schedule(cfg, MachineState{}); n != 1 {
		t.Error("focus off: it runs")
	}
}

func TestFocusQueuesOnlyItsOrders(t *testing.T) {
	cfg := testkit.Home(t)
	dir := t.TempDir()
	cfg.Standing = []config.StandingOrder{
		{Name: "s3", Project: dir, Command: []string{"true"}, IntervalMinutes: 30, Enabled: true},
		{Name: "gmail", Project: dir, Command: []string{"true"}, IntervalMinutes: 30, Enabled: true}}
	cfg.Focus = &config.Focus{Orders: []string{"s3"}}
	if n := newWorker().enqueueStanding(cfg, nil); n != 1 {
		t.Fatalf("only the focused order queues a run, got %d", n)
	}
	tasks, _ := queue.List()
	if tasks[0].Group != "standing:s3" {
		t.Errorf("queued %s", tasks[0].Group)
	}
}

func TestBackgroundWaitsForEverythingElse(t *testing.T) {
	now := time.Now()
	sweep := &queue.Task{ID: "b", Source: "standing:sweep", Priority: 5, Created: now.Add(-20 * time.Hour)}
	mail := &queue.Task{ID: "g", Source: "standing:gmail", Priority: -5, Created: now}
	mine := &queue.Task{ID: "m", Project: "/p", Created: now}
	w := []*queue.Task{sweep, mail, mine}
	orderWaiting(w, nil, nil, map[string]bool{"standing:sweep": true}, now)
	if got := w[0].ID + w[1].ID + w[2].ID; got != "mgb" {
		t.Errorf("background goes last, whatever its priority or however long it waited: %s", got)
	}
}

func TestSharesAndTheMachineTimeLeft(t *testing.T) {
	now := time.Now()
	cfg := config.Config{Standing: []config.StandingOrder{
		{Name: "s3", Enabled: true, ShareAuto: true},
		{Name: "drive", Enabled: true, ShareAuto: true},
		{Name: "gmail", Enabled: true, Share: 2},
		{Name: "sweep", Enabled: true, Background: true},
		{Name: "old", Enabled: false}}}
	tasks := []*queue.Task{
		// s3: 300 items in the 2 machine-hours between its first and last
		// report (150 an hour), 3,000 left: 20 hours.
		run("s3", now.Add(-50*time.Hour), time.Hour, 3300), run("s3", now.Add(-26*time.Hour), time.Hour, 3200),
		run("s3", now.Add(-2*time.Hour), time.Hour, 3000),
		// drive: 100 items in 1 machine-hour, 500 left: 5 hours.
		run("drive", now.Add(-20*time.Hour), time.Hour, 600), run("drive", now.Add(-time.Hour), time.Hour, 500),
		// gmail: new mail keeps arriving.
		run("gmail", now.Add(-40*time.Hour), time.Hour, 900), run("gmail", now.Add(-30*time.Hour), time.Hour, 950),
		run("gmail", now.Add(-20*time.Hour), time.Hour, 920), run("gmail", now.Add(-10*time.Hour), time.Hour, 990),
	}
	ols := map[string]*Outlook{}
	for _, ol := range Outlooks(cfg, tasks, now) {
		ols[ol.Name] = ol
	}
	near := func(a, b float64) bool { return math.Abs(a-b) < 0.01 }
	s3, drive, gmail := ols["s3"], ols["drive"], ols["gmail"]
	if !near(s3.Rate, 150) {
		t.Errorf("s3 rate %v", s3.Rate)
	}
	if !near(drive.HoursLeft, 5) || !near(s3.HoursLeft, 20) {
		t.Errorf("machine time left: s3 %v, drive %v", s3.HoursLeft, drive.HoursLeft)
	}
	if !gmail.Ongoing || gmail.HoursLeft != 0 {
		t.Errorf("work that keeps arriving never ends: %+v", gmail)
	}
	// The auto orders share 2 between them by the time each needs.
	if !near(s3.Weight, 2*20.0/25) || !near(drive.Weight, 2*5.0/25) {
		t.Errorf("auto weights: s3 %v, drive %v", s3.Weight, drive.Weight)
	}
	if !near(s3.Aim+drive.Aim+gmail.Aim, 1) || !near(gmail.Aim, 0.5) || ols["sweep"].Aim != 0 || ols["old"].Aim != 0 {
		t.Errorf("aims share the orders' time among those that compete: %v %v %v", s3.Aim, drive.Aim, gmail.Aim)
	}
	share, bg := sharing(Outlooks(cfg, tasks, now))
	if !bg["standing:sweep"] || share["standing:gmail"] != 2 {
		t.Errorf("what the scheduler gets: %v %v", share, bg)
	}

	// A focus holds the others: their aim goes to the focused ones.
	cfg.Focus = &config.Focus{Orders: []string{"s3"}}
	for _, ol := range Outlooks(cfg, tasks, now) {
		if (ol.Name == "s3") != (ol.Aim == 1) || (ol.Name == "gmail" && !ol.Held) {
			t.Errorf("under focus: %+v", ol)
		}
	}
}

func TestTheRecentPacePerHourOfTheClock(t *testing.T) {
	now := time.Now()
	cfg := config.Config{Standing: []config.StandingOrder{{Name: "s3", Enabled: true}}}
	tasks := []*queue.Task{
		run("s3", now.Add(-30*time.Hour), time.Hour, 9000), // before the window: not the recent pace
		run("s3", now.Add(-2*time.Hour), time.Minute, 8000),
		run("s3", now.Add(-time.Hour), time.Minute, 7500),
		run("s3", now, time.Minute, 7000),
	}
	ol := Outlooks(cfg, tasks, now)[0]
	if math.Abs(ol.PerHour-500) > 1 {
		t.Errorf("1,000 items in the last 2 hours: %v an hour", ol.PerHour)
	}
}
