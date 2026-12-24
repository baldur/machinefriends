package worker

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/baldur/machinefriends/internal/agent"
	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/llm"
	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/tools"
	"github.com/baldur/machinefriends/internal/ui"
)

// Data tasks work on input files attached at submit time (copied into the
// task's folder, so the model sees a fixed snapshot). The contract says how:
//
//	per_item: one result per input file with the contract's fields (e.g.
//	          label: "cat|dog|bird|none"), written to out/results.jsonl
//	          and out/results.csv. Images go to a vision model.
//	whole:    one result from all inputs together (a summary, a comparison),
//	          written to out/result.md.
//
// Evaluation checks per-item results mechanically (every item done, values
// allowed) and has a second model judge a sample of items itself. With
// --rigor thorough a second model does its own pass over every item, and the
// agreement between the two is the strongest evidence.

const (
	maxItemChars  = 8000  // text per item sent to the model
	maxWholeChars = 60000 // text of all inputs together
	maxWholeImgs  = 8
	evalSample    = 5
	imageMaxSide  = 1024
)

func dataContext(t *queue.Task) string {
	files := queue.InputFiles(t.ID)
	var b strings.Builder
	fmt.Fprintf(&b, "The task has %d input file(s)", len(files))
	images := 0
	for _, f := range files {
		if queue.IsImage(f) {
			images++
		}
	}
	if images > 0 {
		fmt.Fprintf(&b, ", %d of them images", images)
	}
	b.WriteString(":\n")
	for i, f := range files {
		if i == 40 {
			fmt.Fprintf(&b, "  ... and %d more\n", len(files)-40)
			break
		}
		b.WriteString("  " + f + "\n")
	}
	b.WriteString(`The work is done either "per_item" (one result per input file, with named fields, e.g. a label for each photo) or "whole" (one result from all inputs together). In the contract, set "mode" and, for per_item, "fields": {"name": "what it holds; for a fixed set of values write them as a|b|c; for numbers write number"}.` + "\n")
	if len(t.Schema) > 0 {
		data, _ := json.Marshal(t.Schema)
		b.WriteString("The person fixed the per-item fields: " + string(data) + ". Use exactly these.\n")
	}
	return b.String()
}

// --- inputs ---

// loadImage returns an input image as base64, scaled down and converted to
// JPEG with macOS's sips when that helps (photos are large; HEIC isn't
// accepted by models). Conversions are cached next to the inputs.
func loadImage(t *queue.Task, rel string) (string, error) {
	src := filepath.Join(queue.InputsDir(t.ID), rel)
	cache := filepath.Join(queue.TaskDir(t.ID), "images", strings.ReplaceAll(rel, string(filepath.Separator), "__")+".jpg")
	if _, err := os.Stat(cache); err != nil {
		os.MkdirAll(filepath.Dir(cache), 0755)
		if _, lookErr := exec.LookPath("sips"); lookErr == nil {
			exec.Command("sips", "-s", "format", "jpeg", "-Z", strconv.Itoa(imageMaxSide), src, "--out", cache).Run()
			padToAspect(cache)
		}
	}
	path := cache
	if _, err := os.Stat(cache); err != nil {
		path = src // no sips: send the original
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(data), nil
}

// maxRefusedInARow: a data task fails when the model refuses this many
// items in a row; fewer are recorded as those items' errors.
const maxRefusedInARow = 3

// maxAspect is the most one side of an image sent to a model may exceed the
// other by. Models refuse extreme shapes (a 1-pixel spacer, a banner strip:
// Ollama's qwen models stop at 200:1), and one refused image would fail a
// whole batch; a narrower margin keeps every model happy.
const maxAspect = 20

// padToAspect pads a long, thin image with white so that neither side is
// more than maxAspect times the other.
func padToAspect(path string) {
	out, err := exec.Command("sips", "-g", "pixelWidth", "-g", "pixelHeight", path).Output()
	if err != nil {
		return
	}
	var w, h int
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 {
			switch f[0] {
			case "pixelWidth:":
				w, _ = strconv.Atoi(f[1])
			case "pixelHeight:":
				h, _ = strconv.Atoi(f[1])
			}
		}
	}
	if w <= 0 || h <= 0 {
		return
	}
	nw, nh := w, h
	switch {
	case w > h*maxAspect:
		nh = (w + maxAspect - 1) / maxAspect
	case h > w*maxAspect:
		nw = (h + maxAspect - 1) / maxAspect
	default:
		return
	}
	exec.Command("sips", "-p", strconv.Itoa(nh), strconv.Itoa(nw), "--padColor", "FFFFFF", path, "--out", path).Run()
}

