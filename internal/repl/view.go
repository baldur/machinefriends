package repl

import (
	"os/exec"
	"strconv"
	"strings"

	"github.com/baldur/machinefriends/internal/session"
	"github.com/baldur/machinefriends/internal/ui"
)

// copyText puts text on the clipboard (a variable so tests needn't touch it).
var copyText = func(text string) error {
	cmd := exec.Command("pbcopy")
	cmd.Stdin = strings.NewReader(text)
	return cmd.Run()
}

// cmdCopy: /copy [SLOT] [N|all]. A reply exactly as the model wrote it,
// without the screen's colours, wrapping and columns.
func cmdCopy(s *session.Session, args []string) bool {
	slot := ""
	if len(s.Targets) > 0 {
		slot = s.Targets[0]
	}
	which := "1"
	for _, a := range args {
		if s.Slot(a) != nil {
			slot = s.Slot(a).Name
		} else {
			which = a
		}
	}
	if s.Slot(slot) == nil {
		errorf("no slot to copy from")
		return false
	}
	var text, what string
	if which == "all" {
		text, what = s.Conversation(slot), "the conversation with "+slot
	} else {
		n, err := strconv.Atoi(which)
		if err != nil || n < 1 {
			errorf("usage: /copy [SLOT] [N|all]   (N: 1 the last reply, 2 the one before...)")
			return false
		}
		replies := s.Replies(slot)
		if len(replies) < n {
			errorf("%s has %d replies", slot, len(replies))
			return false
		}
		text = strings.TrimSpace(replies[len(replies)-n]) + "\n"
		what = slot + "'s last reply"
		if n > 1 {
			what = slot + "'s reply " + strconv.Itoa(n) + " back"
		}
	}
	if strings.TrimSpace(text) == "" {
		errorf("nothing to copy: %s hasn't said anything yet", slot)
		return false
	}
	if err := copyText(text); err != nil {
		errorf("couldn't copy: %v", err)
		return false
	}
	ui.Say("  copied %s (%d lines)\n", what, strings.Count(strings.TrimRight(text, "\n"), "\n")+1)
	return false
}

// cmdView: /view [single [SLOT] | split]. One window with the slot you
// talk to, or every slot side by side.
func cmdView(s *session.Session, args []string) bool {
	switch {
	case len(args) == 0:
		if s.View == "single" {
			s.View = ""
		} else {
			s.View = "single"
		}
	case args[0] == "split" || args[0] == "all":
		s.View = ""
	case args[0] == "single" || args[0] == "one":
		s.View = "single"
		if len(args) > 1 {
			a := s.Slot(args[1])
			if a == nil {
				errorf("no slot called %q", args[1])
				return false
			}
			s.Targets = []string{a.Name}
		}
	default:
		errorf("usage: /view [single [SLOT] | split]")
		return false
	}
	if s.View == "single" {
		who := ""
		if len(s.Targets) > 0 {
			who = s.Targets[0]
		}
		ui.Say("  one window: %s (f4 or /view single NAME for another slot, f3 or /view split for all)\n", who)
	} else {
		ui.Say("  slots side by side\n")
	}
	return false
}
