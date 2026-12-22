package repl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/mattn/go-isatty"
	"github.com/peterh/liner"

	"github.com/baldur/machinefriends/internal/agent"
	"github.com/baldur/machinefriends/internal/cli"
	"github.com/baldur/machinefriends/internal/config"
	"github.com/baldur/machinefriends/internal/llm"
	"github.com/baldur/machinefriends/internal/session"
	"github.com/baldur/machinefriends/internal/ui"
)

const (
	historyFile = config.StateDir + "/repl_history"
)

// Main dispatches subcommands, or starts the REPL.
func Main() {
	if len(os.Args) > 1 {
		if fn, ok := cli.Subcommands[os.Args[1]]; ok {
			if err := fn(os.Args[2:]); err != nil {
				var exit cli.ExitError
				if errors.As(err, &exit) {
					os.Exit(exit.Code) // the task's outcome, already printed
				}
				fmt.Fprintf(os.Stderr, "error: %v\n", err)
				os.Exit(1)
			}
			return
		}
	}
	model := "qwen3-next:80b-a3b-instruct-q4_K_M"
	numCtx := 32768
	mode := "guide" // the first slot knows what MachineFriends is and how it works
	var verbose, resume, plain bool
	var words []string

	args := os.Args[1:]
	intArg := func(i int, name string) (int, int) {
		if i+1 >= len(args) {
			fmt.Fprintf(os.Stderr, "%s needs a number\n", name)
			os.Exit(2)
		}
		n, err := strconv.Atoi(args[i+1])
		if err != nil || n <= 0 {
			fmt.Fprintf(os.Stderr, "%s needs a positive number, got %q\n", name, args[i+1])
			os.Exit(2)
		}
		return n, i + 1
	}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--model", "-m":
			if i+1 < len(args) {
				model = args[i+1]
				i++
			}
		case "--mode":
			if i+1 < len(args) && agent.IsMode(args[i+1]) {
				mode = args[i+1]
				i++
			} else {
				fmt.Fprintln(os.Stderr, "--mode is chat, guide, agent or code")
				os.Exit(2)
			}
		case "--ctx":
			numCtx, i = intArg(i, "--ctx")
		case "--verbose", "-V":
			verbose = true
		case "--resume":
			resume = true
		case "--plain":
			plain = true
		case "--tui":
			// the default now; kept so old commands still work
		case "--help", "-h":
			printHelp()
			return
		case "--version", "-v":
			fmt.Printf("machinefriends %s\n", config.Version)
			return
		default:
			if strings.HasPrefix(args[i], "-") {
				fmt.Fprintf(os.Stderr, "unknown flag: %s (see --help)\n", args[i])
				os.Exit(2)
			}
			words = append(words, args[i])
		}
	}

	first := agent.NewAgent(model, numCtx)
	first.Mode = mode
	sess := session.NewSession(first)
	session.GuideInfo = func() string { return guideInfo(sess) }
	go llm.FetchModelInfo(context.Background(), model)

	if resume {
		if err := sess.Load(first); err != nil {
			fmt.Fprintf(os.Stderr, "cannot resume: %v\n", err)
		} else {
			fmt.Printf("  resumed %d slot(s)\n", len(sess.Slots))
		}
	}
	if verbose {
		fmt.Printf("  model: %s  mode: %s  ctx: %d  ollama: %s\n", model, mode, numCtx, llm.OllamaURL())
	}

	// One-shot mode: send the message to the first slot (a chat reply, or a
	// queued task for an agent slot); Ctrl-C cancels it.
	if len(words) > 0 {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		err := sess.Send(ctx, strings.Join(words, " "))
		stop()
		if errors.Is(err, context.Canceled) {
			os.Exit(130)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		return
	}

	if !plain && isatty.IsTerminal(os.Stdout.Fd()) && isatty.IsTerminal(os.Stdin.Fd()) {
		for _, a := range sess.Slots {
			a.Stream = true // columns show replies as they arrive
		}
		if err := runTUI(sess); err != nil {
			fmt.Fprintf(os.Stderr, "tui: %v\n", err)
			os.Exit(1)
		}
		return
	}
	runREPL(sess)
}