func readText(t *queue.Task, rel string, limit int) string {
	data, err := os.ReadFile(filepath.Join(queue.InputsDir(t.ID), rel))
	if err != nil {
		return "(unreadable: " + err.Error() + ")"
	}
	if !utf8.Valid(data[:min(len(data), 4096)]) {
		return "(a binary file)"
	}
	return tools.TruncateMiddle(string(data), limit)
}

// itemMessage is one input file as a message for the model.
func itemMessage(t *queue.Task, rel, text string) (llm.Message, error) {
	m := llm.Message{Role: "user"}
	if queue.IsImage(rel) {
		img, err := loadImage(t, rel)
		if err != nil {
			return m, err
		}
		m.Images = []string{img}
		m.Content = text + "\n\nITEM: " + rel + " (the attached image)"
		return m, nil
	}
	m.Content = text + "\n\nITEM: " + rel + "\n```\n" + readText(t, rel, maxItemChars) + "\n```"
	return m, nil
}

// --- per-item results ---

type itemResult struct {
	Item   string
	Fields map[string]string
	Error  string
}

func resultsPath(id string, pass int) string {
	name := "results.jsonl"
	if pass > 0 {
		name = fmt.Sprintf("results.%d.jsonl", pass+1)
	}
	return filepath.Join(queue.OutDir(id), name)
}

func readResults(path string) map[string]itemResult {
	out := map[string]itemResult{}
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var raw map[string]string
		if json.Unmarshal(sc.Bytes(), &raw) != nil || raw["item"] == "" {
			continue
		}
		r := itemResult{Item: raw["item"], Error: raw["_error"], Fields: map[string]string{}}
		for k, v := range raw {
			if k != "item" && !strings.HasPrefix(k, "_") { // _error, _model, _check
				r.Fields[k] = v
			}
		}
		out[r.Item] = r
	}
	return out
}

