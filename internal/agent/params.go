package agent

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/baldur/machinefriends/internal/llm"
	"github.com/baldur/machinefriends/internal/ui"
)

// paramDef describes a sampling/runtime option Ollama accepts per request.
type paramDef struct {
	Name  string
	short string // label in column headers
	IsInt bool
	Help  string
}

// KnownParams are the options a slot can set with /set. Order is the
// display order.
var KnownParams = []paramDef{
	{"temperature", "temp", false, "randomness; lower = more predictable (0-2)"},
	{"top_p", "top_p", false, "sample from the smallest set of tokens covering this probability (0-1)"},
	{"top_k", "top_k", true, "sample from the k most likely tokens"},
	{"min_p", "min_p", false, "drop tokens less likely than this fraction of the top token (0-1)"},
	{"repeat_penalty", "rep", false, "penalise repeated tokens; keep near 1.0 for code"},
	{"repeat_last_n", "rep_n", true, "how far back repeat_penalty looks (tokens)"},
	{"presence_penalty", "pres", false, "penalise tokens that already appeared"},
	{"frequency_penalty", "freq", false, "penalise tokens by how often they appeared"},
	{"seed", "seed", true, "fixed random seed, for reproducible comparisons"},
	{"num_predict", "max", true, "maximum tokens in the reply (-1 = unlimited)"},
}

var paramAliases = map[string]string{
	"temp": "temperature", "topp": "top_p", "topk": "top_k", "minp": "min_p",
	"rep": "repeat_penalty", "max": "num_predict", "max_tokens": "num_predict",
}

func LookupParam(name string) (paramDef, bool) {
	name = strings.ToLower(name)
	if a, ok := paramAliases[name]; ok {
		name = a
	}
	for _, p := range KnownParams {
		if p.Name == name {
			return p, true
		}
	}
	return paramDef{}, false
}

// parseParamValue converts a value for a known option to the right type.
func parseParamValue(p paramDef, v string) (any, error) {
	if p.IsInt {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("%s needs a whole number, got %q", p.Name, v)
		}
		return n, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return nil, fmt.Errorf("%s needs a number, got %q", p.Name, v)
	}
	return f, nil
}

func FormatValue(v any) string {
	switch x := v.(type) {
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case string:
		return x
	}
	return fmt.Sprint(v)
}

// Setting is one key=value assignment from /set, /add or /fork.
type Setting struct{ Key, Value string }

func ParseSettings(args []string) ([]Setting, error) {
	var out []Setting
	for _, a := range args {
		k, v, ok := strings.Cut(a, "=")
		if !ok || k == "" || v == "" {
			return nil, fmt.Errorf("expected key=value, got %q", a)
		}
		out = append(out, Setting{strings.ToLower(k), v})
	}
	return out, nil
}

// ApplySettings changes a slot. Besides sampling options it understands
// model=, ctx= (num_ctx) and mode=.
func ApplySettings(a *Agent, settings []Setting) error {
	for _, s := range settings {
		switch s.Key {
		case "model":
			a.Model = s.Value
		case "ctx", "num_ctx":
			n, err := strconv.Atoi(strings.TrimSuffix(strings.ToLower(s.Value), "k"))
			if err != nil || n <= 0 {
				return fmt.Errorf("ctx needs a positive number like 32768 or 32k, got %q", s.Value)
			}
			if strings.HasSuffix(strings.ToLower(s.Value), "k") {
				n *= 1024
			}
			a.NumCtx = n
		case "mode":
			if !IsMode(s.Value) {
				return fmt.Errorf("mode is chat, guide, agent or code, got %q", s.Value)
			}
			a.Mode = s.Value
		case "think":
			switch v := strings.ToLower(s.Value); v {
			case "on", "off", "hide":
				a.Think = v
			case "default", "auto":
				a.Think = ""
			default:
				return fmt.Errorf("think is on, off or hide (or default), got %q", s.Value)
			}
		default:
			p, ok := LookupParam(s.Key)
			if !ok {
				return fmt.Errorf("unknown setting %q (see /params)", s.Key)
			}
			v, err := parseParamValue(p, s.Value)
			if err != nil {
				return err
			}
			if a.Options == nil {
				a.Options = map[string]any{}
			}
			a.Options[p.Name] = v
		}
	}
	return nil
}

// ParamView is one parameter as shown to the user: its effective value and
// where it comes from.
type ParamView struct {
	Def    paramDef
	Value  string
	Source string // "slot" (set by you), "model" (Modelfile default) or ""
}

// EffectiveParams lists the parameters that have a value, from the slot or
// the model's defaults. Parameters with neither are left out.
func EffectiveParams(a *Agent) []ParamView {
	info, _ := llm.CachedModelInfo(a.Model)
	var out []ParamView
	for _, p := range KnownParams {
		if v, ok := a.Options[p.Name]; ok {
			out = append(out, ParamView{p, FormatValue(v), "slot"})
		} else if v, ok := info.Params[p.Name]; ok {
			out = append(out, ParamView{p, v, "model"})
		}
	}
	return out
}

// ParamLine is the compact parameter summary in a column header: values you
// set are highlighted, model defaults are dimmed.
func ParamLine(a *Agent) string {
	views := EffectiveParams(a)
	if len(views) == 0 && a.Think == "" {
		return ui.ColorDim + "model defaults" + ui.ColorReset
	}
	var parts []string
	if a.Think != "" {
		parts = append(parts, ui.ColorCyan+"think "+a.Think+ui.ColorReset)
	}
	for _, v := range views {
		if v.Source == "slot" {
			parts = append(parts, ui.ColorCyan+v.Def.short+" "+v.Value+ui.ColorReset)
		} else {
			parts = append(parts, ui.ColorDim+v.Def.short+" "+v.Value+ui.ColorReset)
		}
	}
	return strings.Join(parts, " ")
}

// optionsFor builds the options sent to Ollama for a slot.
func optionsFor(a *Agent) map[string]any {
	opts := map[string]any{"num_ctx": a.NumCtx}
	keys := make([]string, 0, len(a.Options))
	for k := range a.Options {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		opts[k] = a.Options[k]
	}
	return opts
}

// Header describes a slot for the top of a reply.
func Header(a *Agent) string {
	return fmt.Sprintf("%s · %s · %s · %s", a.Name, a.Model, a.Mode, ui.StripANSI(ParamLine(a)))
}

// IsMode reports whether m is a slot mode: chat (just talk), guide (answers
// questions about MachineFriends, can read files) or agent (messages become
// worklist tasks).
func IsMode(m string) bool { return m == "chat" || m == "guide" || m == "agent" || m == "code" }
