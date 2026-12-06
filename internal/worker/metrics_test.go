package worker

import (
	"strings"
	"testing"
	"time"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/llm"
	"github.com/baldur/machinefriends/internal/testkit"
)

func TestReadsTheMacsOwnNumbers(t *testing.T) {
	ioreg := `"PerformanceStatistics" = {"Tiler Utilization %"=8,"Renderer Utilization %"=14,"Device Utilization %"=73,"In use system memory"=1336721408}`
	if g := gpuBusy(ioreg); g != 73 {
		t.Errorf("gpu = %v", g)
	}
	vm := "Mach Virtual Memory Statistics: (page size of 16384 bytes)\nPages free: 100.\nPages active: 1000.\nPages wired down: 500.\nPages occupied by compressor: 500.\n"
	if m := memUsed(vm, 2000*16384*2); m != 50 {
		t.Errorf("memory used = %v%%, want 50", m)
	}
}

func TestUsageAddsUpFreeTimeWorkAndTokens(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 0, 0, 0, 0, time.Local)
	var samples []Sample
	add := func(n int, s Sample) {
		for i := 0; i < n; i++ {
			s.At = t0.Add(time.Duration(len(samples)) * sampleEvery)
			samples = append(samples, s)
		}
	}
	add(120, Sample{Free: true, Local: 1, GPU: 80, CPU: 20, ModelBytes: 40e9, MemUsed: 50}) // 1 h working
	add(60, Sample{Free: true})                                                             // 30 min, nothing to do
	add(60, Sample{Free: true, Queued: 2})                                                  // 30 min, stuck
	add(120, Sample{Free: false, Reasons: []string{"you're using the computer"}})           // 1 h busy
	tokens := []llm.TokenRecord{
		{Model: "big", OutputTokens: 36000, EvalMS: 900_000, PromptTokens: 90000, PromptMS: 100_000},
		{Model: "small", OutputTokens: 36000, EvalMS: 900_000, WeightsBytes: 0},
	}
	end := t0.Add(3 * time.Hour)
	u := ComputeUsage(samples, tokens, map[string]int64{"big": 20e9}, t0, end, 128e9)
	if u.Free != 2*time.Hour || u.Working != time.Hour || u.IdleNothing != 30*time.Minute || u.IdleWaiting != 30*time.Minute {
		t.Errorf("free %v working %v idle %v/%v", u.Free, u.Working, u.IdleNothing, u.IdleWaiting)
	}
	if u.Busy["you're using the computer"] != time.Hour || u.GPU != 80 || u.ModelBytes != 40e9 {
		t.Errorf("busy %v gpu %v model %v", u.Busy, u.GPU, u.ModelBytes)
	}
	cfg := config.Config{}
	cfg.Worker.MemoryBandwidthGBs = 800
	r := UsageReport(cfg, u, "Apple M5 Max")
	// 36000 tokens × 20 GB in 1800 s of generating = 400 GB/s, half of 800.
	for _, want := range []string{"used 1.0 h of it (50%)", "nothing queued 30 min", "unable to start 30 min",
		"GPU 80%", "models holding 40 of 128 GB", "72k tokens generated at 40 tok/s", "900 tok/s",
		"≈ 400 GB/s of the M5 Max's 800 GB/s (50%)"} {
		if !strings.Contains(r, want) {
			t.Errorf("missing %q in\n%s", want, r)
		}
	}
	if !strings.Contains(UsageLine(u), "working 1.0 h of it (50%)") {
		t.Errorf("line = %s", UsageLine(u))
	}
}

func TestSamplesAndTokensAreKeptPerDay(t *testing.T) {
	testkit.Home(t)
	now := time.Now()
	llm.AppendJSONL("machine-", now, Sample{At: now, Free: true, Local: 1})
	llm.AppendJSONL("tokens-", now, llm.TokenRecord{At: now, Model: "m", OutputTokens: 5})
	if s := ReadSamples(now.Add(-time.Minute), now.Add(time.Minute)); len(s) != 1 || s[0].Local != 1 {
		t.Errorf("samples = %+v", s)
	}
	if r := llm.ReadTokens(now.Add(-time.Minute), now.Add(time.Minute)); len(r) != 1 || r[0].OutputTokens != 5 {
		t.Errorf("tokens = %+v", r)
	}
}