// allowedValues returns the values a field may take ("a|b|c"), or nil.
func allowedValues(spec string) []string {
	spec = strings.TrimSpace(spec)
	if !strings.Contains(spec, "|") || strings.Contains(spec, " ") && !strings.Contains(spec, " | ") {
		return nil
	}
	var out []string
	for _, v := range strings.Split(spec, "|") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// checkItem validates a model's answer for one item against the fields and
// normalises allowed values to their spelling in the contract.
func checkItem(reply string, fields map[string]string) (map[string]string, string) {
	var raw map[string]any
	if !parseJSONReply(reply, &raw) {
		return nil, "the reply was not a JSON object"
	}
	out := map[string]string{}
	for name, spec := range fields {
		v, ok := raw[name]
		if !ok {
			return nil, fmt.Sprintf("missing field %q", name)
		}
		s := strings.TrimSpace(fmt.Sprint(v))
		if allowed := allowedValues(spec); allowed != nil {
			match := ""
			for _, a := range allowed {
				if strings.EqualFold(a, s) {
					match = a
				}
			}
			if match == "" {
				return nil, fmt.Sprintf("field %q is %q; it must be one of %s", name, s, strings.Join(allowed, ", "))
			}
			s = match
		} else if strings.EqualFold(strings.TrimSpace(spec), "number") {
			if _, err := strconv.ParseFloat(s, 64); err != nil {
				return nil, fmt.Sprintf("field %q must be a number, got %q", name, s)
			}
		}
		out[name] = s
	}
	return out, ""
}

func fieldsPrompt(fields map[string]string) string {
	names := make([]string, 0, len(fields))
	for n := range fields {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	b.WriteString("Reply with JSON only, one object with these fields:\n{")
	for i, n := range names {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "%q: %s", n, fields[n])
	}
	b.WriteString("}")
	return b.String()
}

// controlled returns errPaused or errCancelled when the worker asked.
func controlled(id string) error {
	cur, err := queue.Read(id)
	if err != nil {
		return err
	}
	switch cur.Control {
	case "pause":
		return errPaused
	case "cancel":
		return errCancelled
	}
	return nil
}

// runDataTask is the execute stage of a data task.
func runDataTask(ctx context.Context, t *queue.Task, spec config.ModelSpec, opts map[string]any, onStats func(llm.Stats), fu *fileUI) stageResult {
	if err := os.MkdirAll(queue.OutDir(t.ID), 0755); err != nil {
		return plain("failed", err.Error())
	}
	if t.Contract == nil || t.Contract.Mode != "per_item" || len(t.Contract.Fields) == 0 {
		return runWholeData(ctx, t, spec, opts, onStats)
	}
	pass := len(t.Passes) // 0: the first pass; 1: a second, independent one
	path := resultsPath(t.ID, pass)
	done := readResults(path)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return plain("failed", err.Error())
	}
	defer f.Close()

	a := roleAgent(spec, opts, 1)
	a.OnStats = onStats
	instruction := executeInstruction(t) + "\n\nDo the task for ONE item: the one below. " + fieldsPrompt(t.Contract.Fields)
	items := queue.InputFiles(t.ID)
	checks := readChecks(t.ID)
	ui.Current.SlotBegin(a.Name, fmt.Sprintf("execute · %s · %d items", spec.Name, len(items)), t.Prompt)
	errorsN, refusedInARow := 0, 0
	for i, item := range items {
		if _, ok := done[item]; ok {
			continue
		}
		if err := controlled(t.ID); err != nil {
			return plain(errorOutcome(ctx, err))
		}
		fu.progress(fmt.Sprintf("item %d/%d: %s", i+1, len(items), item), 0)
		itemInstruction := instruction
		if c := checks[item]; c.Redone && c.Why != "" {
			itemInstruction += "\n\nA reviewer judged your previous answer for this item wrong: " + c.Why
		}
		m, err := itemMessage(t, item, itemInstruction)
		if err != nil {
			return plain("failed", err.Error())
		}
		msgs := []llm.Message{m}
		var fields map[string]string
		problem := ""
		for try := 0; try < 2; try++ {
			reply, err := a.Call(ctx, msgs, nil, false)
			if err != nil {
				out, sum := errorOutcome(ctx, err)
				// The model refused this item (e.g. an image it can't take):
				// that item gets an error, the batch carries on. Several in a
				// row is the model or the server, not the items.
				if out != "failed" || refusedInARow+1 >= maxRefusedInARow {
					return plain(out, sum)
				}
				refusedInARow++
				problem = "the model refused this item: " + ui.TruncRunes(sum, 200)
				break
			}
			refusedInARow = 0
			if fields, problem = checkItem(reply.Content, t.Contract.Fields); problem == "" {
				break
			}
			msgs = append(msgs, llm.Message{Role: "assistant", Content: reply.Content},
				llm.Message{Role: "user", Content: "That reply can't be used: " + problem + ". " + fieldsPrompt(t.Contract.Fields)})
		}
		rec := map[string]string{"item": item, "_model": spec.Name}
		if problem != "" {
			rec["_error"] = problem
			errorsN++
		}
		for k, v := range fields {
			rec[k] = v
		}
		line, _ := json.Marshal(rec)
		f.Write(append(line, '\n'))
		ui.Current.Print(fmt.Sprintf("%s: %v %s\n", item, fields, problem))
	}
	summary := summarizeResults(readResults(path), t.Contract.Fields)
	if errorsN > 0 {
		summary += fmt.Sprintf(" (%d unusable replies)", errorsN)
	}
	second := t.Rigor == "thorough" && pass == 0
	return stageResult{"executed", summary, func(t *queue.Task) {
		t.Passes = append(t.Passes, spec.Name)
		if second {
			t.Status, t.Note = queue.StatusQueued, "first pass by "+spec.Name+"; next: a second, independent pass"
			return
		}
		writeCSV(t)
		t.Result, t.Executor = summary, t.Passes[0]
		t.Artifacts = []string{filepath.Join(queue.OutDir(t.ID), "results.csv"), resultsPath(t.ID, 0)}
		t.Stage, t.Status, t.Note = queue.StageEvaluate, queue.StatusQueued, "all items done; next: evaluate"
	}}
}

