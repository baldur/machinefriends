package worker

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/llm"
	"github.com/baldur/machinefriends/internal/queue"
)

// Sample is the machine every 30 seconds: was it free, was MachineFriends
// using it, and how hard (GPU, CPU, memory, models loaded).
type Sample struct {
	At         time.Time `json:"at"`
	Free       bool      `json:"free"`
	Reasons    []string  `json:"reasons,omitempty"` // why it was busy
	Local      int       `json:"local"`             // local tasks running
	Cloud      int       `json:"cloud"`             // cloud tasks running
	Queued     int       `json:"queued"`            // tasks waiting to start
	GPU        float64   `json:"gpu"`               // GPU busy, %
	CPU        float64   `json:"cpu"`               // all cores, %
	MemUsed    float64   `json:"mem_used"`          // of all memory, %
	ModelBytes int64     `json:"model_bytes"`       // memory held by loaded models
	Models     []string  `json:"models,omitempty"`
}

const sampleEvery = 30 * time.Second

var (
	reGPU     = regexp.MustCompile(`"Device Utilization %"=(\d+)`)
	reVMPage  = regexp.MustCompile(`page size of (\d+) bytes`)
	reVMCount = regexp.MustCompile(`(?m)^(Pages active|Pages wired down|Pages occupied by compressor):\s+(\d+)`)
)

// gpuBusy reads Apple's GPU "Device Utilization %" (no special rights needed).
func gpuBusy(ioreg string) float64 {
	best := 0.0
	for _, m := range reGPU.FindAllStringSubmatch(ioreg, -1) {
		if v, err := strconv.ParseFloat(m[1], 64); err == nil && v > best {
			best = v
		}
	}
	return best
}

// memUsed is active + wired + compressed memory as a share of all of it.
func memUsed(vmstat string, total int64) float64 {
	page := int64(16384)
	if m := reVMPage.FindStringSubmatch(vmstat); m != nil {
		page, _ = strconv.ParseInt(m[1], 10, 64)
	}
	var pages int64
	for _, m := range reVMCount.FindAllStringSubmatch(vmstat, -1) {
		n, _ := strconv.ParseInt(m[2], 10, 64)
		pages += n
	}
	if total <= 0 {
		return 0
	}
	return 100 * float64(pages*page) / float64(total)
}

func sysInt(name string) int64 {
	out, err := sysOutput("sysctl", "-n", name)
	if err != nil {
		return 0
	}
	n, _ := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	return n
}

func loadedModels() (int64, []string) {
	client := http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(llm.OllamaURL() + "/api/ps")
	if err != nil {
		return 0, nil
	}
	defer resp.Body.Close()
	var ps struct {
		Models []struct {
			Name string `json:"name"`
			Size int64  `json:"size"`
		} `json:"models"`
	}
	if json.NewDecoder(resp.Body).Decode(&ps) != nil {
		return 0, nil
	}
	var total int64
	var names []string
	for _, m := range ps.Models {
		total += m.Size
		names = append(names, m.Name)
	}
	return total, names
}

func (w *Worker) recordSample(m MachineState) {
	if time.Since(w.lastSample) < sampleEvery {
		return
	}
	w.lastSample = time.Now()
	s := Sample{At: time.Now(), Free: !m.Busy, Reasons: m.Reasons}
	for _, rt := range w.Running {
		if rt.cloud {
			s.Cloud++
		} else {
			s.Local++
		}
	}
	if tasks, err := queue.List(); err == nil {
		for _, t := range tasks {
			if t.Status == queue.StatusQueued && w.Running[t.ID] == nil {
				s.Queued++
			}
		}
	}
	if out, err := sysOutput("ioreg", "-r", "-d", "1", "-c", "IOAccelerator"); err == nil {
		s.GPU = gpuBusy(out)
	}
	if out, err := sysOutput("ps", "-A", "-o", "%cpu="); err == nil {
		var sum float64
		for _, f := range strings.Fields(out) {
			v, _ := strconv.ParseFloat(f, 64)
			sum += v
		}
		if n := sysInt("hw.ncpu"); n > 0 {
			s.CPU = min(100, sum/float64(n))
		}
	}
	if out, err := sysOutput("vm_stat"); err == nil {
		s.MemUsed = memUsed(out, sysInt("hw.memsize"))
	}
	s.ModelBytes, s.Models = loadedModels()
	llm.AppendJSONL("machine-", s.At, s)
}

