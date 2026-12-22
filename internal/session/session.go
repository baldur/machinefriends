package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/baldur/machinefriends/internal/agent"
	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/llm"
	"github.com/baldur/machinefriends/internal/queue"
	"github.com/baldur/machinefriends/internal/ui"
	"github.com/baldur/machinefriends/internal/worker"
)

// SharedEntry is one message in the shared transcript: from "user" or a slot.
type SharedEntry struct {
	From    string `json:"from"`
	Content string `json:"content"`
}

// Session holds the slots and how messages are routed to them.
type Session struct {
	Slots   []*agent.Agent
	Targets []string      // default slots for messages without @names
	Shared  bool          // slots see one shared transcript instead of their own histories
	Log     []SharedEntry // the shared transcript
	View    string        // the full-screen view: "single" shows only the slot you talk to, "" all side by side
	Mu      sync.Mutex
}

var reSlotName = regexp.MustCompile(`^[A-Za-z][\w-]{0,19}$`)

func NewSession(first *agent.Agent) *Session {
	return &Session{Slots: []*agent.Agent{first}, Targets: []string{first.Name}}
}

func (s *Session) Slot(name string) *agent.Agent {
	for _, a := range s.Slots {
		if strings.EqualFold(a.Name, name) {
			return a
		}
	}
	return nil
}

// AddSlot creates a chat slot. Settings are key=value pairs (see /set).
func (s *Session) AddSlot(name, model string, template *agent.Agent, settings []agent.Setting) (*agent.Agent, error) {
	if !reSlotName.MatchString(name) {
		return nil, fmt.Errorf("slot names start with a letter and use letters, digits, - or _ (max 20)")
	}
	if name == "all" || s.Slot(name) != nil {
		return nil, fmt.Errorf("a slot called %q already exists", name)
	}
	a := &agent.Agent{Name: name, Model: model, Mode: "chat", NumCtx: template.NumCtx, MaxTurns: template.MaxTurns,
		Stream: true, Native: template.Native,
		Options: map[string]any{}}
	a.Reset()
	if err := agent.ApplySettings(a, settings); err != nil {
		return nil, err
	}
	s.Slots = append(s.Slots, a)
	go llm.FetchModelInfo(context.Background(), a.Model)
	return a, nil
}

// ForkSlot copies a slot - model, settings and conversation - under a new
// name, then applies the given settings to the copy.
func (s *Session) ForkSlot(from, name string, settings []agent.Setting) (*agent.Agent, error) {
	src := s.Slot(from)
	if src == nil {
		return nil, fmt.Errorf("no slot called %q", from)
	}
	a, err := s.AddSlot(name, src.Model, src, nil)
	if err != nil {
		return nil, err
	}
	a.Mode, a.System, a.NumCtx = src.Mode, src.System, src.NumCtx
	for k, v := range src.Options {
		a.Options[k] = v
	}
	a.Messages = append([]llm.Message(nil), src.Messages...)
	for k := range src.Seen {
		a.Seen[k] = true
	}
	if err := agent.ApplySettings(a, settings); err != nil {
		s.RemoveSlot(name)
		return nil, err
	}
	return a, nil
}

func (s *Session) RemoveSlot(name string) error {
	if len(s.Slots) == 1 {
		return errors.New("cannot remove the last slot")
	}
	for i, a := range s.Slots {
		if strings.EqualFold(a.Name, name) {
			s.Slots = append(s.Slots[:i], s.Slots[i+1:]...)
			var keep []string
			for _, t := range s.Targets {
				if !strings.EqualFold(t, name) {
					keep = append(keep, t)
				}
			}
			if len(keep) == 0 {
				keep = []string{s.Slots[0].Name}
			}
			s.Targets = keep
			return nil
		}
	}
	return fmt.Errorf("no slot called %q", name)
}

