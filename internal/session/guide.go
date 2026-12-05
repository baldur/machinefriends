package session

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"github.com/baldur/machinefriends/docs"
	"github.com/baldur/machinefriends/internal/agent"
	"github.com/baldur/machinefriends/internal/llm"
	"github.com/baldur/machinefriends/internal/tools"
	"github.com/baldur/machinefriends/internal/ui"
)

// A slot in guide mode answers questions about MachineFriends itself. Its
// system prompt carries a reference (commands, config, current state) that
// the REPL supplies through GuideInfo, and it may read files: the project's,
// and MachineFriends' own docs as mf:NAME. It never changes anything.

// GuideInfo returns the reference text for guide slots. The REPL sets it,
// since it knows the commands; it is called afresh for every message so the
// state it describes is current.
var GuideInfo = func() string { return "" }

const (
	guideRounds  = 8 // tool rounds per message before the guide must answer
	guideDocPfx  = "mf:"
	guidePreface = `You are the built-in guide of MachineFriends, the program the user is running right now. Help them with what MachineFriends is for, how it works, what it can do and how to use it, from the reference below and, when it helps, by reading files. Be concise and concrete, and quote exact commands. Questions that have nothing to do with MachineFriends are fine too: just answer them.

You can read but never change anything. When the user wants code changed, suggest a /submit command (or an agent-mode slot) that queues the work on the worklist, and let them run it.

TOOLS - only when the reference below doesn't answer the question. Put the tags in your reply, then STOP: the results arrive in the next message.
  <read path="FILE"/>   (optionally start="N" end="M" for a line range)
  <list path="DIR"/>
  <search pattern="REGEX" dir="DIR"/>
Paths are relative to the project directory %s. MachineFriends' own documentation: %s.`
)

func guideDocs() []string {
	var names []string
	entries, _ := fs.ReadDir(docs.FS, ".")
	for _, e := range entries {
		names = append(names, guideDocPfx+e.Name())
	}
	return names
}

func guidePrompt() string {
	cwd, _ := os.Getwd()
	return fmt.Sprintf(guidePreface, cwd, strings.Join(guideDocs(), ", ")) + "\n\n# Reference\n\n" + GuideInfo()
}

// guideTurn answers one message in a guide slot, running read-only tools
// until the model replies without any.
func (s *Session) guideTurn(ctx context.Context, a *agent.Agent, text string) (string, error) {
	a.Messages[0] = llm.Message{Role: "system", Content: guidePrompt()}
	a.Add(llm.Message{Role: "user", Content: text})
	for round := 0; ; round++ {
		reply, err := a.Call(ctx, a.Messages, nil, true)
		if err != nil {
			return "", err
		}
		a.Add(llm.Message{Role: "assistant", Content: reply.Content})
		acts, _ := agent.ParseActions(reply.Content)
		if len(acts) == 0 {
			return strings.TrimSpace(agent.ReThink.ReplaceAllString(reply.Content, "")), nil
		}
		if round+1 >= guideRounds {
			a.Add(llm.Message{Role: "user", Content: agent.ToolResultPrefix + "No more tool rounds: answer now with what you have."})
			continue
		}
		var results []string
		for _, act := range acts {
			label, out := guideTool(act)
			ui.Current.SlotText(a.Name, "\n"+ui.ColorDim+"· "+label+ui.ColorReset+"\n")
			results = append(results, "["+label+"]\n"+out)
		}
		a.Add(llm.Message{Role: "user", Content: agent.ToolResultPrefix + strings.Join(results, "\n\n")})
	}
}

// guideTool runs one read-only action and returns a label and its output.
func guideTool(act agent.Action) (string, string) {
	switch act.Kind {
	case "read":
		if name, ok := strings.CutPrefix(act.Path, guideDocPfx); ok {
			data, err := fs.ReadFile(docs.FS, name)
			if err != nil {
				return "read " + act.Path, fmt.Sprintf("no such document; available: %s", strings.Join(guideDocs(), ", "))
			}
			return "read " + act.Path, string(data)
		}
		return "read " + act.Path, tools.Read(act.Path, act.Start, act.End).Output
	case "list":
		return "list " + act.Path, tools.List(act.Path).Output
	case "search":
		return "search " + act.Pattern, tools.Search(act.Pattern, act.Dir).Output
	}
	return act.Kind + " (refused)", "Guide mode can only read. To change something, suggest a /submit command for the user to run."
}