// runREPL is the line-mode loop (--plain): replies are stacked, with line
// editing, history (saved in .mf/repl_history) and tab completion.
func runREPL(sess *session.Session) {
	line := liner.NewLiner()
	defer line.Close()
	line.SetCtrlCAborts(true)
	line.SetCompleter(completeCommand)
	if f, err := os.Open(historyFile); err == nil {
		line.ReadHistory(f)
		f.Close()
	}
	ui.Current = ui.NewPlainUI(line)

	fmt.Printf("\n  %sMachineFriends v%s%s | slots: ", ui.ColorBold, config.Version, ui.ColorReset)
	for i, a := range sess.Slots {
		if i > 0 {
			fmt.Print(", ")
		}
		fmt.Printf("%s (%s, %s)", a.Name, a.Model, a.Mode)
	}
	if sess.Slots[0].Mode == "guide" {
		fmt.Printf("  %s knows how MachineFriends works: ask it anything (/mode %s chat for a plain model)\n", sess.Slots[0].Name, sess.Slots[0].Name)
	}
	if note := codeModeNote(sess); note != "" {
		fmt.Printf("\n\n  %s%s%s\n", ui.ColorYellow, strings.ReplaceAll(note, "\n", "\n  "), ui.ColorReset)
	}
	fmt.Println("\n  type a message, /help for commands, Ctrl-C cancels, Ctrl-D quits")
	fmt.Println()

	for {
		prompt := "› "
		if len(sess.Slots) > 1 {
			prompt = strings.Join(sess.Targets, ",") + " › "
		}
		input, err := line.Prompt(prompt)
		if err == liner.ErrPromptAborted {
			continue // Ctrl-C at the prompt clears the line
		}
		if err != nil {
			if err != io.EOF {
				fmt.Fprintf(os.Stderr, "input: %v\n", err)
			}
			break
		}
		input = strings.TrimSpace(input)
		if input == "" {
			continue
		}
		line.AppendHistory(input)

		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		quit, err := dispatch(ctx, sess, input)
		stop()
		switch {
		case errors.Is(err, context.Canceled):
			ui.Say("  %scancelled%s\n", ui.ColorYellow, ui.ColorReset)
		case err != nil:
			ui.Say("  %serror: %v%s\n", ui.ColorRed, err, ui.ColorReset)
		}
		if quit {
			break
		}
		fmt.Println()
	}

	if err := os.MkdirAll(filepath.Dir(historyFile), 0755); err == nil {
		if f, err := os.Create(historyFile); err == nil {
			line.WriteHistory(f)
			f.Close()
		}
	}
	fmt.Println("bye.")
}

func printHelp() {
	fmt.Print(`MachineFriends - a workbench for local and cloud models

usage: machinefriends [flags] [message]
       machinefriends submit|queue|show|worker|... (the work queue, see below)

Talk to one or more models side by side. Each slot is a model with its own
settings and conversation; send a message to several slots to compare them.
Slot modes: guide (the first slot's default) knows how MachineFriends works
and can read your files; chat just talks (new slots start in chat, so
comparisons aren't coloured by the guide's instructions); agent hands its message to the worklist
as a task, which works in its own git worktree and waits for your review
(/task, /apply). The REPL itself never changes your files.

flags:
  -m, --model name     model for the first slot (default: qwen3-next:80b-a3b-instruct-q4_K_M)
      --mode m         first slot's mode: guide (default), chat, agent or code
      --ctx n          context window in tokens (default: 32768)
      --plain          line-mode REPL instead of the full-screen interface
      --resume         restore the last session's slots and conversations
  -V, --verbose        print settings on start
  -h, --help           show help
  -v, --version        show version

With a message, it is sent once to the first slot and the program exits.
OLLAMA_HOST is respected.

commands:
`)
	fmt.Print(commandHelp())
	fmt.Print("\n" + cli.QueueHelp)
	fmt.Print(`
examples:
  machinefriends -m qwen3-coder:30b
    /fork main hot temp=1.2
    @main @hot write a haiku about goroutines
  machinefriends "what does a context window of 32k mean in practice?"
  machinefriends "how do standing orders work?"
  machinefriends --mode chat "a plain question, no MachineFriends context"
  machinefriends submit "add a --verbose flag to main.go"
  machinefriends --resume
`)
}
