package worker

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/baldur/machinefriends/internal/queue"
)

// Per-item checks: the evaluator's verdict on each item it looked at, kept
// across rounds in out/checks.json. Items judged correct are kept; items
// judged wrong are done again, alone, with the evaluator's reason; and the
// final results say which items were checked and how they fared, so a
// client can use the good ones even when the batch as a whole isn't
// accepted.

type itemCheck struct {
	OK     bool   `json:"ok"`
	Why    string `json:"why,omitempty"`
	By     string `json:"by"`
	Redone bool   `json:"redone,omitempty"` // judged wrong, done again, not checked again yet
}

func checksPath(id string) string { return filepath.Join(queue.OutDir(id), "checks.json") }

func readChecks(id string) map[string]itemCheck {
	out := map[string]itemCheck{}
	if data, err := os.ReadFile(checksPath(id)); err == nil {
		json.Unmarshal(data, &out)
	}
	return out
}

func writeChecks(id string, c map[string]itemCheck) error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(checksPath(id), data, 0644)
}

// ClearResults removes a data task's results and checks, so it is done
// again from the start.
func ClearResults(id string) {
	for i := 0; i < 2; i++ {
		os.Remove(resultsPath(id, i))
	}
	os.Remove(checksPath(id))
	os.Remove(filepath.Join(queue.OutDir(id), "results.csv"))
}

// checkLabel is an item's check for results.csv and results.jsonl: "ok",
// "wrong: why", or "" when nobody checked it.
func checkLabel(c itemCheck, checked bool) string {
	switch {
	case !checked || c.Redone:
		return ""
	case c.OK:
		return "ok"
	}
	return "wrong: " + c.Why
}

// rewriteResults rewrites a results file line by line: keep decides
// whether an item's line stays, and edit may change it.
func rewriteResults(path string, keep func(item string) bool, edit func(rec map[string]any)) error {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var lines [][]byte
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var rec map[string]any
		if json.Unmarshal(sc.Bytes(), &rec) != nil {
			continue
		}
		item, _ := rec["item"].(string)
		if !keep(item) {
			continue
		}
		if edit != nil {
			edit(rec)
		}
		line, _ := json.Marshal(rec)
		lines = append(lines, line)
	}
	f.Close()
	if err := sc.Err(); err != nil {
		return err
	}
	tmp := path + ".tmp"
	var b strings.Builder
	for _, l := range lines {
		b.Write(l)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(tmp, []byte(b.String()), 0644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// dropResults removes items' results, so the next execution does them again.
func dropResults(path string, drop map[string]bool) error {
	return rewriteResults(path, func(item string) bool { return !drop[item] }, nil)
}

// markResults adds each item's check to results.jsonl as "_check".
func markResults(id string, checks map[string]itemCheck) error {
	return rewriteResults(resultsPath(id, 0), func(string) bool { return true }, func(rec map[string]any) {
		item, _ := rec["item"].(string)
		c, ok := checks[item]
		if label := checkLabel(c, ok); label != "" {
			rec["_check"] = label
		} else {
			delete(rec, "_check")
		}
	})
}
