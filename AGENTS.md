# Working on MachineFriends

Notes for anyone changing this code, people and coding assistants alike.

MachineFriends is a background worker that keeps a Mac busy with queued
work on local models (and optionally cloud ones), plus a REPL for trying
models. Work that changes files is a queued task, done by the worker in a
git worktree and left on a branch for review. In the REPL a session has
slots; each slot (an Agent) is a model with its own settings, mode (chat,
guide, agent or code) and history. The REPL process never changes files: a
code slot's turns run in a child process (machinefriends code-turn) in the
slot's own worktree and sandbox, committed on its branch, and reach the
working copy only through /apply.

## Layout

Packages, lowest first (a package only imports the ones above it):

- internal/config: ~/.machinefriends/config.json (models, prices, budget, busy
  rules), MF_HOME, the project's .mf/ state folder and event log
- internal/llm: Ollama client (/api/chat, /api/show, /api/tags), Bedrock
  (Converse, budget, spend ledger), Message, Stats, model info
- internal/ui: the UI interface, ui.Say, line-mode output, colours
- internal/tools: the agent's file and command tools (read/write/edit/list/
  search/exec, all through an os.Root on the working directory), the
  unattended command allowlist (no shell), sandbox.go (sandbox-exec profile
  for task commands: what they may read and write, their environment and
  own build caches), git helpers (Worktree: the worker's own git in a
  task's worktree, which never trusts its .git file)
- internal/agent: the agent loop used by queued tasks (system prompt, Run,
  tool-tag parser, native tool calls) and slot settings (/set)
- internal/queue: tasks as files under flock, per-project .machinefriends.json
- internal/worker: scheduler (busy rules, overflow, escalation, standing
  orders, a model per stage), run-task (one stage of one task), pipeline.go
  (understand, confirm, evaluate, diff warnings, verdict and confidence),
  data.go (data tasks: inputs, images, per-item results, sampled evaluation,
  two passes), busy detection, model health, lease.go (granting leases),
  capabilities.go (what the installation offers; capabilities.json),
  autoapply.go (committing accepted changes, revert), inbox.go (what needs
  the person; notifications), summary.go (the daily summary), share.go (focus, background,
  shares and the time a standing order has left), code.go (a REPL code
  slot's turns: worktree, sandbox, a commit per turn), health.go
  (models on cooldown, broken models)
- internal/session: slots, @targets, chat sends, shared transcript, queueing
  agent-slot messages, code mode (code.go: running turns, /changes, /apply,
  /undo, /discard), guide mode (read-only tools, MachineFriends' docs),
  save/load
- internal/cli: subcommands (submit, queue, show, wait, worker, ...), the JSON
  result envelope and exit codes, input copying, mark and calibration,
  clients.go (capabilities and lease, for other programs), inbox.go (inbox,
  revert, summary)
- internal/repl: flags and startup, slash commands, the side-by-side TUI, the
  guide's reference text and /ask
- internal/testkit: test helpers (fake Ollama, capture UI, temp MF_HOME, git repo)
- main.go: calls repl.Main; docs/docs.go embeds docs/*.md for the guide
- docs/clients.md: the client contract (config.ContractVersion): change it
  only by adding fields, and bump the minor version when you do;
- docs/worklist.md: the worker and the queue (the main documentation);
  docs/chores.md: recurring work on the person's own things (chore
  manifests, the seam: gather, data task, collect or apply)
- examples/chores/folder-labels: a complete small chore, the template for
  new ones

MachineFriends is a general tool for macOS on Apple Silicon. Keep anything
about one person's setup (their projects, chores, paths) out of this
repository: chores live in their own projects and describe themselves.

## Conventions

- Tests sit next to the code (`*_test.go` in each package). Run
  `go test -race ./...`: slots and tasks run in parallel.
- Tests never call real models or AWS: use MF_HOME (testkit.Home) and the fake
  Ollama/Bedrock.
- Print through ui.Say or ui.Current, never fmt.Print, so the TUI keeps working.
- Anything the worker does in a task's worktree runs outside the sandbox on
  files the task controls: use tools.Worktree for git (never RunGit) and an
  os.Root for files, and add a test with a hostile worktree (escape_test.go,
  symlink_test.go).
