package agent

import (
	"regexp"
	"strconv"
	"strings"
)

// Action is one tool call parsed from a model reply.
type Action struct {
	Kind    string // read, write, edit, exec, list, search, done, escalate
	Path    string
	Content string // write: file content, done: summary
	Old     string // edit
	New     string // edit
	Cmd     string // exec
	Pattern string // search
	Dir     string // search
	Start   int    // read: start line (1-indexed)
	End     int    // read: end line (1-indexed, inclusive)
}

var (
	reOpen  = regexp.MustCompile(`<(read|write|edit|exec|list|search|done|escalate)\b((?:\s+[\w-]+\s*=\s*(?:"[^"]*"|'[^']*'))*)\s*(/?)>`)
	reAttr  = regexp.MustCompile(`([\w-]+)\s*=\s*(?:"([^"]*)"|'([^']*)')`)
	ReThink = regexp.MustCompile(`(?s)<think>.*?</think>`)
	// Some models (Mistral/Devstral) put their native tool-call marker in
	// front of a tag, sometimes eating its "<": [TOOL_CALLS]list path="."/>
	reToolCallsMarker = regexp.MustCompile(`\[TOOL_CALLS\]\s*<?`)
	reNextFile        = regexp.MustCompile(`(?m)^<(write|edit)\b`)
	closeLine         = map[string]*regexp.Regexp{}
)

func init() {
	for _, tag := range []string{"write", "edit", "exec", "done", "escalate", "old", "new"} {
		closeLine[tag] = regexp.MustCompile(`(?m)^</` + tag + `>[ \t]*$`)
	}
}

// ParseActions extracts tool calls from a model reply in the order they
// appear. Block tags (write, edit, exec, done) are consumed as a unit, so
// tool-like text inside file content is never executed. It also returns the
// reply's prose with all tool calls removed.
func ParseActions(resp string) ([]Action, string) {
	resp = ReThink.ReplaceAllString(resp, "")
	resp = reToolCallsMarker.ReplaceAllString(resp, "<")
	var actions []Action
	var text strings.Builder
	pos := 0
	for pos < len(resp) {
		loc := reOpen.FindStringSubmatchIndex(resp[pos:])
		if loc == nil {
			text.WriteString(resp[pos:])
			break
		}
		start, openEnd := pos+loc[0], pos+loc[1]
		kind := resp[pos+loc[2] : pos+loc[3]]
		attrs := parseAttrs(resp[pos+loc[4] : pos+loc[5]])
		selfClosing := loc[7] > loc[6]

		a, end, ok := buildAction(resp, kind, attrs, selfClosing, openEnd)
		if !ok {
			// Malformed or unterminated tag: treat it as plain text.
			text.WriteString(resp[pos:openEnd])
			pos = openEnd
			continue
		}
		text.WriteString(resp[pos:start])
		actions = append(actions, a)
		pos = end
	}
	return actions, strings.TrimSpace(text.String())
}

func buildAction(s, kind string, attrs map[string]string, selfClosing bool, from int) (Action, int, bool) {
	a := Action{Kind: kind, Path: attrs["path"]}
	switch kind {
	case "read", "list", "search":
		end := skipClose(s, kind, from, selfClosing)
		switch kind {
		case "read":
			a.Start = parseNum(attrs["start"])
			a.End = parseNum(attrs["end"])
			return a, end, a.Path != ""
		case "list":
			if a.Path == "" {
				a.Path = "."
			}
			return a, end, true
		default:
			a.Pattern = attrs["pattern"]
			a.Dir = attrs["dir"]
			if a.Dir == "" {
				a.Dir = "."
			}
			return a, end, a.Pattern != ""
		}

	case "exec":
		if cmd, ok := attrs["cmd"]; ok {
			a.Cmd = strings.TrimSpace(cmd)
			return a, skipClose(s, kind, from, selfClosing), a.Cmd != ""
		}
		if selfClosing {
			return a, 0, false
		}
		body, end, ok := blockBody(s, "exec", from)
		a.Cmd = strings.TrimSpace(body)
		return a, end, ok && a.Cmd != ""

	case "done", "escalate":
		if selfClosing {
			return a, from, true
		}
		body, end, ok := blockBody(s, kind, from)
		if !ok { // tolerate a missing </done>
			body, end = s[from:], len(s)
		}
		a.Content = strings.TrimSpace(body)
		return a, end, true

	case "write":
		if selfClosing || a.Path == "" {
			return a, 0, false
		}
		body, end, ok := blockBody(s, "write", from)
		if !ok {
			// Unterminated (e.g. the reply was cut off): never write a partial file.
			return a, 0, false
		}
		a.Content = cleanFileContent(body)
		return a, end, true

	case "edit":
		if selfClosing || a.Path == "" {
			return a, 0, false
		}
		body, end, ok := blockBody(s, "edit", from)
		if !ok {
			return a, 0, false
		}
		oldText, rest, ok1 := innerBlock(body, "old")
		newText, _, ok2 := innerBlock(rest, "new")
		if !ok1 || !ok2 {
			return a, 0, false
		}
		a.Old, a.New = oldText, newText
		return a, end, true
	}
	return a, 0, false
}

