package cli

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/testkit"
)

func TestOKLetsATaskSpendItsOwnMoney(t *testing.T) {
	testkit.Home(t)
	dir := t.TempDir()
	for in, want := range map[string]float64{"5": 5, "$5": 5, "2.50": 2.5, "0": 0} {
		if got, err := parseUSD(in); err != nil || got != want {
			t.Errorf("parseUSD(%q) = %v, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "five", "-3", "--model"} {
		if _, err := parseUSD(in); err == nil {
			t.Errorf("parseUSD(%q) should fail", in)
		}
	}
	if _, err := parseUSD(""); !strings.Contains(err.Error(), "shell") {
		t.Errorf("an empty amount is usually the shell eating $5: %v", err)
	}

	out := stdout(t, func() {
		if err := Submit([]string{"--json", "--kind", "chat", "--ok", "5", "--project", dir, "quick one"}); err != nil {
			t.Error(err)
		}
	})
	var e Envelope
	json.Unmarshal([]byte(out), &e)
	task, err := queue.Read(e.ID)
	if err != nil || task.CloudOKUSD != 5 {
		t.Fatalf("submit --ok 5: %v %+v", err, task)
	}
	if !strings.Contains(describeTask(task), "$0.00 spent of $5.00") {
		t.Errorf("show tells the allowance:\n%s", describeTask(task))
	}
	if err := Submit([]string{"--kind", "chat", "--ok", "5", "--local-only", "--project", dir, "x"}); err == nil {
		t.Error("--ok with --local-only makes no sense")
	}

	if err := OKCmd([]string{task.ID, "12"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := queue.Read(task.ID); got.CloudOKUSD != 12 {
		t.Errorf("ok changes it: %v", got.CloudOKUSD)
	}
	OKCmd([]string{task.ID, "0"})
	if got, _ := queue.Read(task.ID); got.CloudOKUSD != 0 {
		t.Errorf("ok 0 takes it back: %v", got.CloudOKUSD)
	}
	queue.Update(task.ID, func(t *queue.Task) error { t.Cloud = "never"; return nil })
	if err := OKCmd([]string{task.ID, "5"}); err == nil || !strings.Contains(err.Error(), "local-only") {
		t.Errorf("a local-only task can't be given money: %v", err)
	}
}

func TestOKForAStandingOrder(t *testing.T) {
	cfg := testkit.Home(t)
	cfg.Models = []config.ModelSpec{testkit.Spec("small", 2, false), testkit.Spec("cloud-ergo", 4, true)}
	cfg.Standing = []config.StandingOrder{{Name: "s3", Enabled: true, Command: []string{"true"}, Project: t.TempDir()}}
	config.Save(cfg)
	if err := OKCmd([]string{"s3", "50"}); err != nil {
		t.Fatal(err)
	}
	if err := Chore([]string{"set", "s3", "model=small"}); err == nil {
		t.Error("the order's model is a cloud model")
	}
	if err := Chore([]string{"set", "s3", "model=cloud-ergo", "light"}); err != nil {
		t.Fatal(err)
	}
	cfg, _ = config.Load()
	if o, _ := cfg.Order("s3"); o.OKUSD != 50 || o.Model != "cloud-ergo" || !o.Light {
		t.Fatalf("ok NAME and chore set: %+v", o)
	}
	if s := choreListText(cfg, nil, time.Now()); !strings.Contains(s, "cloud $0.00 of $50.00 on cloud-ergo") || !strings.Contains(s, "light") {
		t.Errorf("chore list shows it:\n%s", s)
	}
	Chore([]string{"set", "s3", "ok=", "model=", "light="})
	cfg, _ = config.Load()
	if o, _ := cfg.Order("s3"); o.OKUSD != 0 || o.Model != "" || o.Light {
		t.Errorf("KEY= clears: %+v", o)
	}
}
