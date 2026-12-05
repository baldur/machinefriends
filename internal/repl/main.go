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
	"github.com/baldur/machinefriends/internal/tools"
	"github.com/baldur/machinefriends/internal/ui"
)

const (
	version     = "0.5.0"
	historyFile = config.StateDir + "/repl_history"
)

// Main dispatches subcommands, or starts the REPL.
func Main() {
	if len(os.Args) > 1 {
		if fn, ok := cli.Subcommands[os.Args[1]]; ok {
			if err := fn(os.Args[2:]); err != nil {
				fmt.Fprintf(os.Stderr, "error: %v\n", err)
				os.Exit(1)
			}
			return
		}
	}
	model := "qwen3-next:80b-a3b-instruct-q4_K_M"
	numCtx := 32768
	maxTurns := 25
	mode := "agent"
	var stream, verbose, resume, native, confirmExec, autoCommit, plain bool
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
			if i+1 < len(args) && (args[i+1] == "chat" || args[i+1] == "agent") {
				mode = args[i+1]
				i++
			} else {
				fmt.Fprintln(os.Stderr, "--mode is chat or agent")
				os.Exit(2)
			}
		case "--ctx":
			numCtx, i = intArg(i, "--ctx")
		case "--max-turns":
			maxTurns, i = intArg(i, "--max-turns")
		case "--stream", "-s":
			stream = true
		case "--verbose", "-V":
			verbose = true
		case "--diff":
			tools.DiffMode = true
		case "--resume":
			resume = true
		case "--native-tools":
			native = true
		case "--confirm-exec":
			confirmExec = true
		case "--auto-commit":
			autoCommit = true
		case "--plain":
			plain = true
		case "--tui":
			// the default now; kept so old commands still work
		case "--help", "-h":
			printHelp()
			return
		case "--version", "-v":
			fmt.Printf("machinefriends %s\n", version)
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
	first.MaxTurns = maxTurns
	first.Stream = stream
	first.Native = native
	first.ConfirmExec = confirmExec
	first.AutoCommit = autoCommit
	sess := session.NewSession(first)
	go llm.FetchModelInfo(context.Background(), model)

	if resume {
		if err := sess.Load(first); err != nil {
			fmt.Fprintf(os.Stderr, "cannot resume: %v\n", err)
		} else {
			fmt.Printf("  resumed %d slot(s)\n", len(sess.Slots))
		}
	}
	if verbose {
		fmt.Printf("  model: %s  mode: %s  ctx: %d  max turns: %d  native tools: %v  ollama: %s\n",
			model, mode, numCtx, maxTurns, native, llm.OllamaURL())
	}

	// One-shot mode: run the task in the first slot; Ctrl-C cancels it.
	if len(words) > 0 {
		if tools.DiffMode {
			fmt.Println("  diff mode: every file change is shown and needs confirmation")
		}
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

	fmt.Printf("\n  %sMachineFriends v%s%s | slots: ", ui.ColorBold, version, ui.ColorReset)
	for i, a := range sess.Slots {
		if i > 0 {
			fmt.Print(", ")
		}
		fmt.Printf("%s (%s, %s)", a.Name, a.Model, a.Mode)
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
	fmt.Print(`MachineFriends - a REPL for working with local models (Ollama)

usage: machinefriends [flags] [task]
       machinefriends submit|queue|show|worker|... (the work queue, see below)

Talk to one or more models side by side. Each slot is a model with its own
settings and conversation; send a message to several slots to compare them.
A slot in agent mode can read, edit and run code in the current directory.

flags:
  -m, --model name     model for the first slot (default: qwen3-next:80b-a3b-instruct-q4_K_M)
      --mode m         first slot's mode: agent (default) or chat
      --ctx n          context window in tokens (default: 32768)
      --plain          line-mode REPL instead of the full-screen interface
      --resume         restore the last session's slots and conversations
      --max-turns n    tool rounds per agent task (default: 25)
  -s, --stream         stream agent replies in line mode
      --diff           show a diff and ask before every file change
      --confirm-exec   ask before running commands that aren't known to be safe
      --auto-commit    git commit the files the agent changed when a task is done
      --native-tools   use Ollama's tool-calling API instead of XML-style tags
  -V, --verbose        print settings on start
  -h, --help           show help
  -v, --version        show version

With a task, it runs once in the first slot and exits. OLLAMA_HOST is
respected, and AGENTS.md is added to the agent's system prompt.

commands:
`)
	fmt.Print(commandHelp())
	fmt.Print("\n" + cli.QueueHelp)
	fmt.Print(`
examples:
  machinefriends --mode chat -m qwen3-coder:30b
    /fork main hot temp=1.2
    @main @hot write a haiku about goroutines
  machinefriends "add a --verbose flag to main.go"
  machinefriends --resume
`)
}