// parseNum parses a positive integer attribute; anything else gives 0.
func parseNum(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func parseAttrs(s string) map[string]string {
	attrs := map[string]string{}
	for _, m := range reAttr.FindAllStringSubmatch(s, -1) {
		v := m[2]
		if v == "" {
			v = m[3]
		}
		attrs[m[1]] = unescapeXML(v)
	}
	return attrs
}

// skipClose consumes an optional "</tag>" right after a non-self-closing
// simple tag such as <read path="x"></read>.
func skipClose(s, tag string, from int, selfClosing bool) int {
	if selfClosing {
		return from
	}
	rest := s[from:]
	trimmed := strings.TrimLeft(rest, " \t")
	if strings.HasPrefix(trimmed, "</"+tag+">") {
		return from + (len(rest) - len(trimmed)) + len(tag) + 3
	}
	return from
}

// blockBody finds the closing tag for a block that starts at s[from:].
// A closing tag at the start of its own line is preferred, so content that
// mentions the tag inline (like this agent's own system prompt) survives.
// Returns the body and the index just past the closing tag.
func blockBody(s, tag string, from int) (string, int, bool) {
	rest := s[from:]
	limit := len(rest)
	if len(rest) > 1 {
		if m := reNextFile.FindStringIndex(rest[1:]); m != nil {
			limit = m[0] + 1
		}
	}
	if m := closeLine[tag].FindStringIndex(rest[:limit]); m != nil {
		return rest[:m[0]], from + m[1], true
	}
	closeTag := "</" + tag + ">"
	if i := strings.Index(rest, closeTag); i >= 0 {
		return rest[:i], from + i + len(closeTag), true
	}
	return "", 0, false
}

// innerBlock extracts <tag>...</tag> from s, returning its content (one
// surrounding newline trimmed on each side) and the text after it.
func innerBlock(s, tag string) (string, string, bool) {
	open := "<" + tag + ">"
	i := strings.Index(s, open)
	if i < 0 {
		return "", "", false
	}
	body, end, ok := blockBody(s, tag, i+len(open))
	if !ok {
		return "", "", false
	}
	body = strings.TrimPrefix(body, "\r")
	body = strings.TrimPrefix(body, "\n")
	body = strings.TrimSuffix(body, "\n")
	body = strings.TrimSuffix(body, "\r")
	return body, s[end:], true
}

// cleanFileContent normalises a <write> body: drops the newline after the
// opening tag, strips a markdown code fence if the model wrapped the file in
// one, and makes sure the file ends with a newline.
func cleanFileContent(s string) string {
	s = strings.TrimPrefix(s, "\r")
	s = strings.TrimPrefix(s, "\n")
	trimmed := strings.TrimSpace(s)
	if strings.HasPrefix(trimmed, "```") && strings.HasSuffix(trimmed, "```") && len(trimmed) > 6 {
		lines := strings.Split(trimmed, "\n")
		if len(lines) >= 2 {
			s = strings.Join(lines[1:len(lines)-1], "\n")
		}
	}
	s = strings.TrimRight(s, " \t\r\n")
	if s == "" {
		return ""
	}
	return s + "\n"
}

func unescapeXML(s string) string {
	r := strings.NewReplacer("&quot;", `"`, "&apos;", "'", "&lt;", "<", "&gt;", ">", "&amp;", "&")
	return r.Replace(s)
}