// summarizeResults counts the values of fixed-choice fields.
func summarizeResults(res map[string]itemResult, fields map[string]string) string {
	var parts []string
	for name, spec := range fields {
		if allowedValues(spec) == nil {
			continue
		}
		counts := map[string]int{}
		for _, r := range res {
			if r.Error == "" {
				counts[r.Fields[name]]++
			}
		}
		var cs []string
		for v, n := range counts {
			cs = append(cs, fmt.Sprintf("%s %d", v, n))
		}
		sort.Strings(cs)
		parts = append(parts, name+": "+strings.Join(cs, ", "))
	}
	sort.Strings(parts)
	s := fmt.Sprintf("%d items", len(res))
	if len(parts) > 0 {
		s += " · " + strings.Join(parts, " · ")
	}
	return s
}

// writeCSV writes out/results.csv: one row per item, and with two passes
// the second pass's values and whether they agree.
func writeCSV(t *queue.Task) {
	first := readResults(resultsPath(t.ID, 0))
	var second map[string]itemResult
	if len(t.Passes) > 1 {
		second = readResults(resultsPath(t.ID, 1))
	}
	names := make([]string, 0, len(t.Contract.Fields))
	for n := range t.Contract.Fields {
		names = append(names, n)
	}
	sort.Strings(names)
	header := append([]string{"item"}, names...)
	if second != nil {
		for _, n := range names {
			header = append(header, n+"_2")
		}
		header = append(header, "agree")
	}
	header = append(header, "check", "error")
	checks := readChecks(t.ID)
	f, err := os.Create(filepath.Join(queue.OutDir(t.ID), "results.csv"))
	if err != nil {
		return
	}
	defer f.Close()
	w := csv.NewWriter(f)
	w.Write(header)
	for _, item := range queue.InputFiles(t.ID) {
		r := first[item]
		row := []string{item}
		for _, n := range names {
			row = append(row, r.Fields[n])
		}
		errText := r.Error
		if second != nil {
			r2 := second[item]
			for _, n := range names {
				row = append(row, r2.Fields[n])
			}
			row = append(row, strconv.FormatBool(agrees(r, r2, t.Contract.Fields)))
			if r2.Error != "" {
				errText = strings.TrimSpace(errText + " second pass: " + r2.Error)
			}
		}
		c, checked := checks[item]
		w.Write(append(row, checkLabel(c, checked), errText))
	}
	w.Flush()
}

// agrees compares two results on their fixed-choice and number fields (free
// text rarely matches word for word, so it isn't compared).
func agrees(a, b itemResult, fields map[string]string) bool {
	if a.Error != "" || b.Error != "" {
		return false
	}
	compared := false
	for name, spec := range fields {
		switch {
		case allowedValues(spec) != nil:
			compared = true
			if !strings.EqualFold(a.Fields[name], b.Fields[name]) {
				return false
			}
		case strings.EqualFold(strings.TrimSpace(spec), "number"):
			compared = true
			x, _ := strconv.ParseFloat(a.Fields[name], 64)
			y, _ := strconv.ParseFloat(b.Fields[name], 64)
			if d := x - y; d > 0.05*max(1, x) || -d > 0.05*max(1, x) {
				return false
			}
		}
	}
	return compared
}

