package agent

import (
	"testing"
)

func TestApplySettings(t *testing.T) {
	a := NewAgent("m", 8000)
	err := ApplySettings(a, []Setting{{"temp", "0.3"}, {"top_k", "40"}, {"ctx", "16k"}, {"model", "other"}, {"mode", "chat"}, {"seed", "7"}})
	if err != nil {
		t.Fatal(err)
	}
	if a.Options["temperature"] != 0.3 || a.Options["top_k"] != 40 || a.Options["seed"] != 7 {
		t.Errorf("options = %v", a.Options)
	}
	if a.NumCtx != 16384 || a.Model != "other" || a.Mode != "chat" {
		t.Errorf("got ctx=%d model=%s mode=%s", a.NumCtx, a.Model, a.Mode)
	}
	for _, bad := range []Setting{{"top_k", "1.5"}, {"temp", "hot"}, {"bogus", "1"}, {"mode", "x"}, {"ctx", "-1"}} {
		if err := ApplySettings(a, []Setting{bad}); err == nil {
			t.Errorf("%v should be rejected", bad)
		}
	}
	if _, err := ParseSettings([]string{"temp"}); err == nil {
		t.Error("missing = should be rejected")
	}
}