// ResolveTargets turns names (or "all") into slots.
func (s *Session) ResolveTargets(names []string) ([]*agent.Agent, error) {
	var out []*agent.Agent
	seen := map[*agent.Agent]bool{}
	for _, n := range names {
		if strings.EqualFold(n, "all") {
			return s.Slots, nil
		}
		a := s.Slot(n)
		if a == nil {
			return nil, fmt.Errorf("no slot called %q (see /slots)", n)
		}
		if !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	return out, nil
}

// splitTargets separates leading @name words from the message.
func splitTargets(line string) ([]string, string) {
	var names []string
	rest := strings.TrimSpace(line)
	for strings.HasPrefix(rest, "@") {
		word, after, _ := strings.Cut(rest, " ")
		names = append(names, strings.TrimPrefix(word, "@"))
		rest = strings.TrimSpace(after)
	}
	return names, rest
}

// Send delivers a message to its target slots. Chat slots run in parallel;
// an agent-mode slot uses the coding tools and must be the only target.
func (s *Session) Send(ctx context.Context, line string) error {
	names, text := splitTargets(line)
	if text == "" {
		return errors.New("empty message")
	}
	if len(names) == 0 {
		names = s.Targets
	}
	targets, err := s.ResolveTargets(names)
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		return errors.New("no target slots (see /use)")
	}

	// The REPL never changes files itself. An agent slot's message becomes a
	// task on the worklist, pinned to that slot's model, worked on in its own
	// worktree and left on a branch for review. Chat slots answer here.
	{
		var chats []*agent.Agent
		var agents []*agent.Agent
		for _, a := range targets {
			if a.Mode == "agent" {
				agents = append(agents, a)
			} else {
				chats = append(chats, a)
			}
		}
		if len(agents) > 0 {
			if err := queueAgentCompare(agents, text); err != nil {
				return err
			}
			targets = chats
			if len(targets) == 0 {
				s.Save()
				return nil
			}
		}
	}
	if s.Shared {
		s.Mu.Lock()
		s.Log = append(s.Log, SharedEntry{From: "user", Content: text})
		s.Mu.Unlock()
	}
	replies := make([]string, len(targets))
	errs := make([]error, len(targets))
	var wg sync.WaitGroup
	for i, a := range targets {
		wg.Add(1)
		go func(i int, a *agent.Agent) {
			defer wg.Done()
			ui.Current.SlotBegin(a.Name, agent.Header(a), text)
			summary := ""
			switch a.Mode {
			case "guide":
				replies[i], errs[i] = s.guideTurn(ctx, a, text)
			case "code":
				replies[i], summary, errs[i] = s.codeTurn(ctx, a, text)
			default:
				replies[i], errs[i] = s.chatTurn(ctx, a, text)
			}
			if summary == "" {
				summary = endSummary(a.LastStats, errs[i])
			}
			ui.Current.SlotEnd(a.Name, summary)
		}(i, a)
	}
	wg.Wait()

	if s.Shared {
		s.Mu.Lock()
		for i, a := range targets {
			if errs[i] == nil {
				s.Log = append(s.Log, SharedEntry{From: a.Name, Content: replies[i]})
			}
		}
		s.Mu.Unlock()
	}
	s.Save()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

// queueAgentCompare queues the same coding task once per agent slot, pinned
// to the slot's model, and says so in each slot's column.
func queueAgentCompare(agents []*agent.Agent, text string) error {
	cwd, _ := os.Getwd()
	root, err := queue.GitRoot(cwd)
	if err != nil {
		return fmt.Errorf("an agent slot's work is queued as a task, which needs a git repository here: %w", err)
	}
	group := queue.NewTaskID()
	for _, a := range agents {
		t := &queue.Task{Prompt: text, Title: queue.TitleFrom(text) + " [" + a.Name + "]", Project: root, Kind: queue.KindAgent,
			Model: a.Model, Group: group, Assessed: true}
		if config.IsRemote(a.Model) {
			t.Cloud = "allow"
		}
		if err := queue.Add(t); err != nil {
			return err
		}
		ui.Current.SlotBegin(a.Name, agent.Header(a), text)
		ui.Current.SlotText(a.Name, fmt.Sprintf("queued as task %s, in its own worktree on branch mf/%s.\nFollow it with ctrl-w (the worklist) or /task %s.\n", t.ID, t.ID, t.ID))
		note := "✓ queued"
		if _, alive := worker.ReadWorkerState(); !alive {
			note = ui.ColorYellow + "queued, but no worker is running: start `machinefriends worker`" + ui.ColorReset
		}
		ui.Current.SlotEnd(a.Name, note)
	}
	return nil
}

// chatTurn sends one chat message to a slot, with either its own history
// or the shared transcript, and returns the reply text.
func (s *Session) chatTurn(ctx context.Context, a *agent.Agent, text string) (string, error) {
	var msgs []llm.Message
	if s.Shared {
		s.Mu.Lock()
		msgs = SharedMessages(a, s.Log)
		s.Mu.Unlock()
	} else {
		a.Messages[0] = llm.Message{Role: "system", Content: a.System}
		a.Add(llm.Message{Role: "user", Content: text})
		msgs = a.Messages
	}
	reply, err := a.Call(ctx, msgs, nil, true)
	if err != nil {
		return "", err
	}
	content := strings.TrimSpace(agent.ReThink.ReplaceAllString(reply.Content, ""))
	if !s.Shared {
		a.Add(llm.Message{Role: "assistant", Content: reply.Content})
	}
	return content, nil
}

// SharedMessages builds one slot's view of the shared transcript: its own
// replies are "assistant", everything else arrives as labelled user text.
func SharedMessages(a *agent.Agent, log []SharedEntry) []llm.Message {
	msgs := []llm.Message{{Role: "system", Content: strings.TrimSpace(a.System + "\n\n" +
		"You are \"" + a.Name + "\" in a group conversation with the user and other AI models. " +
		"Messages from other models are labelled [name]. Answer the user; you may build on or disagree with the others.")}}
	for _, e := range log {
		switch e.From {
		case a.Name:
			msgs = append(msgs, llm.Message{Role: "assistant", Content: e.Content})
		case "user":
			msgs = appendUser(msgs, e.Content)
		default:
			msgs = appendUser(msgs, "["+e.From+"]: "+e.Content)
		}
	}
	return msgs
}

// appendUser adds user text, merging with a previous user message so roles
// keep alternating.
func appendUser(msgs []llm.Message, text string) []llm.Message {
	if n := len(msgs); n > 0 && msgs[n-1].Role == "user" {
		msgs[n-1].Content += "\n\n" + text
		return msgs
	}
	return append(msgs, llm.Message{Role: "user", Content: text})
}

func endSummary(st llm.Stats, err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return ui.ColorYellow + "cancelled" + ui.ColorReset
	case err != nil:
		return ui.ColorRed + "error: " + err.Error() + ui.ColorReset
	}
	return ui.ColorDim + "✓ " + st.Summary() + ui.ColorReset
}