func runWholeData(ctx context.Context, t *queue.Task, spec config.ModelSpec, opts map[string]any, onStats func(llm.Stats)) stageResult {
	m := llm.Message{Role: "user"}
	var b strings.Builder
	b.WriteString(executeInstruction(t) + "\n\nINPUTS:\n")
	budget := maxWholeChars
	for _, f := range queue.InputFiles(t.ID) {
		if queue.IsImage(f) {
			if len(m.Images) < maxWholeImgs {
				if img, err := loadImage(t, f); err == nil {
					m.Images = append(m.Images, img)
					fmt.Fprintf(&b, "- %s: attached image %d\n", f, len(m.Images))
					continue
				}
			}
			fmt.Fprintf(&b, "- %s: (image not attached)\n", f)
			continue
		}
		text := readText(t, f, max(500, budget))
		budget -= len(text)
		fmt.Fprintf(&b, "\n--- %s ---\n%s\n", f, text)
	}
	m.Content = b.String()
	a := roleAgent(spec, opts, 1)
	a.OnStats = onStats
	ui.Current.SlotBegin(a.Name, "execute · "+spec.Name, t.Prompt)
	reply, err := a.Call(ctx, []llm.Message{m}, nil, true)
	if err != nil {
		return plain(errorOutcome(ctx, err))
	}
	answer := strings.TrimSpace(agent.ReThink.ReplaceAllString(reply.Content, ""))
	out := filepath.Join(queue.OutDir(t.ID), "result.md")
	if err := os.WriteFile(out, []byte(answer+"\n"), 0644); err != nil {
		return plain("failed", err.Error())
	}
	return stageResult{"executed", ui.TruncRunes(answer, 200), func(t *queue.Task) {
		t.Result, t.Executor, t.Artifacts = answer, spec.Name, []string{out}
		t.Stage, t.Status, t.Note = queue.StageEvaluate, queue.StatusQueued, "done by "+spec.Name+"; next: evaluate"
	}}
}

// --- evaluating per-item results ---

// itemHeading is how an evaluator often names an item: the heading it was
// shown ("ITEM 2: b.txt"), or only its number ("2", "item 2").
var itemHeading = regexp.MustCompile(`(?i)^\s*(?:item\s*(\d+)\s*(?:[:.)\-–—]\s*(.*?))?|(\d+))\s*$`)

// sampledItem is the sampled item an evaluator's name refers to. The
// number in a heading wins over the name after it: models copy the number
// from the heading but sometimes the wrong name.
func sampledItem(name string, sample []string) string {
	if slices.Contains(sample, name) {
		return name
	}
	m := itemHeading.FindStringSubmatch(name)
	if m == nil {
		return name
	}
	if n, err := strconv.Atoi(m[1] + m[3]); err == nil && n >= 1 && n <= len(sample) {
		return sample[n-1]
	}
	return m[2]
}

var (
	reItemObject = regexp.MustCompile(`\{[^{}]*"item"\s*:[^{}]*\}`)
	reSummary    = regexp.MustCompile(`"summary"\s*:\s*("(?:[^"\\]|\\.)*")`)
)

// salvageJudgement reads the item judgements that are well formed out of a
// reply whose JSON as a whole is not.
func salvageJudgement(reply string) sampleJudgement {
	var j sampleJudgement
	reply = agent.ReThink.ReplaceAllString(reply, "")
	for _, m := range reItemObject.FindAllString(reply, -1) {
		var it struct {
			Item    string `json:"item"`
			Correct bool   `json:"correct"`
			Why     string `json:"why"`
		}
		if json.Unmarshal([]byte(m), &it) == nil && it.Item != "" {
			j.Items = append(j.Items, it)
		}
	}
	if m := reSummary.FindStringSubmatch(reply); m != nil {
		_ = json.Unmarshal([]byte(m[1]), &j.Summary)
	}
	return j
}

type sampleJudgement struct {
	Items []struct {
		Item    string `json:"item"`
		Correct bool   `json:"correct"`
		Why     string `json:"why"`
	} `json:"items"`
	Summary string `json:"summary"`
}

