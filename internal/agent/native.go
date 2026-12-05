package agent

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/baldur/machinefriends/internal/llm"
)

// Native tool calling: the same tools as the tag protocol, described as
// JSON-schema functions for Ollama's "tools" API. Tool calls are converted
// into the same Action values the tag parser produces, so both modes share
// one execution path.

type param struct {
	name, typ, desc string
	required        bool
}

func toolDef(name, desc string, params ...param) map[string]any {
	props := map[string]any{}
	var required []string
	for _, p := range params {
		props[p.name] = map[string]any{"type": p.typ, "description": p.desc}
		if p.required {
			required = append(required, p.name)
		}
	}
	return map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":        name,
			"description": desc,
			"parameters":  map[string]any{"type": "object", "properties": props, "required": required},
		},
	}
}

var nativeTools = []any{
	toolDef("list", "List a directory.",
		param{"path", "string", "directory, default \".\"", false}),
	toolDef("read", "Read a file. Give start/end to read only a line range (shown with line numbers, which are not part of the file).",
		param{"path", "string", "file path", true},
		param{"start", "integer", "first line, 1-based", false},
		param{"end", "integer", "last line, inclusive", false}),
	toolDef("search", "Search file contents with a Go regular expression.",
		param{"pattern", "string", "regular expression", true},
		param{"dir", "string", "directory to search, default \".\"", false}),
	toolDef("exec", "Run a shell command with sh -c (2 minute timeout).",
		param{"command", "string", "the command", true}),
	toolDef("edit", "Replace exactly one occurrence of old with new in an existing file.",
		param{"path", "string", "file path", true},
		param{"old", "string", "exact text copied from the file, unique in the file", true},
		param{"new", "string", "replacement text", true}),
	toolDef("write", "Create a file or replace its complete content.",
		param{"path", "string", "file path", true},
		param{"content", "string", "the complete file content", true}),
	toolDef("done", "Finish the task once it is complete and verified.",
		param{"summary", "string", "one-line summary of what was done", true}),
}

// actionFromCall converts a native tool call into an Action.
func actionFromCall(tc llm.ToolCall) Action {
	args := tc.Function.Arguments
	str := func(k string) string {
		v, ok := args[k]
		if !ok || v == nil {
			return ""
		}
		if s, ok := v.(string); ok {
			return s
		}
		return fmt.Sprint(v)
	}
	num := func(k string) int {
		switch v := args[k].(type) {
		case float64:
			return int(v)
		case string:
			n, _ := strconv.Atoi(strings.TrimSpace(v))
			return n
		}
		return 0
	}
	a := Action{Kind: tc.Function.Name, Path: str("path")}
	switch a.Kind {
	case "list":
		if a.Path == "" {
			a.Path = "."
		}
	case "read":
		a.Start, a.End = num("start"), num("end")
	case "search":
		a.Pattern, a.Dir = str("pattern"), str("dir")
		if a.Dir == "" {
			a.Dir = "."
		}
	case "exec":
		a.Cmd = strings.TrimSpace(str("command"))
		if a.Cmd == "" {
			a.Cmd = strings.TrimSpace(str("cmd"))
		}
	case "edit":
		a.Old, a.New = str("old"), str("new")
	case "write":
		a.Content = cleanFileContent(str("content"))
	case "done":
		a.Content = strings.TrimSpace(str("summary"))
	}
	return a
}
