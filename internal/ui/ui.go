package ui

import (
	"bufio"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/mattn/go-isatty"
	"github.com/peterh/liner"

	"github.com/baldur/machinefriends/internal/llm"
)

// UI is everything the session needs from the front end. The line-mode REPL
// (plainUI) and the full-screen TUI (tuiUI) both implement it, so no other
// code writes to the terminal directly.
//
// Output is either general (Print: command output, or the tool log of the
// slot an agent is running in, see Route) or belongs to a slot (Slot*).
type UI interface {
	Print(s string)                        // general output
	Confirm(prompt string) bool            // ask a yes/no question
	Route(slot string)                     // send Print output to this slot's column ("" = console)
	SlotBegin(slot, header, prompt string) // a new message was sent to this slot
	SlotText(slot, s string)               // reply text (streamed)
	SlotStatus(slot, s string)             // transient status such as "thinking 3s"; "" clears
	SlotStats(slot string, st llm.Stats)   // token counts and speed after each model call
	SlotEnd(slot, summary string)          // the slot finished; summary is shown under the reply
}

var Current UI = NewPlainUI(nil)

func Say(format string, args ...any) {
	Current.Print(fmt.Sprintf(format, args...))
}

// plainUI writes to the terminal. Replies from several slots are stacked:
// the first slot streams live, the others are buffered and printed in turn,
// so parallel replies never interleave.
type plainUI struct {
	mu          sync.Mutex
	line        *liner.State
	stdin       *bufio.Reader
	tty         bool
	statusShown bool
	route       string
	live        string // slot whose reply is printing right now
	pending     map[string]*pendingReply
	order       []string
}

type pendingReply struct {
	header  string
	text    strings.Builder
	summary string
	done    bool
}

func NewPlainUI(line *liner.State) *plainUI {
	return &plainUI{
		line:    line,
		stdin:   bufio.NewReader(os.Stdin),
		tty:     isatty.IsTerminal(os.Stdout.Fd()),
		pending: map[string]*pendingReply{},
	}
}

func (u *plainUI) clearStatus() {
	if u.statusShown {
		fmt.Print("\r\033[K")
		u.statusShown = false
	}
}

func (u *plainUI) out(s string) {
	u.clearStatus()
	fmt.Print(s)
}

func (u *plainUI) Print(s string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.out(s)
}

func (u *plainUI) Route(slot string) {
	u.mu.Lock()
	u.route = slot
	u.mu.Unlock()
}

func headerLine(header string) string {
	return ColorDim + "── " + ColorReset + ColorBold + header + ColorReset + ColorDim + " ──" + ColorReset + "\n"
}

func (u *plainUI) SlotBegin(slot, header, prompt string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.live == "" || u.live == slot {
		u.live = slot
		u.out(headerLine(header))
		return
	}
	u.pending[slot] = &pendingReply{header: header}
	u.order = append(u.order, slot)
}

func (u *plainUI) SlotText(slot, s string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if slot == u.live {
		u.out(s)
	} else if p := u.pending[slot]; p != nil {
		p.text.WriteString(s)
	}
}

func (u *plainUI) SlotStatus(slot, s string) {
	if !u.tty {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.live != "" && slot != u.live {
		return
	}
	u.clearStatus()
	if s != "" {
		fmt.Print("  " + ColorDim + s + ColorReset)
		u.statusShown = true
	}
}

// SlotStats prints a usage line per model call while an agent runs; chat
// replies get their numbers in the SlotEnd summary instead.
func (u *plainUI) SlotStats(slot string, st llm.Stats) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if slot != u.route {
		return
	}
	note := "  · " + st.Summary()
	if st.NumCtx > 0 && st.PromptTokens >= st.NumCtx*9/10 {
		u.out(ColorYellow + note + " - context nearly full, the model may lose earlier messages" + ColorReset + "\n")
	} else {
		u.out(ColorDim + note + ColorReset + "\n")
	}
}

func (u *plainUI) SlotEnd(slot, summary string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if slot != u.live {
		if p := u.pending[slot]; p != nil {
			p.done, p.summary = true, summary
		}
		return
	}
	u.out("\n" + summary + "\n")
	u.live = ""
	// Print buffered replies in order; the first unfinished one goes live.
	for len(u.order) > 0 {
		name := u.order[0]
		p := u.pending[name]
		u.out("\n" + headerLine(p.header) + p.text.String())
		u.order = u.order[1:]
		delete(u.pending, name)
		if !p.done {
			u.live = name
			return
		}
		u.out("\n" + p.summary + "\n")
	}
}

func (u *plainUI) Confirm(prompt string) bool {
	u.mu.Lock()
	u.clearStatus()
	u.mu.Unlock()
	var answer string
	if u.line != nil {
		a, err := u.line.Prompt(prompt + " [y/N] ")
		if err != nil {
			return false
		}
		answer = a
	} else {
		fmt.Print(prompt + " [y/N] ")
		answer, _ = u.stdin.ReadString('\n')
	}
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		return true
	}
	return false
}
