package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/testkit"
	"github.com/baldur/machinefriends/internal/ui"
)

func TestChoreSetAndFocus(t *testing.T) {
	testkit.Home(t)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, ".machinefriends.json"), []byte(`{"chore": {"name": "photos", "command": ["true"],
		"interval_minutes": 45, "priority": -5, "share": 2}}`), 0644)
	if err := Chore([]string{"add", dir}); err != nil {
		t.Fatal(err)
	}
	order := func() (config.StandingOrder, config.StandingOrder) {
		cfg, _ := config.Load()
		return cfg.Standing[0], cfg.Orders()[0]
	}
	if err := Chore([]string{"set", "photos", "share=3", "every=120", "background"}); err != nil {
		t.Fatal(err)
	}
	raw, o := order()
	if o.Share != 3 || o.IntervalMinutes != 120 || !o.Background || o.Priority != -5 {
		t.Errorf("the settings override the manifest: %+v", o)
	}
	if err := Chore([]string{"set", "photos", "share=auto", "foreground", "every="}); err != nil {
		t.Fatal(err)
	}
	raw, o = order()
	if !o.ShareAuto || o.Share != 0 || o.Background || o.IntervalMinutes != 45 || raw.IntervalMinutes != 0 {
		t.Errorf("auto, and back to the manifest's interval: %+v", o)
	}
	if err := Chore([]string{"set", "photos", "share="}); err != nil {
		t.Fatal(err)
	}
	if _, o = order(); o.ShareAuto || o.Share != 2 {
		t.Errorf("an empty value clears the override: %+v", o)
	}
	for _, bad := range []string{"share=lots", "at=5pm", "colour=blue", "priority=1.5"} {
		if Chore([]string{"set", "photos", bad}) == nil {
			t.Errorf("%s is refused", bad)
		}
	}
	if err := Chore([]string{"set", "photos", "at=05:00"}); err != nil {
		t.Fatal(err)
	}
	if _, o = order(); o.At != "05:00" {
		t.Errorf("daily: %+v", o)
	}

	if FocusCmd([]string{"nosuch"}) == nil {
		t.Error("focus on an order that doesn't exist")
	}
	if err := FocusCmd([]string{"photos", "--until", "done"}); err != nil {
		t.Fatal(err)
	}
	cfg, _ := config.Load()
	if cfg.Focus == nil || cfg.Focus.Orders[0] != "photos" || cfg.Focus.Until != "done" {
		t.Fatalf("focus saved: %+v", cfg.Focus)
	}
	if err := FocusCmd([]string{"photos", "--for", "2d"}); err != nil {
		t.Fatal(err)
	}
	if cfg, _ = config.Load(); cfg.Focus.Ends.IsZero() {
		t.Error("--for sets an end")
	}
	if err := FocusCmd([]string{"off"}); err != nil {
		t.Fatal(err)
	}
	if cfg, _ = config.Load(); cfg.Focus != nil {
		t.Error("focus off")
	}
	Chore([]string{"off", "photos"})
	if FocusCmd([]string{"photos"}) == nil {
		t.Error("an order that's off can't be the focus")
	}
}

func TestStatusForPeopleAndPrograms(t *testing.T) {
	cfg := testkit.Home(t)
	now := time.Now()
	cfg.Standing = []config.StandingOrder{
		{Name: "s3", Project: "/x", IntervalMinutes: 60, Enabled: true},
		{Name: "mail", Project: "/y", IntervalMinutes: 30, Enabled: true},
		{Name: "sweep", Project: "/z", IntervalMinutes: 10}}
	cfg.Focus = &config.Focus{Orders: []string{"s3"}}
	tasks := []*queue.Task{
		{Group: "standing:s3", Source: "standing:s3", Status: queue.StatusDone, Updated: now.Add(-time.Hour), Result: "submitted 24 photos",
			Backlog: &queue.Backlog{Remaining: 0, Done: 100, Unit: "items"}},
		{Group: "standing:mail", Source: "standing:mail", Status: queue.StatusDone, Updated: now.Add(-time.Hour),
			Backlog: &queue.Backlog{Remaining: 300, Done: 700, Unit: "emails"}},
	}
	got := ui.StripANSI(standingText(cfg, tasks, now, 120))
	for _, want := range []string{"◎ focus s3", "✓ s3", "goal reached", "⏸ mail held by the focus · 70% · 300 emails left", "off  sweep"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	views, _, _ := orderViews(cfg, tasks, now)
	if len(views) != 3 || views[1].Name != "mail" || !views[1].Held || *views[1].Remaining != 300 || views[1].Percent != 70 || views[2].On {
		t.Errorf("the same for programs: %+v", views)
	}
	list := ui.StripANSI(choreListText(cfg, tasks, now))
	if !strings.Contains(list, "● mail  held by the focus") || strings.Index(list, "sweep") < strings.Index(list, "mail") {
		t.Errorf("chore list: held says so, what's off goes last:\n%s", list)
	}
}

func TestColoursOnlyOnATerminal(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("CLICOLOR_FORCE", "")
	if ui.ColorOn(false) || !ui.ColorOn(true) {
		t.Error("colours on a terminal only")
	}
	t.Setenv("NO_COLOR", "1")
	if ui.ColorOn(true) {
		t.Error("NO_COLOR turns them off")
	}
	t.Setenv("NO_COLOR", "")
	t.Setenv("CLICOLOR_FORCE", "1")
	if !ui.ColorOn(false) {
		t.Error("CLICOLOR_FORCE keeps them in a pipe")
	}
}