// ReadSamples returns the machine samples between from and to, oldest first.
func ReadSamples(from, to time.Time) []Sample {
	var out []Sample
	llm.ReadJSONL("machine-", from, to, func(line []byte) {
		var s Sample
		if json.Unmarshal(line, &s) == nil && !s.At.Before(from) && !s.At.After(to) {
			out = append(out, s)
		}
	})
	sort.Slice(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out
}

// Usage is how well MachineFriends used the Mac over a stretch of time.
type Usage struct {
	From, To     time.Time
	Measured     time.Duration // covered by samples
	Free         time.Duration // the Mac was free for local work
	Working      time.Duration // free, and a local task was running
	IdleNothing  time.Duration // free, nothing queued
	IdleWaiting  time.Duration // free, tasks queued but none could start
	Busy         map[string]time.Duration
	GPU, CPU     float64 // averages while working
	ModelBytes   float64 // average while working
	MemUsed      float64 // average while working, %
	TotalMemory  int64
	PromptTokens int
	OutputTokens int
	PromptTime   time.Duration
	EvalTime     time.Duration
	BytesRead    float64 // output tokens × weights: memory read while generating
	ByModel      map[string][2]float64
}

// ComputeUsage adds up samples (each counts until the next, at most 90 s)
// and token records.
func ComputeUsage(samples []Sample, tokens []llm.TokenRecord, weights map[string]int64, from, to time.Time, totalMemory int64) Usage {
	u := Usage{From: from, To: to, Busy: map[string]time.Duration{}, TotalMemory: totalMemory, ByModel: map[string][2]float64{}}
	var gpu, cpu, model, mem float64
	for i, s := range samples {
		dt := sampleEvery
		if i+1 < len(samples) {
			dt = min(samples[i+1].At.Sub(s.At), 3*sampleEvery)
		}
		if end := s.At.Add(dt); end.After(to) {
			dt = to.Sub(s.At)
		}
		if dt <= 0 {
			continue
		}
		u.Measured += dt
		if !s.Free {
			why := "busy"
			if len(s.Reasons) > 0 {
				why = s.Reasons[0]
			}
			u.Busy[why] += dt
			continue
		}
		u.Free += dt
		switch {
		case s.Local > 0:
			u.Working += dt
			w := dt.Seconds()
			gpu += s.GPU * w
			cpu += s.CPU * w
			model += float64(s.ModelBytes) * w
			mem += s.MemUsed * w
		case s.Queued > 0:
			u.IdleWaiting += dt
		default:
			u.IdleNothing += dt
		}
	}
	if w := u.Working.Seconds(); w > 0 {
		u.GPU, u.CPU, u.ModelBytes, u.MemUsed = gpu/w, cpu/w, model/w, mem/w
	}
	for _, t := range tokens {
		u.PromptTokens += t.PromptTokens
		u.OutputTokens += t.OutputTokens
		u.PromptTime += time.Duration(t.PromptMS) * time.Millisecond
		u.EvalTime += time.Duration(t.EvalMS) * time.Millisecond
		size := t.WeightsBytes
		if size == 0 {
			size = weights[t.Model]
		}
		u.BytesRead += float64(t.OutputTokens) * float64(size)
		m := u.ByModel[t.Model]
		m[0] += float64(t.OutputTokens)
		m[1] += float64(t.EvalMS) / 1000
		u.ByModel[t.Model] = m
	}
	return u
}

// peakBandwidth is the chip's memory bandwidth in GB/s, from the config or
// Apple's published figures; 0 when unknown.
func peakBandwidth(cfg config.Config, chip string) float64 {
	if cfg.Worker.MemoryBandwidthGBs > 0 {
		return cfg.Worker.MemoryBandwidthGBs
	}
	known := map[string]float64{
		"Apple M1": 68, "Apple M1 Pro": 200, "Apple M1 Max": 400, "Apple M1 Ultra": 800,
		"Apple M2": 100, "Apple M2 Pro": 200, "Apple M2 Max": 400, "Apple M2 Ultra": 800,
		"Apple M3": 100, "Apple M3 Pro": 150, "Apple M3 Max": 400, "Apple M3 Ultra": 819,
		"Apple M4": 120, "Apple M4 Pro": 273, "Apple M4 Max": 546, "Apple M5": 153,
	}
	return known[strings.TrimSpace(chip)]
}

func hours(d time.Duration) string {
	if d < time.Hour {
		return fmt.Sprintf("%.0f min", d.Minutes())
	}
	return fmt.Sprintf("%.1f h", d.Hours())
}

func pct(a, b time.Duration) int {
	if b <= 0 {
		return 0
	}
	return int(100 * a / b)
}

func count(n int) string {
	switch {
	case n >= 1e6:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1e4:
		return fmt.Sprintf("%.0fk", float64(n)/1e3)
	}
	return strconv.Itoa(n)
}

// UsageLine is the one-line summary for status.
func UsageLine(u Usage) string {
	if u.Measured == 0 {
		return "usage: no samples yet (the worker records them every 30 s)"
	}
	return fmt.Sprintf("usage, last %s: Mac free %s, working %s of it (%d%%), GPU %.0f%% while working, %s tokens generated",
		hours(u.To.Sub(u.From)), hours(u.Free), hours(u.Working), pct(u.Working, u.Free), u.GPU, count(u.OutputTokens))
}

// UsageReport is the full report for `machinefriends usage`.
func UsageReport(cfg config.Config, u Usage, chip string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s to %s", u.From.Format("Jan 2 15:04"), u.To.Format("Jan 2 15:04"))
	if span := u.To.Sub(u.From); u.Measured < span*9/10 {
		fmt.Fprintf(&b, " (measured %s of it: the worker records a sample every 30 s while it runs)", hours(u.Measured))
	}
	b.WriteString("\n")
	if u.Measured == 0 {
		b.WriteString("no samples yet\n")
		return b.String()
	}
	fmt.Fprintf(&b, "  Mac free for local work %s; MachineFriends used %s of it (%d%%)\n", hours(u.Free), hours(u.Working), pct(u.Working, u.Free))
	if idle := u.IdleNothing + u.IdleWaiting; idle > 0 {
		fmt.Fprintf(&b, "  free but idle %s: nothing queued %s, tasks waiting but unable to start %s\n", hours(idle), hours(u.IdleNothing), hours(u.IdleWaiting))
	}
	if len(u.Busy) > 0 {
		var parts []string
		var total time.Duration
		for why, d := range u.Busy {
			total += d
			parts = append(parts, fmt.Sprintf("%s %s", why, hours(d)))
		}
		sort.Strings(parts)
		fmt.Fprintf(&b, "  busy %s: %s\n", hours(total), strings.Join(parts, ", "))
	}
	if u.Working > 0 {
		line := fmt.Sprintf("  while working: GPU %.0f%%, CPU %.0f%%, memory in use %.0f%%", u.GPU, u.CPU, u.MemUsed)
		if u.TotalMemory > 0 {
			line += fmt.Sprintf(", models holding %.0f of %.0f GB", u.ModelBytes/1e9, float64(u.TotalMemory)/1e9)
		}
		b.WriteString(line + "\n")
	}
	if u.OutputTokens > 0 || u.PromptTokens > 0 {
		gen, read := 0.0, 0.0
		if u.EvalTime > 0 {
			gen = float64(u.OutputTokens) / u.EvalTime.Seconds()
		}
		if u.PromptTime > 0 {
			read = float64(u.PromptTokens) / u.PromptTime.Seconds()
		}
		fmt.Fprintf(&b, "  local models: %s tokens generated at %.0f tok/s, %s prompt tokens read at %.0f tok/s\n",
			count(u.OutputTokens), gen, count(u.PromptTokens), read)
		if u.BytesRead > 0 && u.EvalTime > 0 {
			gbs := u.BytesRead / u.EvalTime.Seconds() / 1e9
			line := fmt.Sprintf("  memory read while generating ≈ %.0f GB/s", gbs)
			if peak := peakBandwidth(cfg, chip); peak > 0 {
				line += fmt.Sprintf(" of the %s's %.0f GB/s (%.0f%%)", strings.TrimPrefix(chip, "Apple "), peak, 100*gbs/peak)
			} else {
				line += " (set worker.memory_bandwidth_gbs to compare with the chip's peak)"
			}
			b.WriteString(line + "; an estimate: tokens/s × model size\n")
		}
		type mstat struct {
			name     string
			tok, sec float64
		}
		var ms []mstat
		for name, v := range u.ByModel {
			ms = append(ms, mstat{name, v[0], v[1]})
		}
		sort.Slice(ms, func(i, j int) bool { return ms[i].tok > ms[j].tok })
		var parts []string
		for _, m := range ms[:min(4, len(ms))] {
			rate := 0.0
			if m.sec > 0 {
				rate = m.tok / m.sec
			}
			parts = append(parts, fmt.Sprintf("%s %s tok at %.0f tok/s", m.name, count(int(m.tok)), rate))
		}
		b.WriteString("  by model: " + strings.Join(parts, "; ") + "\n")
	}
	if u.IdleNothing > time.Hour {
		fmt.Fprintf(&b, "  room for more: the Mac sat free with nothing to do for %s\n", hours(u.IdleNothing))
	}
	return b.String()
}
