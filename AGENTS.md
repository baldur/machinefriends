# Instructions for working on this repository

This is MachineFriends, a Go REPL for working with local models through
Ollama. You are working on its own source code.

## Layout
MachineFriends is a REPL for local and cloud models plus a work queue. A
session has slots; each slot (an Agent) is a model with its own settings, mode
(chat or agent) and history. Packages, lowest first (a package only imports
the ones above it):

- internal/config: ~/.machinefriends/config.json (models, prices, budget, busy
  rules), MF_HOME, the project's .mf/ state folder and event log
- internal/llm: Ollama client (/api/chat, /api/show, /api/tags), Bedrock
  (Converse, budget, spend ledger), Message, Stats, model info
- internal/ui: the UI interface, ui.Say, line-mode output, colours
- internal/tools: read/write/edit/list/search/exec, undo journal, the
  unattended command allowlist (no shell), diff, git helpers
- internal/agent: one slot: system prompt, agent loop (Run), tool-tag parser,
  native tool calls, sampling settings (/set) and their sources
- internal/queue: tasks as files under flock, per-project .machinefriends.json
- internal/worker: scheduler (busy rules, overflow, escalation, standing
  orders), run-task (one attempt in a git worktree: assess, work, checks,
  commit), busy detection, model health
- internal/session: slots, @targets, parallel sends, shared transcript, save/load
- internal/cli: subcommands (submit, queue, show, worker, ...)
- internal/repl: flags and startup, slash commands, the side-by-side TUI
- internal/testkit: test helpers (fake Ollama, capture UI, temp MF_HOME, git repo)
- main.go: calls repl.Main
- docs/worklist.md: the queue; docs/nightshift.md and
  docs/paddlesnitch-setup.md: nightshift on MachineFriends

Tests sit next to the code they test (`*_test.go` in each package). Run them
with -race: slots and tasks run in parallel. Tests use MF_HOME and fake
Ollama/Bedrock: never call real models or AWS from a test.

## Rules
- Never overwrite a test file or any other existing file with write. Use edit
  to ADD new tests next to the existing ones. Deleting existing tests is not allowed.
- Do not claim a feature works by only changing comments, the system prompt or
  this file. Implement it in Go code and prove it with a test.
- Print through ui.Say(...) or ui.Current, never fmt.Print, so the TUI keeps working.
- Run `go test -race ./...` before calling done. All tests must pass.
- Keep changes small: one feature per task.
