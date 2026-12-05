package ui

import (
	"io"
	"os"
	"strings"
	"testing"
)

func TestPlainUIStacksParallelReplies(t *testing.T) {
	r, w, _ := os.Pipe()
	stdout := os.Stdout
	os.Stdout = w
	u := NewPlainUI(nil)
	u.SlotBegin("a", "A", "q")
	u.SlotBegin("b", "B", "q")
	u.SlotText("b", "b-text ")
	u.SlotText("a", "a-one ")
	u.SlotEnd("b", "b-done")
	u.SlotText("a", "a-two")
	u.SlotEnd("a", "a-done")
	w.Close()
	os.Stdout = stdout
	raw, _ := io.ReadAll(r)
	out := StripANSI(string(raw))

	order := []string{"A", "a-one", "a-two", "a-done", "B", "b-text", "b-done"}
	pos := 0
	for _, want := range order {
		i := strings.Index(out[pos:], want)
		if i < 0 {
			t.Fatalf("expected %q after position %d in:\n%s", want, pos, out)
		}
		pos += i + len(want)
	}
}