// ContextTokens estimates how much of the context window a slot's next
// request will use.
func (s *Session) ContextTokens(a *agent.Agent) int {
	var msgs []llm.Message
	if s.Shared {
		msgs = SharedMessages(a, s.Log)
	} else {
		msgs = a.Messages
	}
	n := 0
	for _, m := range msgs {
		n += llm.EstimateTokens(m)
	}
	if a.LastStats.PromptTokens > 0 && !s.Shared {
		// Ollama's own count for the last call is better than our estimate.
		n = max(n, a.LastStats.PromptTokens+a.LastStats.OutputTokens)
	}
	return n
}

// Replies are what a slot has answered, oldest first: from its own history,
// or from the shared transcript when slots share one.
func (s *Session) Replies(slot string) []string {
	var out []string
	if s.Shared {
		for _, e := range s.Log {
			if strings.EqualFold(e.From, slot) {
				out = append(out, e.Content)
			}
		}
		return out
	}
	if a := s.Slot(slot); a != nil {
		for _, m := range a.Messages {
			if said := Spoken(a, m); m.Role == "assistant" && said != "" {
				out = append(out, said)
			}
		}
	}
	return out
}

// Spoken is what a reply says to the person: for a slot that uses tools
// (guide, code), without the tool calls and thinking.
func Spoken(a *agent.Agent, m llm.Message) string {
	if a.Mode != "guide" && a.Mode != "code" {
		return strings.TrimSpace(m.Content)
	}
	_, said := agent.ParseActions(m.Content)
	return strings.TrimSpace(agent.ReThink.ReplaceAllString(said, ""))
}

