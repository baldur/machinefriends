# MachineFriends

Your Mac sits idle most of the day and all night. MachineFriends keeps it
busy: a background worker runs queued work on local models
([Ollama](https://ollama.com)) whenever you aren't using the machine, and
steps aside the moment you are.

**macOS on Apple Silicon only.** It reads the machine's state with macOS
tools (`ioreg`, `pmset`, `vm_stat`, `sysctl`), sandboxes task commands with
`sandbox-exec`, starts the worker with `launchd`, and is tuned for unified
memory, where a 64–128 GB Mac can hold large models. None of it needs root.
Amazon Bedrock is optional, for work that overflows or needs a stronger model.

macOS will ask once for some permissions, and they are worth knowing about:
the worker needs access to your **Documents** folder (or Desktop,
Downloads) if your projects live there, and a chore that drives an app
(Mail, Photos) needs permission to control it. A signed build keeps your
answers across updates (see Install); an unsigned one counts as a new app
each time, so the questions come back. The worker waits while a question
is open, so `status` may show it as not running until you answer.

## What it does

- **Runs work when the Mac is free.** Local tasks start when you've been away
  from the keyboard for a few minutes (and the Mac is on power, has memory to
  spare and no video editor or similar is open), and pause when you come
  back.
- **Takes any kind of task.** Code changes (done in a git worktree, left on a
  branch for you to review), questions, and data tasks over files: label
  every photo in a folder with a vision model, sort documents, extract
  fields.
- **Checks its own work.** Each task goes through *understand → confirm →
  execute → evaluate*, with different models for doing and judging, and
  ends with a verdict, a confidence and the evidence. `calibration` shows how
  well those confidences matched your own decisions.
- **Runs chores.** Recurring work on your own things (a mail inbox, a photo
  library, a folder of scans) lives in its own small project with a
  manifest; one command hands it to the worker, and it works through its
  backlog a batch at a time, sharing the Mac fairly with everything else.
- **Shows how well the Mac was used.** `machinefriends usage`: how much of
  the free time was spent working, why it sat idle otherwise, GPU and memory
  while working, tokens per second, and estimated memory bandwidth.

## Install

Requires macOS on Apple Silicon, Go 1.26+, git and Ollama with at least one
model pulled. Bedrock is optional and uses your AWS credentials.

```sh
make install                     # build, sign, install to ~/.local/bin
machinefriends worker install    # run the worker now and at every login
machinefriends status            # is it running, is the Mac free, what's queued
```

**Sign your builds** so macOS remembers the worker's permissions: create a
code-signing certificate once (Keychain Access → Certificate Assistant →
Create a Certificate, name `MachineFriends Local`, Identity Type *Self-Signed
Root*, Certificate Type *Code Signing*) and `make install` signs every build
with it. Without it, macOS treats each rebuild as a new app and asks for
access to Documents (and to control Mail, for a chore that uses it) again.
`go install github.com/baldur/machinefriends@latest` works too, unsigned.

## Give it work

```sh
cd ~/code/my-app
machinefriends submit "Add a --dry-run flag, with a test"     # a code task, reviewed before it lands
machinefriends submit --input ~/Pictures/to-sort \
  --schema 'scene=people|places|documents|other' "Label each photo"
machinefriends queue                                           # what's waiting, running and done
machinefriends apply <id>                                      # take a finished change (uncommitted)
machinefriends inbox                                           # what's waiting for you: questions, reviews, failures
machinefriends summary                                         # the last 24 hours: what each chore got done, what is stuck

machinefriends chore add ~/code/my-chores/folder-labels        # recurring work (see docs/chores.md)
machinefriends usage --since 7d                                # how busy it kept the Mac
```

Other programs and agents on the Mac can use it too:
`machinefriends capabilities --json` says what it offers and whether the
worker is running, `submit --json` queues work and returns the verdict,
confidence and evidence as JSON with exit codes, and `machinefriends lease
-- CMD` gives a program's own GPU work (embeddings, transcription) a turn on
the machine, so it doesn't fight the worker for memory. See
[docs/clients.md](docs/clients.md).

## The REPL: try models, learn the tool

`machinefriends` on its own opens a terminal workbench for trying models:
put several side by side, send them the same prompt, compare settings, and
see context use and speed as you go. The first slot is a guide that knows
how MachineFriends works and can answer questions about your setup
(`/ask how does escalation work?`). The REPL never changes your files
itself: a message to a slot in agent mode becomes a queued task, and a slot
in code mode codes with you live in its own git worktree, so nothing reaches
your working copy until you `/apply` it.

```sh
machinefriends                      # in a project directory
#   /add b qwen3-coder:30b temp=0.2  add a slot
#   @all explain this function       send to every slot
#   /help                            all commands

# coding with a model, live, in its own worktree
#   /mode main code                  then just say what you want
#   /changes  /apply  /undo  /discard
```

## Docs

- [docs/worklist.md](docs/worklist.md): the worker and the queue: when
  things run, models and budget, privacy and safety, project settings,
  standing orders, fair shares, usage.
- [docs/chores.md](docs/chores.md): recurring work on your own things, and
  [examples/chores/folder-labels](examples/chores/folder-labels), a complete
  small chore to copy.
- [docs/clients.md](docs/clients.md): the contract for other programs:
  capabilities, submit and show as JSON, exit codes, leases.
- [AGENTS.md](AGENTS.md): code layout and conventions, for working on
  MachineFriends itself.

Unattended code tasks run in git worktrees with a command allowlist and
sandboxed commands; read the safety section of the worklist docs before
giving it a project you care about.