// sampleItems picks up to n items, the same ones for the same task.
func sampleItems(id string, items []string, n int) []string {
	if len(items) <= n {
		return items
	}
	type scored struct {
		item  string
		score uint32
	}
	var s []scored
	for _, it := range items {
		h := fnv.New32a()
		h.Write([]byte(id + "/" + it))
		s = append(s, scored{it, h.Sum32()})
	}
	sort.Slice(s, func(i, j int) bool { return s[i].score < s[j].score })
	out := make([]string, n)
	for i := range out {
		out[i] = s[i].item
	}
	sort.Strings(out)
	return out
}

func runEvaluateItems(ctx context.Context, t *queue.Task, spec config.ModelSpec, cfg config.Config, opts map[string]any, onStats func(llm.Stats)) stageResult {
	items := queue.InputFiles(t.ID)
	first := readResults(resultsPath(t.ID, 0))
	var flags, evidence []string
	missing, failed := 0, 0
	for _, it := range items {
		r, ok := first[it]
		switch {
		case !ok:
			missing++
		case r.Error != "":
			failed++
		}
	}
	if missing > 0 {
		flags = append(flags, fmt.Sprintf("%d of %d items have no result", missing, len(items)))
	}
	if failed > 0 {
		flags = append(flags, fmt.Sprintf("%d of %d items got unusable replies", failed, len(items)))
	}
	for name, spec := range t.Contract.Fields {
		if allowedValues(spec) == nil || len(items) < 10 {
			continue
		}
		counts := map[string]int{}
		for _, r := range first {
			counts[r.Fields[name]]++
		}
		if len(counts) == 1 {
			flags = append(flags, fmt.Sprintf("every item got the same %s", name))
		}
	}
	agreement := -1.0
	if len(t.Passes) > 1 {
		second := readResults(resultsPath(t.ID, 1))
		agreed := 0
		for _, it := range items {
			if agrees(first[it], second[it], t.Contract.Fields) {
				agreed++
			}
		}
		agreement = float64(agreed) / float64(max(1, len(items)))
		evidence = append(evidence, fmt.Sprintf("%s and %s agreed on %d of %d items (%.0f%%); disagreements are marked in results.csv",
			t.Passes[0], t.Passes[1], agreed, len(items), agreement*100))
	}

	// The evaluator looks at a sample of items itself: items done again
	// after being judged wrong, then a fresh sample of items nobody has
	// checked yet. Items already judged correct aren't checked again.
	checks := readChecks(t.ID)
	var redone, unchecked []string
	for _, it := range items {
		switch c, ok := checks[it]; {
		case ok && c.Redone:
			redone = append(redone, it)
		case !ok:
			unchecked = append(unchecked, it)
		}
	}
	if len(redone) > 2*evalSample {
		redone = sampleItems(t.ID+"/redone", redone, 2*evalSample)
	}
	fresh := evalSample - len(redone)
	if len(redone) > 0 {
		fresh = max(fresh, 2) // keep measuring the items nobody has looked at
	}
	seed := t.ID // the first round's sample stays what it always was
	if r := t.Rounds["revise"]; r > 0 {
		seed = fmt.Sprintf("%s/%d", t.ID, r)
	}
	sample := append(append([]string(nil), redone...), sampleItems(seed, unchecked, max(fresh, 0))...)
	sort.Strings(sample)

	var j sampleJudgement
	readable := true
	if len(sample) > 0 {
		var b strings.Builder
		b.WriteString("You are checking the results of a task done item by item. For each item below, look at the item and decide whether the result given for it is correct according to the contract. Do NOT redo the task beyond checking.\n\n")
		b.WriteString("TASK:\n" + t.Prompt + "\n\nCONTRACT:\n" + contractText(t.Contract) + "\n")
		if len(flags) > 0 {
			b.WriteString("WARNINGS from checking all results automatically:\n- " + strings.Join(flags, "\n- ") + "\n\n")
		}
		msg := llm.Message{Role: "user"}
		for i, it := range sample {
			r := first[it]
			result, _ := json.Marshal(r.Fields)
			if r.Error != "" {
				result = []byte("(no usable result: " + r.Error + ")")
			}
			if queue.IsImage(it) {
				img, err := loadImage(t, it)
				if err != nil {
					continue
				}
				msg.Images = append(msg.Images, img)
				fmt.Fprintf(&b, "ITEM %d: %s (attached image %d)\nRESULT: %s\n\n", i+1, it, len(msg.Images), result)
			} else {
				// The same text the item was done from: a checker that sees less
				// marks what it can't see as invented.
				fmt.Fprintf(&b, "ITEM %d: %s\n```\n%s\n```\nRESULT: %s\n\n", i+1, it, readText(t, it, maxItemChars), result)
			}
		}
		b.WriteString(`Reply with JSON only:
{"items": [{"item": "name", "correct": true | false, "why": "short"}],
 "summary": "one sentence"}`)
		msg.Content = b.String()
		a := roleAgent(spec, opts, 1)
		a.OnStats = onStats
		ui.Current.SlotBegin(a.Name, "evaluate · "+spec.Name, t.Prompt)
		reply, err := a.Call(ctx, []llm.Message{msg}, nil, true)
		if err != nil {
			return plain(errorOutcome(ctx, err))
		}
		if !parseJSONReply(reply.Content, &j) {
			j = salvageJudgement(reply.Content) // one broken entry shouldn't cost the rest
		}
		readable = len(j.Items) > 0
	} else {
		j.Summary = "every item was already checked and judged correct"
	}
	inSample := map[string]bool{}
	for _, it := range sample {
		inSample[it] = true
	}
	correct, judged := 0, 0
	var problems []string
	redo := map[string]bool{} // items to do again
	for i := range j.Items {
		it := &j.Items[i]
		it.Item = sampledItem(it.Item, sample)
		if !inSample[it.Item] {
			continue // a name the evaluator made up
		}
		judged++
		checks[it.Item] = itemCheck{OK: it.Correct, Why: it.Why, By: spec.Name}
		if it.Correct {
			correct++
		} else {
			problems = append(problems, it.Item+": "+it.Why)
			redo[it.Item] = true
		}
	}
	if !readable {
		judged = 0
	}
	accuracy := 1.0
	if judged > 0 {
		accuracy = float64(correct) / float64(judged)
	} else if len(sample) > 0 {
		accuracy = 0
	}
	verdict := queue.VerdictAccepted
	review := queue.Review{Model: spec.Name, Summary: j.Summary, Problems: problems}
	switch {
	case !readable:
		verdict, review.Verdict, review.Summary = queue.VerdictUncertain, "unreadable", "the evaluation could not be read"
	case accuracy < 0.5:
		verdict, review.Verdict = queue.VerdictRejected, "reject"
	case accuracy < 0.8 || missing+failed > 0:
		verdict, review.Verdict = queue.VerdictUncertain, "revise"
	default:
		review.Verdict = "accept"
	}
	if readable && len(sample) > 0 {
		evidence = append(evidence, fmt.Sprintf("%s checked %d sampled items: %d correct", spec.Name, judged, correct))
	}
	if agreement >= 0 && agreement < 0.8 && verdict == queue.VerdictAccepted {
		verdict = queue.VerdictUncertain // the two passes disagree too often
	}
	ui.Current.Print(fmt.Sprintf("\nevaluation by %s: %s (%d/%d sampled items correct)\n", spec.Name, verdict, correct, judged))
	for _, it := range items { // unusable replies and missing results are done again too
		if r, ok := first[it]; !ok || r.Error != "" {
			redo[it] = true
		}
	}

	// Not good enough, with revisions left: only the items judged wrong (and
	// any without a usable result) are done again, by the same model, with
	// the evaluator's reasons. When most of the sample was wrong, the items
	// nobody checked are likely wrong too and are done again as well. Items
	// judged correct stay.
	single := len(t.Passes) <= 1
	if verdict != queue.VerdictAccepted && readable && single && len(redo) > 0 && t.Rounds["revise"] < cfg.Worker.MaxRevisions {
		if accuracy < 0.5 {
			for _, it := range items {
				if _, ok := checks[it]; !ok {
					redo[it] = true
				}
			}
		}
		for it := range redo {
			if c, ok := checks[it]; ok && !c.OK {
				c.Redone = true
				checks[it] = c
			}
		}
		if err := dropResults(resultsPath(t.ID, 0), redo); err != nil {
			return plain("failed", err.Error())
		}
		writeChecks(t.ID, checks)
		kept := 0
		for _, c := range checks {
			if c.OK {
				kept++
			}
		}
		return stageResult{"revise", review.Summary, func(t *queue.Task) {
			t.Reviews = append(t.Reviews, review)
			if t.Rounds == nil {
				t.Rounds = map[string]int{}
			}
			t.Rounds["revise"]++
			t.Passes, t.Judged = nil, nil
			t.Feedback = "- " + strings.Join(problems, "\n- ")
			t.Stage, t.Status = queue.StageExecute, queue.StatusQueued
			t.Note = fmt.Sprintf("%d item(s) sent back by %s (revision %d of %d); %d checked correct are kept",
				len(redo), spec.Name, t.Rounds["revise"], cfg.Worker.MaxRevisions, kept)
		}}
	}

	// Still rejected after the revisions: a stronger model the task may use
	// does the rest again; items judged correct stay. Without one, the
	// rejection is final and the results stay, marked item by item.
	stronger := strengthOf(cfg, t.Executor) + 1
	escalate := verdict == queue.VerdictRejected && stronger <= MaxStrengthFor(cfg, t)
	if escalate {
		if single {
			keep := map[string]bool{}
			for it, c := range checks {
				if c.OK {
					keep[it] = true
				} else {
					delete(checks, it)
				}
			}
			rewriteResults(resultsPath(t.ID, 0), func(item string) bool { return keep[item] }, nil)
			writeChecks(t.ID, checks)
		} else {
			for i := range t.Passes {
				os.Remove(resultsPath(t.ID, i))
			}
			os.Remove(checksPath(t.ID))
		}
	} else {
		writeChecks(t.ID, checks)
		markResults(t.ID, checks)
	}
	ok, wrong := 0, 0
	for _, it := range items {
		if c, has := checks[it]; has && !c.Redone {
			if c.OK {
				ok++
			} else {
				wrong++
			}
		}
	}
	return stageResult{review.Verdict, review.Summary, func(t *queue.Task) {
		t.Reviews = append(t.Reviews, review)
		if escalate {
			t.MinStrength = max(t.MinStrength, stronger)
			t.Passes, t.Result, t.Artifacts, t.Judged = nil, "", nil, nil
			delete(t.Rounds, "revise")
			t.Feedback = "An earlier attempt was rejected: " + review.Summary + "\n- " + strings.Join(problems, "\n- ")
			t.Stage, t.Status, t.Note = queue.StageExecute, queue.StatusQueued,
				fmt.Sprintf("rejected by %s; a model of strength %d+ does the items not yet judged correct (%d kept)", spec.Name, stronger, ok)
			return
		}
		writeCSV(t)
		finalize(t, verdict, flags, false, cfg)
		t.Evidence = append(evidence, t.Evidence...)
		if ok+wrong > 0 {
			t.Evidence = append(t.Evidence, fmt.Sprintf("items checked: %d correct, %d wrong, %d not checked (the check column in results.csv)",
				ok, wrong, len(items)-ok-wrong))
		}
		switch {
		case agreement >= 0:
			t.Confidence = clampConfidence(t.Confidence + (agreement-0.85)*0.6)
		case readable:
			t.Confidence = clampConfidence(t.Confidence + (accuracy-0.9)*0.5)
		}
		if t.Status == queue.StatusFailed {
			return
		}
		t.Status = queue.StatusDone
	}}
}

func clampConfidence(c float64) float64 {
	return min(0.95, max(0.05, float64(int(c*100+0.5))/100))
}