// Conversation is a slot's conversation as plain text: what you said and
// what it answered.
func (s *Session) Conversation(slot string) string {
	var b strings.Builder
	add := func(who, text string) {
		if text = strings.TrimSpace(text); text != "" {
			fmt.Fprintf(&b, "%s: %s\n\n", who, text)
		}
	}
	if s.Shared {
		for _, e := range s.Log {
			if e.From == "user" || strings.EqualFold(e.From, slot) {
				add(map[bool]string{true: "you", false: e.From}[e.From == "user"], e.Content)
			}
		}
	} else if a := s.Slot(slot); a != nil {
		for _, m := range a.Messages {
			switch m.Role {
			case "user":
				if !strings.HasPrefix(m.Content, agent.ToolResultPrefix) {
					add("you", m.Content)
				}
			case "assistant":
				add(a.Name, Spoken(a, m))
			}
		}
	}
	return strings.TrimSpace(b.String()) + "\n"
}

// --- persistence ---

type savedSlot struct {
	Name     string         `json:"name"`
	Model    string         `json:"model"`
	Mode     string         `json:"mode"`
	System   string         `json:"system,omitempty"`
	NumCtx   int            `json:"num_ctx"`
	Options  map[string]any `json:"options,omitempty"`
	Messages []llm.Message  `json:"messages"`
	Code     string         `json:"code,omitempty"`
	Think    string         `json:"think,omitempty"`
}

type savedSession struct {
	Slots   []savedSlot   `json:"slots"`
	Targets []string      `json:"targets"`
	Shared  bool          `json:"shared"`
	Log     []SharedEntry `json:"log,omitempty"`
	View    string        `json:"view,omitempty"`
}

func (s *Session) Save() error {
	if err := config.EnsureStateDir(); err != nil {
		return err
	}
	s.Mu.Lock()
	out := savedSession{Targets: s.Targets, Shared: s.Shared, Log: s.Log, View: s.View}
	for _, a := range s.Slots {
		out.Slots = append(out.Slots, savedSlot{a.Name, a.Model, a.Mode, a.System, a.NumCtx, a.Options, a.Messages, a.Code, a.Think})
	}
	s.Mu.Unlock()
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(config.SessionPath, data, 0644)
}

// Load restores slots and conversations; template supplies the flags that
// aren't saved (native tools, max turns, ...).
func (s *Session) Load(template *agent.Agent) error {
	data, err := os.ReadFile(config.SessionPath)
	if err != nil {
		return err
	}
	var in savedSession
	if err := json.Unmarshal(data, &in); err != nil {
		return fmt.Errorf("%s: %w", filepath.Base(config.SessionPath), err)
	}
	if len(in.Slots) == 0 {
		return errors.New("saved session has no slots")
	}
	var slots []*agent.Agent
	for _, ss := range in.Slots {
		a := &agent.Agent{Name: ss.Name, Model: ss.Model, Mode: ss.Mode, System: ss.System, NumCtx: ss.NumCtx, Code: ss.Code, Think: ss.Think,
			Options: ss.Options, MaxTurns: template.MaxTurns, Stream: template.Stream, Native: template.Native}
		if a.Options == nil {
			a.Options = map[string]any{}
		}
		// JSON numbers come back as float64; restore whole-number options.
		for k, v := range a.Options {
			if p, ok := agent.LookupParam(k); ok && p.IsInt {
				if f, ok := v.(float64); ok {
					a.Options[k] = int(f)
				}
			}
		}
		a.Reset()
		if len(ss.Messages) > 0 {
			a.Messages = ss.Messages
		}
		slots = append(slots, a)
		go llm.FetchModelInfo(context.Background(), a.Model)
	}
	s.Slots, s.Targets, s.Shared, s.Log, s.View = slots, in.Targets, in.Shared, in.Log, in.View
	if len(s.Targets) == 0 {
		s.Targets = []string{slots[0].Name}
	}
	return nil
}
