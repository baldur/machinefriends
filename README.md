# MachineFriends

A terminal workbench for local models ([Ollama](https://ollama.com)), with
Amazon Bedrock for when local isn't enough.

It has two halves:

- **The REPL.** Talk to one or more models side by side. Each slot is a model
  with its own settings, conversation and mode. Its settings, context use and
  speed are always visible.
  - Send the same message to several models, or to one model with different
    parameters, and compare the replies.
  - The first slot is a **guide**: it knows what MachineFriends is for and
    how it works (commands, your config, the queue), and can read your
    project's files to answer. Slots you add are plain chat;
    `/mode main chat` makes the first one plain too.
  - The REPL never changes your files. A message to a slot in agent mode
    becomes a worklist task instead.
- **The worklist.** Any project on the machine can queue a task. A background
  worker decides when and where each task runs:
  - **Local** when the Mac is free. It pauses when you're using the Mac, a
    video editor is open, it's on battery or memory is short.
  - **Cloud** when the queue backs up.
  - **On a stronger model** when a task turns out too hard.

  Each task goes through **understand → confirm → execute → evaluate**: one
  model writes a contract for the task, a second agrees it is the task,
  another does it, and an independent one judges the result (sending it back
  or rejecting it when needed). Each role has its own sampling settings. The
  task ends with a **verdict, a confidence and the evidence**, also as JSON
  with exit codes (`submit --wait --json`), so a person or another agent can
  act on it. Code results wait on a branch for your review; nothing is merged
  for you.

  Tasks aren't only code: attach files or folders (`--input`) and a task
  works on them, for example labelling every photo with a vision model
  (`--schema 'boat=kayak|canoe|none'`), with a second model's independent pass
  and the agreement between them as evidence (`--rigor thorough`). Task
  commands run in a macOS sandbox, and `calibration` shows how well the
  confidence numbers matched your decisions.

## Install

Requires Go 1.26+, git and Ollama. Bedrock is optional and uses your AWS
credentials.

```sh
go install github.com/baldur/machinefriends@latest
# or, from a checkout:
go build -o ~/.local/bin/machinefriends .
```

## Use

```sh
machinefriends                       # the REPL, in a project directory
#   /add b qwen3-coder:30b temp=0.2  add a slot
#   @all explain this function       send to every slot
#   /ask how does escalation work?   ask the built-in guide
#   /help                            all commands

machinefriends worker                # run the scheduler (or use a LaunchAgent)
machinefriends submit "Add a --dry-run flag with a test"
machinefriends queue                 # or ctrl-w in the REPL
machinefriends apply <id>            # take a finished task's change
```

## Docs

- [docs/chores.md](docs/chores.md): recurring work on your own things (mail,
  files, feeds) through a data task you approve
- [docs/worklist.md](docs/worklist.md): the queue, scheduling rules, models and
  budget, privacy and safety, per-project settings.
- [docs/nightshift.md](docs/nightshift.md): an example of an existing overnight
  agent setup scheduled through the worklist.
- [AGENTS.md](AGENTS.md): code layout (packages under `internal/`) and
  conventions for working on this code.

Unattended tasks run in git worktrees with a command allowlist. That is **not a
sandbox**: see the safety section of the worklist docs.
