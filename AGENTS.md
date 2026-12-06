# Working on MachineFriends

Notes for anyone changing this code, people and coding assistants alike.

MachineFriends is a REPL for local and cloud models plus a work queue. A
session has slots; each slot (an Agent) is a model with its own settings, mode
(chat or agent) and history. The REPL only talks: it never changes files. Work
that changes files is a queued task, done by the worker in a git worktree and
left on a branch for review.

## Layout

Packages, lowest first (a package only imports the ones above it):

- internal/config: ~/.machinefriends/config.json (models, prices, budget, busy
  rules), MF_HOME, the project's .mf/ state folder and event log
- internal/llm: Ollama client (/api/chat, /api/show, /api/tags), Bedrock
  (Converse, budget, spend ledger), Message, Stats, model info
- internal/ui: the UI interface, ui.Say, line-mode output, colours
- internal/tools: the agent's file and command tools (read/write/edit/list/
  search/exec), the unattended command allowlist (no shell), sandbox.go
  (sandbox-exec profile for task commands), git helpers
- internal/agent: the agent loop used by queued tasks (system prompt, Run,
  tool-tag parser, native tool calls) and slot settings (/set)
- internal/queue: tasks as files under flock, per-project .machinefriends.json
- internal/worker: scheduler (busy rules, overflow, escalation, standing
  orders, a model per stage), run-task (one stage of one task), pipeline.go
  (understand, confirm, evaluate, diff warnings, verdict and confidence),
  data.go (data tasks: inputs, images, per-item results, sampled evaluation,
  two passes), busy detection, model health
- internal/session: slots, @targets, chat sends, shared transcript, queueing
  agent-slot messages, guide mode (read-only tools, MachineFriends' docs),
  save/load
- internal/cli: subcommands (submit, queue, show, wait, worker, ...), the JSON
  result envelope and exit codes, input copying, mark and calibration
- internal/repl: flags and startup, slash commands, the side-by-side TUI, the
  guide's reference text and /ask
- internal/testkit: test helpers (fake Ollama, capture UI, temp MF_HOME, git repo)
- main.go: calls repl.Main; docs/docs.go embeds docs/*.md for the guide
- docs/chores.md: recurring work on the person's own things (the seam:
  gather, data task, apply)
- docs/worklist.md: the queue; docs/nightshift.md and
  docs/paddlesnitch-setup.md: nightshift on MachineFriends

## Conventions

- Tests sit next to the code (`*_test.go` in each package). Run
  `go test -race ./...`: slots and tasks run in parallel.
- Tests never call real models or AWS: use MF_HOME (testkit.Home) and the fake
  Ollama/Bedrock.
- Print through ui.Say or ui.Current, never fmt.Print, so the TUI keeps working.
