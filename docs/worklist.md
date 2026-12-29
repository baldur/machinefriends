# The worker and the worklist

Any project on this Mac can hand MachineFriends a task. A background
**worker** decides when and where each task runs: on a local model when the
Mac is free, on a cloud model (Amazon Bedrock, optional) when it isn't and
the queue backs up, or on a stronger model when a task turns out to be too
hard. The worker is the heart of MachineFriends; the REPL (`machinefriends`)
is for trying models and asking the guide (`/ask`) about all of this,
including this page.

```
 project ──submit──► queue ──► worker ──► local model  (Mac free)
                       ▲         │   └──► cloud model  (Mac busy + queue deep,
                       │         │                      or task needs a stronger model)
                       └─────────┘
               escalate / split / pause / retry
```

## Quick start

```sh
machinefriends worker install         # the worker runs in the background from now on

cd ~/code/my-app
machinefriends submit "Add a --dry-run flag to the sync command, with a test"
machinefriends queue                  # by what to do: needs you, running, queued, finished
machinefriends show <id>              # attempts, result, diff summary
machinefriends apply <id>             # put the change in your working tree, uncommitted
machinefriends inbox                  # everything that's waiting for you
```

Inside the REPL the same commands exist as `/submit`, `/queue`, `/task`,
`/cancel`, `/retry`, `/answer`, `/apply`, `/discard`, `/status`, `/spend`, and
**ctrl-w** opens the worklist panel (the same view as `machinefriends queue`).
The message box wraps at the edge of the screen and grows with what you
type (up to 8 lines); **enter** sends, **alt-enter** or **ctrl-j** starts a
new line, and pasted text keeps its lines. To read back, scroll with the mouse wheel (the column under the mouse, or
the console or worklist when shown), **pgup**/**pgdn** or **shift-↑/↓**
(every column), and **home**/**end** with nothing typed; a column scrolled
back keeps its place while replies stream in and says how many lines are
below. To copy, drag over text in a column: it is selected in that column
only, and letting go copies it as written (lines the screen wrapped are
joined again). `/copy` puts the last reply of the slot you talk to on the
clipboard exactly as the model wrote it (`/copy hot`, `/copy 2` for the one
before, `/copy all` for the whole conversation); or **f2** hands the mouse to
the terminal, for its own selection (f2 again to take it back).
**f3** (or `/view single` and `/view split`) switches between all slots side
by side and one window with the slot you talk to; there **f4** moves to the
next slot. The choice is kept with the session. With `--resume` the earlier
conversations are back in their columns.

**Thinking.** Reasoning models (qwen4, gemma4, gpt-oss, DeepSeek-R1, Amazon
Ergo...) think before they answer. Their thinking streams into the column in
dim text above the answer; it isn't kept in the conversation, sent back to
the model, or copied with `/copy`. `/set think=off` makes a reasoning model
answer without thinking (much faster), `think=hide` lets it think without
showing it, `think=on` asks for thinking, and `/unset think` goes back to
the model's default. `/params` says whether a slot's model can think.
Queued tasks keep their models' thinking in their logs.

**Coding live with a model** (like opencode, but in its own worktree):
`/mode main code` makes a slot a coding agent you talk to. Its first
message makes a git worktree on branch `mf/code-…` from your last commit
(uncommitted changes aren't in it); it reads, edits and runs commands there,
in the same sandbox as queued tasks, and each read, edit and command shows
in its column as it happens. Every turn that changes files is one commit on
that branch. Nothing touches your working copy until you take it:

```
/changes     what it changed that you haven't applied yet
/apply       copy that into your working tree (not committed)
/undo        take back its last change
/discard     throw the worktree and conversation away and start afresh
```

Code mode needs the folder to be a git project: the copy it works on is a
git worktree, and that copy is what keeps it safe (it never works in your
folder; its sandbox can only write to the copy; you choose what to take).
In a folder that isn't one yet, `/init` sets it up: `git init`, a
`.gitignore` for clutter and secrets (`.env`, `node_modules`, ...) when there
is none, and a first commit of what's there. It refuses your whole home
folder and anything over 5,000 files or 500 MB.

ctrl-c stops a turn (what it did so far is kept, and /undo takes it back).
Use a model that is good at tool use, such as qwen3-coder; `--resume` picks
the session up again. The status bar always shows a summary
(`queue: 1 running · 2 queued`).

`status`, `queue` and `inbox` share one look: a symbol per state (▶ running,
○ queued, ? question, ◆ to review, ■ blocked, ✓ done, ✗ failed, – cancelled),
times as `13:14` for today and `Dec 12` before (`show` has the full time),
and the same columns for every task: ID, when, project, title and what it
says. `status` gives each running standing order a block of its own (how
its last run went, a progress bar with what's left and about how long it
will take, its machine time against its aim, what its last run said) and
lists the ones held by a focus or off in a line; the inbox gives each item
its title, what it's about and the command that deals with it.

Colours are on in a terminal and off when the output goes to a file or a
pipe; `NO_COLOR=1` turns them off and `CLICOLOR_FORCE=1` keeps them.
Programs read `status --json`, `chore list --json` and `inbox --json`
instead (only `inbox --json` and the commands in
[clients.md](clients.md) are part of the client contract; the others may
gain or rename fields).

## What a task goes through

Every task except a command goes through four stages. Each stage is a
separate step for the worker, so it picks a fitting model for each one (local
or cloud, strong enough, and for the checking stages a different model from
the one being checked).

```
understand ──► confirm ──► execute ──► evaluate ──► verdict
    │  ▲           │          ▲   ▲        │
    │  └─disputed──┘          │   └revise──┤   (max 2 revisions)
    │   (stronger model,      └─reject─────┘   (a stronger model starts over)
    │    then ask you)
    └► split / escalate / ask you
```

1. **Understand.** A model reads the task, without doing it, and writes a
   **contract**: the goal, what the output is, success criteria a reviewer can
   check, and what it needs (e.g. vision). It may also split the task into
   2–6 ordered parts, hand it to a stronger model, or ask you a question. The
   prompt makes handing up a good outcome, and an accept with confidence under
   0.4 counts as a hand-up. This is the "don't be too eager" part.
2. **Confirm.** A different model checks that the contract describes what you
   asked. If it disagrees, a stronger model writes the contract again with the
   objection in mind; a second disagreement asks you (`needs-input`).
   `--rigor quick` skips this stage.
3. **Execute.** A model does the task against the contract. For code
   (`--kind agent`, the default) that happens in a **git worktree** on branch
   `mf/<task id>`, under `~/.machinefriends/tasks/<id>/`; your own checkout is
   never touched. `<done>` only counts once the project's checks pass (`go
   test ./...` for Go modules, or the `test` command in `.machinefriends.json`).
   The model can stop with `<escalate>why</escalate>`. For a chat task the
   result is the answer.
4. **Evaluate.** A model at least as strong as the executor, preferably from
   another model family, judges the result against the contract's success
   criteria. For code it sees the diff, the checks, and warnings from an
   automatic inspection (deleted or skipped tests, removed test functions,
   placeholders like "rest unchanged", very large changes). It can **accept**,
   send the work back to **revise** with a list of problems (twice at most),
   or **reject** it, which throws the work away and has a stronger model start
   over.

**The verdict.** A finished task has a verdict, `accepted`, `uncertain`
(still had problems after the revisions, or the evaluation was unreadable) or
`rejected` (no stronger model was left that the task may use: a local-only
task stops at the strongest local model; its result is kept), with a **confidence** and the
**evidence** behind it. The confidence is worked out from what happened, not
from what the models say about themselves: a second model agreeing on the
contract, an evaluator from another family, the checks passing, fewer
revisions and no warnings all raise it.

Code changes then wait in `review`: `apply` copies them into your working tree
(uncommitted); `discard` deletes the branch. Nothing is pushed for you, and
nothing is committed unless the project turns on auto-apply (below).

### Auto-apply: changes that don't need you

A commit is a two-way door: `git revert` undoes it. A project can let the
worker commit its accepted changes by itself, with `"auto_apply"` in its
`.machinefriends.json`:

```json
{ "test": "pnpm test", "auto_apply": { "min_confidence": 0.8, "branch": "main" } }
```

A code task is then committed to the project's checked-out branch, without
waiting for you, when all of these hold:

- the verdict is `accepted` and the confidence is at least `min_confidence`
  (default 0.8);
- the project's checks ran and passed (so the project needs a `test` command);
- the change doesn't touch a `.machinefriends.json` (a model must not widen
  its own permissions);
- the checkout is on a branch (`branch`, if given), has no uncommitted
  changes to tracked files, no merge or rebase in progress, and already
  contains the commit the task started from; and the change applies
  cleanly.

If one of the first three fails, the task stays in `review` with the reason
in its note ("waiting for you: confidence 0.72 is below the project's
0.80"). If the checkout is in the way (your uncommitted work, another
branch), it says "auto-apply waits" and tries again every minute. Your
uncommitted work is never touched.

The commit says which task made it and how to undo it. Commit hooks don't
run (the task's checks already did). Nothing is ever pushed.
`machinefriends revert ID` undoes the change with a new commit, and counts
as a vote against the result in `calibration`. Auto-applied changes are
listed in `machinefriends inbox` for a week.

### The inbox: what needs you

```sh
machinefriends inbox          # or --json
```

One list of everything waiting for you, each with the command that deals
with it:

- **Questions**: tasks in `needs-input` (`answer ID "..."`);
- **To review**: changes in `review`, with why they weren't auto-applied
  (`apply` or `discard`);
- **Blocked**: tasks no model can do as things stand (`retry` or `cancel`);
- **Failing**: recurring work (a standing order, a chore, another program's
  source) whose latest run failed, one line each with the number of failures
  in a row (a chore's own runs and the batches it submits each get a line,
  so a chore that runs fine while its batches fail shows as failing);
  models that keep failing (below); and one-off tasks that failed in the
  last three days;
- **Decided without you**: tasks that went ahead without asking, with the
  question (`answer` runs one again with your answer), and chore tasks
  cancelled so their chore could carry on (`retry`), from the last week;
- **Applied for you**: what auto-apply committed in the last week
  (`revert`).

`machinefriends status` shows how many things wait. When something new
lands in the inbox, the worker shows one macOS notification (from Script
Editor, the first time macOS may ask to allow it); `"worker":
{"no_notifications": true}` in `config.json` turns that off.

### The daily summary

Once a day (08:00; `"worker": {"summary_at": "07:30"}` changes it, `"off"`
turns it off) one notification says what the last 24 hours brought: for
each standing order, how much of its backlog got done, or "nothing done"
and how many of its batches failed; models that keep failing; and how many
things wait for you. What's wrong comes first. `machinefriends summary`
shows the same, one line per order.

### Getting the result back (for people, scripts and agents)

```sh
machinefriends submit --wait --json "…"   # blocks until the verdict, prints JSON
machinefriends wait <id> --json           # the same for a task already queued
machinefriends show <id> --json
```

The JSON has the state, stage, verdict, confidence, evidence, result, branch
and diff summary, contract, reviews, attempts (with the role and sampling
options of each) and cost. The exit code says what to do next: `0` accepted,
`3` rejected, `4` uncertain, `5` needs your answer, `6` failed, blocked or
cancelled, `7` timed out (`--timeout MIN`).

### Sampling settings per role

Each stage runs with its own sampling options, set in `config.json` under
`roles` (applied on top of a model's own `options`):

```json
"roles": {
  "understand":   {"options": {"temperature": 0.2}},
  "confirm":      {"options": {"temperature": 0.1}},
  "execute":      {"options": {"temperature": 0.3}},
  "execute:chat": {"options": {"temperature": 0.7}},
  "evaluate":     {"options": {"temperature": 0}}
}
```

A role can also **prefer** models: `"evaluate": {"options": {...}, "prefer":
["cloud-ergo"]}` (the default) has Amazon Ergo judge every result whenever it
can: when it is strong enough, the task may use the cloud, the budget allows,
and Ergo didn't do the work itself. Otherwise the usual choice applies. If a
model refuses a setting (Ergo refuses `temperature`), the call is retried
without it.

Ollama models whose names end in `:cloud` or `-cloud` run on Ollama's servers;
they count as cloud models, so local-only tasks never use them.

`ROLE:KIND` keys apply to one kind of task. A single task can override them:
`submit --set execute.temp=0.9 --set evaluate.seed=1 "…"`. Every attempt
records the options it used (`show`).

`think` among a role's options sets a reasoning model's thinking for that
role (`"off"`, `"on"` or a level such as `"low"`), over the model entry's own
`think`: `"understand:data": {"options": {"think": "low"}}` keeps a data
task's planning short while the checking keeps its default. A task can do
the same with `--set execute.think=off`.

| Status | Meaning |
|---|---|
| `queued` | waiting; the note says why (machine busy, waiting for another task…) |
| `running` | a task process is working; progress shows turn and last action |
| `review` | finished with changes on its branch |
| `done` | finished: an answer (chat tasks), applied, or nothing to change |
| `split` | broken into parts (shown with ↳); finishes when they do |
| `needs-input` | the model asked a question: `answer <id> "..."` |
| `blocked` | no allowed model is strong enough (e.g. a local-only task that needs the cloud) |
| `failed` / `cancelled` | gave up after several attempts / stopped by you |

**Split tasks form a chain**: each part starts from the previous part's branch,
so the last part's branch holds the combined work, and the parent points to it.
Independent tasks each start from your `HEAD`; they don't see each other's
unmerged branches (use `--after <id>` to build on one).

**Escalation**: when a model escalates, gets stuck (runs out of turns, repeats
itself, stops without finishing) or times out, the task's required strength
goes up by one and its worktree is reset, so the stronger model starts clean.
`retry <id> --stronger` or `--strength N` does the same by hand; `retry`
executes the task again against its contract and evaluates it afresh.

A split task's verdict is its weakest part's.

## When things run: being mindful of the Mac

The worker checks the machine every few seconds. Local model work runs only
when the Mac is **free**; it is **busy** when any of these is true (each can be
switched off in the config):

- a heavy app is running (Final Cut Pro, DaVinci Resolve, Premiere, After
  Effects, Logic Pro, Blender, Motion, Compressor, Cinema 4D, Unreal Editor;
  edit `busy.heavy_apps`)
- you used the keyboard or mouse in the last 5 minutes (`busy.active_minutes`)
- it's on battery
- macOS reports memory pressure

When the Mac becomes busy, running local tasks are **paused** at their next
turn: the conversation is saved and the task goes back in the queue. If a heavy
app or memory pressure was the reason, the worker also **unloads** the models it
loaded, to give the memory back.

A paused or waiting task goes to the **cloud** instead when:

- the queue is deep (`overflow.queue_depth`, default 3 tasks waiting), or
- it has waited a while (`overflow.max_wait_minutes`, default 30), or
- no local model is strong enough for it,

and the task is allowed to use the cloud and today's budget isn't spent. A
paused conversation resumes on whichever model picks it up next.

Your own chats in the REPL are never paused: the rules apply to queued work only.

### How well the Mac is used

The point of the worker is to keep the Mac busy whenever you aren't. Every
30 seconds it records whether the Mac was free, what was running, GPU and CPU
load, memory in use and the models Ollama has loaded
(`~/.machinefriends/metrics/machine-DATE.jsonl`), and every local model call
logs its tokens and timings (`tokens-DATE.jsonl`). `machinefriends usage
[--since 7d]` (or `/usage`) adds it up:

```
  Mac free for local work 9.5 h; MachineFriends used 6.1 h of it (64%)
  free but idle 3.4 h: nothing queued 2.9 h, tasks waiting but unable to start 0.5 h
  busy 14.5 h: you're using the computer 12.0 h, ...
  while working: GPU 71%, CPU 23%, memory in use 62%, models holding 38 of 137 GB
  local models: 1.2M tokens generated at 42 tok/s, 3.4M prompt tokens read at 900 tok/s
  memory read while generating ≈ 210 GB/s of the M4 Max's 546 GB/s (38%); an estimate
  room for more: the Mac sat free with nothing to do for 2.9 h
```

Memory bandwidth can't be measured without root, so it's estimated:
generating a token reads roughly all of a model's weights, so tokens/s ×
weights size ≈ bytes/s. Known Apple chips have their peak filled in; for a
newer one set `worker.memory_bandwidth_gbs`. "Nothing queued" is the number
to watch: free time with no work is time to give it more. `status` shows a
one-line summary of the last 24 hours.

## Models, strength and cost

`~/.machinefriends/config.json` (written with defaults on first use) lists the
models the worker may use, each with a **strength** from 1 to 5. The worker uses
the cheapest model that is strong enough, preferring local ones.

| name | model | strength | price per 1M tokens (in / out) |
|---|---|---|---|
| local-coder | qwen3-coder:30b | 2 | free |
| local-big | qwen3-next:80b-a3b | 3 | free |
| cloud-coder | Bedrock qwen3-coder-30b | 2 | $0.18 / $0.70 |
| cloud-next | Bedrock qwen3-next-80b | 3 | ~$0.50 / $2.00 (estimate) |
| cloud-devstral | Bedrock Devstral 2 123B | 4 | $0.48 / $2.40 |
| cloud-ergo | Bedrock Amazon Ergo 1.0 (open weights, 1.1T, reasoning) | 4 | $1.10 / $3.30 |
| local-vision | qwen2.5vl:32b (sees images) | 2 | free |
| cloud-gemma | Bedrock Google Gemma 3 12B (sees images) | 2 | $0.11 / $0.34 |
| cloud-ministral | Bedrock Mistral Ministral 3 14B (sees images) | 2 | $0.23 / $0.23 |

Models with `"vision": true` can look at images; `"vision_only": true` keeps
them for work with images (so a 21 GB vision model isn't loaded for code).
Work on images only goes to vision models; with none allowed, the task is
blocked and says why.

A reasoning model thinks before it answers, at its own default level unless
the model's entry says otherwise: `"think": "off"` answers straight away
(several times fewer tokens, so much faster), `"low"` or `"high"` pick a
level the model offers (`ollama show MODEL` lists them), `"on"` turns it on.
Two entries for the same model with different `think` settings are two
models to the worker, so a client can measure one against the other.

Prices marked as estimates aren't in the AWS price list API; check your bill
and adjust `bedrock.prices`.

**Claude models aren't in the default list**: on Bedrock they need Anthropic's
"use case details" form approved for the AWS account first. To use them anyway,
add them to `models` (e.g. `bedrock:eu.anthropic.claude-sonnet-4-6`, strength
5); their estimated prices are already in `bedrock.prices`.

A model that can't be used (no access, not installed in Ollama, or Ollama
can't load it, e.g. after an update dropped its architecture) is marked
**unavailable** for 30 minutes and the worker uses the next one, so a broken
model never burns a task's attempts. One that fails again soon after is
benched twice as long each time, up to a day, and is listed in the inbox
and the daily summary until it works again or you remove it.

**Budget**: `bedrock.daily_budget_usd` (default $2). Before every cloud call
the worst case (whole prompt + longest allowed reply) is checked against what
was spent today; every call is recorded in `~/.machinefriends/spend.jsonl`.
`machinefriends spend` shows the totals.

**When you want something done quickly**, give that task its own money:

```
machinefriends submit --ok 5 "..."     # up to $5 of its own
machinefriends ok 1221-0632 5          # a task already queued
machinefriends retry 1221-0632 --ok 5  # run it again with $5
machinefriends ok 1221-0632 0          # take it back
```

A task with an allowance pays for its cloud calls from it, not from the day's
budget, so it can go past the daily limit while other work keeps the day's
money. It uses a cloud model as soon as it would otherwise wait (machine busy,
local model taken), and its parts share the allowance. The amount is the
whole allowance, what it already spent included; once it is spent the task
carries on locally. It implies `--cloud-ok`, but a task or project that is
local-only stays local. Write `--ok 5`, not `--ok $5`: the shell turns an
unquoted `$5` into nothing. `show ID` shows what it spent; `status` shows
allowances' spending next to the day's budget.

A standing order can have an allowance too, shared by all its tasks:
`machinefriends ok NAME 50`, with `chore set NAME model=cloud-ergo` for the
model that does the work while it lasts (see chores.md, "When you want it
done today").

## Privacy and safety

- **Cloud use**: allowed by default (`default_cloud: "allow"`). Keep a task on
  this Mac with `submit --local-only`, or a whole project with
  `.machinefriends.json`: `{"cloud": "never"}`. Command tasks never go to the
  cloud. *Projects with private data (camera footage, mail, documents) should set
  `"cloud": "never"`.*
- **Commands**: unattended tasks may only run a short list of safe commands
  (`go test`, `go build`, `go vet`, `ls`, `cat`, `git status`, `git diff`…),
  plus the prefixes in `exec_allow` (global) or `exec` in
  `.machinefriends.json` (per project, e.g. `["pnpm test"]`). They run
  **without a shell**: quotes work, but nothing is expanded (no globs, `~`,
  `$VARS`, `&&`, `|` or `>`), every path must stay inside the worktree, and
  flags that run or write other things (`-exec`, `-toolexec`, `-vettool`, `-o`,
  `--output`, `-c`) are refused.
- **Files**: the file tools only reach the task's worktree (not `.git` or the
  tool's state). They run in the worker, outside the sandbox, so they go
  through an `os.Root` on the worktree: a symlink a task made can't lead them
  outside it, or to `.git` or `.mf` inside it. Symlinks between files inside
  the worktree work; `search` skips symlinks.
- **Sandbox**: a test command runs the project's code, which the model partly
  wrote, so a task's commands run under macOS's `sandbox-exec` (`"sandbox":
  true`, the default). They may write only to the task's worktree, temporary
  folders and the task's own build caches (not to the repository's `.git`,
  the worktree's git metadata included: `git status` and `git diff` still
  work). Your own caches (`~/Library/Caches`, `~/go/pkg/mod`) are not
  writable, since your builds use them later outside any sandbox: Go builds
  with `GOCACHE` and `GOMODCACHE` in the task's folder and takes modules
  read-only from your module cache's downloads (a `file://` `GOPROXY`), so
  an offline `go test ./...` works for a project whose modules are already
  downloaded (the first build in a task is slower: it starts with an empty
  build cache); `XDG_CACHE_HOME` points there too, and the cache is removed
  with the worktree. In the home folder they can read only the worktree,
  the repository's `.git`, their cache and toolchains (`~/go`, `~/sdk`,
  `~/.cargo`, `~/.rustup`, `~/.nvm`, `~/.volta`, `~/.bun`, `~/.deno`,
  `~/.pyenv`, `~/.rbenv`, `~/.asdf`, `~/.sdkman`, `~/.local/bin`,
  `~/.local/share/mise`, `~/.local/share/pnpm`, `~/Library/pnpm`, the
  folders in `GOROOT`, `GOPATH`, `JAVA_HOME` and similar variables, and
  `bin` folders on `PATH`); the config's `sandbox_readable` and the
  project's `readable` add more. Documents, shell history, `~/.config`
  and everything else there stay unreadable, and SSH keys, AWS, GitHub and
  Cargo credentials, keychains, mail, messages, browser data and other
  tasks stay unreadable even inside a readable folder (the folders above
  the worktree, such as `~/.machinefriends`, can be stat'ed, which Node and
  pnpm need, but not listed or read); they get only a short list of environment variables
  (`PATH`, `HOME`, `LANG`/`LC_*`, Go's settings, toolchain locations such as
  `JAVA_HOME`, `MF_SOURCE`, `MF_PRIORITY`; a project adds others by name with
  `pass_env`), so tokens and cloud keys in the worker's environment don't
  reach them; and they can't reach the network beyond this machine, nor
  local services on Unix sockets (Docker, SSH agents), unless the project
  says `"network": true` in `.machinefriends.json` (e.g. to download
  dependencies). Even then, some ports stay closed on every host:
  Ollama's (its API can download and upload models, a way to the internet
  without network access; also the port in `OLLAMA_HOST`), the config's
  `sandbox_deny_ports` and the project's `deny_ports` (e.g. a development
  database). Other ports on this machine, such as a test's own server, stay
  reachable. If `sandbox-exec` can't be used, a code task is **blocked**
  before anything runs (it shows in the inbox), never run unconfined; set
  `"sandbox": false` in the config to run without one. MachineFriends' own
  work (model calls, git commits) runs outside the sandbox. Its git never
  trusts what a task can change: it names the repository and the worktree's
  metadata folder explicitly (not through the worktree's `.git` file), runs
  no hooks and no fsmonitor, and refuses to commit a nested repository.
  Command tasks (standing orders and chores) are not sandboxed: they are
  commands you chose.
- **Data tasks** send their input files to the model that does the work: keep
  private files on this Mac with `--local-only`.
- **Budget**: parallel cloud tasks check the budget independently, so a day can
  overshoot by roughly one reply's worst case per parallel task.

## Per-project settings: `.machinefriends.json`

```json
{
  "cloud": "never",
  "exec": ["pnpm test", "pnpm --filter web test"],
  "test": "pnpm test",
  "model": "local-big",
  "network": false,
  "setup": "pnpm install --frozen-lockfile --offline",
  "setup_minutes": 10,
  "setup_writable": ["~/Library/pnpm"],
  "check_minutes": 5,
  "pass_env": ["NODE_OPTIONS"],
  "deny_ports": [5432],
  "readable": ["~/.config/mytool"],
  "writable": ["~/Library/Caches/ms-playwright"],
  "auto_apply": {"min_confidence": 0.8, "branch": "main"},
  "apply": ["python3", "chore.py", "apply"]
}
```

`setup` runs once in each new task worktree, before any model is called:
typically installing dependencies, which a fresh worktree doesn't have. It
runs in the task's sandbox with the project's `network` setting, so an
offline install from the local package store works without network. If it
fails, the attempt fails with its output in the log and the note, and no
model is called. A marker in the worktree's `.mf/` folder (never committed)
keeps it from running again when the task resumes. `setup_minutes` limits it
(default 10).

`setup_writable` lists folders only `setup` may write to, beyond the task's
sandbox (`~` is expanded). pnpm, for one, writes to its store
(`~/Library/pnpm`) even offline. The model's commands and the `test` check
never get these folders: if they did, code a model wrote could change the
packages every project on the Mac installs. Name the folder itself; `~` or
`/` is refused.

`check_minutes` limits the `test` check run before `<done>` counts (default
2); raise it for a test suite that takes longer. Commands the model runs
itself keep a 2-minute limit.

`pass_env` names environment variables the task's sandboxed commands get on
top of the short default list; `deny_ports` adds ports they may not connect
to (see **Sandbox** above).

`readable` lists folders in the home folder the task's commands may read on
top of the worktree and toolchains (`setup_writable` folders are readable
too, so installed packages can reach their store). `writable` lists folders
they, and the `test` check, may write to, such as a cache a tool insists
on. A writable folder is shared with everything else that uses it, so a
task's code can change what's in it: prefer a tool's setting that puts its
cache in the worktree. As with `setup_writable`, `~` is expanded and `~`,
`~/Library` or `/` is refused.

`auto_apply` lets the worker commit accepted code changes by itself; see
[Auto-apply](#auto-apply-changes-that-dont-need-you).

`apply` is the command `machinefriends apply ID` runs for the project's data
tasks, with the results in `$MF_RESULTS` (see [chores.md](chores.md)).

## Standing orders

Recurring work the worker queues by itself. The usual kind is a **chore**:
a project that describes itself in its own `.machinefriends.json`, added with
one command (see [chores.md](chores.md)):

```sh
machinefriends chore add ~/code/my-chores/folder-labels
machinefriends chore list            # also: chore on|off|remove NAME
```

That adds `{"chore": "~/code/my-chores/folder-labels", "name": "folder-labels", "enabled": true}` to
`config.json`; the command, schedule and goal come from the chore's manifest
(anything set in `config.json` overrides it). Any other command can be a
standing order inline:

```json
"standing": [
  {"name": "nightly-report", "project": "~/code/my-app",
   "command": ["./scripts/report.sh", "--quiet"],
   "at": "05:00", "priority": -5, "enabled": true}
]
```

A command task is stopped after `worker.task_minutes` (default 60), so keep
each run shorter than that and do long work in batches.

A new task is queued when the previous one has finished and the interval has
passed, or, with `"at": "05:00"` instead of an interval, once a day from that
local time. Like every task, it only starts when the machine allows.

A command that keeps running out of time stops after `worker.max_attempts`
(timeouts count as failures). Exiting 0 alone is recorded as uncertain at 0.5
confidence; a command that knows what it did writes `$MF_REPORT`:

```json
{"verdict": "accepted", "confidence": 0.9, "summary": "submitted 40 files", "evidence": ["..."]}
```

The report can also say how much is left and when to run next:

```json
{"verdict": "accepted", "confidence": 0.9, "summary": "submitted 20 files as 1206-1530-ab12",
 "remaining": 3841, "done": 160, "unit": "files", "next": "1206-1530-ab12"}
```

`remaining`/`done`/`unit` are the order's progress towards its `goal` (e.g.
`"goal": "label every photo"`), shown by `status`. `next` is a task ID
(queue the next run now, start it once that task has finished, however it
ended) or `"now"`; without it, the order waits for its interval. Only a run
that finished well can chain, so a failing command falls back to the interval,
and so does one that repeats itself (the same `next` and the same progress
twice in a row), so a chore stuck on a finished task cannot spin.

Commands also get `MF_TASK_ID`, `MF_TASK_DIR`, `MF_SOURCE` and `MF_PRIORITY`.
Tasks they submit inherit the last two, so a chore's model work has the
chore's priority and counts toward its share. For recurring work on your own
things (mail, files, feeds) see [chores.md](chores.md).

### Sharing the Mac between kinds of work

Every task has a source: its standing order (`standing:folder-labels`) or else its
project. Higher priority goes first; within a priority, the source that has
used the least machine time in the last 24 hours goes next, divided by its
`share` (default 1; `"share": 2` gets twice the time). So a 50-minute
run counts as 50 minutes, a chore that queues lots of small tasks
can't crowd out the rest, and nothing waits forever behind one busy source.
Priority decides who goes first, not who never goes: a task that has waited
more than 6 hours for its turn goes ahead of everything that hasn't (oldest
first), so a busy higher-priority chore can't keep lower-priority work
waiting for weeks. `status` lists each source's machine time over the last
day.

How the standing orders share the Mac is set per order with `chore set`,
which writes an override into the order's entry in `config.json` (the
chore's own manifest is left alone; `KEY=` removes the override):

```sh
machinefriends chore set s3-vault share=3     # three times the time of an order with share 1
machinefriends chore set s3-vault share=auto  # follow the machine time it still needs
machinefriends chore set nightly background   # only when no other work wants the machine
machinefriends chore set gmail every=120      # or at=05:00; priority=N is still there
```

`chore list` shows each order's share as its part of the orders' time
(`share 3 → 50% of the orders' time`) and which values are set in
`config.json`; `status` shows the last day's actual part next to the aim
(`17%→50%`). **Background** orders' tasks (their ticks and the batches they
submit) go after all other waiting work, whatever their priority and
however long they waited.

**Time left.** An order that reports `remaining` gets a rate: how much its
remaining work went down over the last 3 days, per hour of machine time
its source used meanwhile. `status` shows the time left at that rate and
its share (`12,600 items · 34% · ~11d`). An order whose remaining work
goes up again and again (new mail keeps coming) never ends, so it gets no
estimate. With `share=auto`, such orders with an end share out the weight
they would have had (1 each) in proportion to the machine time each still
needs, so they finish at about the same time; one without an estimate yet
keeps 1, and when one finishes the others get its time.

**Focus.** To have only some standing orders run for a while:

```sh
machinefriends focus s3-vault gdrive            # until you end it
machinefriends focus s3-vault --until done      # each leaves the focus when its goal is reached
machinefriends focus s3-vault --for 8h          # or 2d
machinefriends focus off
```

Other orders queue nothing and their waiting tasks are held ("held: focus
on s3-vault"); tasks you submit and other programs' work run as usual. It
is kept in `config.json` (`"focus": {"orders": [...], "until": "done"}`),
shown at the top of `status`' standing orders, and ends by itself when its
time is up or, with `--until done`, when every order in it is done.

## Data tasks: files, images and per-item results

Not all work is code. A data task works on files you attach, and its result
is files:

```sh
machinefriends submit --input ~/Pictures/trip \
  --schema 'animal=cat|dog|bird|none,people=number' \
  "For each photo, which animal is in it and how many people"
machinefriends submit --input notes/ "Summarise these meeting notes as a list of decisions"
```

The inputs are copied into the task's folder, so the task works on a fixed
snapshot. The understand stage decides how the work is done:

- **per item**: one result per input file, with named fields (fixed by
  `--schema`: `a|b|c` for a fixed set of values, `number`, or a description).
  Images are converted (HEIC too) and scaled to 1024 px, and long, thin
  ones (a banner strip, a spacer) are padded to at most 20:1, which every
  model takes; then they go to a vision model; text files are sent as text.
  Each reply is checked against the fields and asked again once if it
  doesn't fit. An item the model refuses gets an error and the rest carry
  on; three refusals in a row fail the attempt (that's the model, not the
  items). Results go to
  `out/results.jsonl` and `out/results.csv` in the task's folder, and the
  summary counts the values ("animal: cat 80, dog 40, none 92").
- **whole**: one result from all the inputs together, in `out/result.md`.

Evaluation of per-item results checks every item mechanically (all done,
values allowed, not everything the same) and has another model look at a
sample of five items itself. With `--rigor thorough`, a second model from
another family does its own pass over every item; `results.csv` shows both
answers and whether they agree, and the agreement rate is the main evidence
for the confidence.

**Item by item.** The checker's verdict on each item it looked at is kept
(`out/checks.json`). When some sampled items are wrong, only those (and any
without a usable reply) are done again, by the same model, each with the
checker's reason; when most of the sample was wrong, the items nobody
checked are done again too. Items judged correct stay. The next check looks
at the redone items and a fresh sample. After the revisions, a stronger
model the task may use does the items not yet judged correct; without one,
the verdict is final. Either way `results.csv` (`check` column) and
`results.jsonl` (`_check`) say which items were judged `ok` or `wrong`, so a
batch that isn't accepted as a whole still gives you the items that are.

## Not waiting for you

Work shouldn't stop because nobody is there to answer:

- **Questions.** A data task, or work a chore queued, goes ahead on the most
  cautious reading instead of asking (never anything destructive; where
  unsure, "maybe" or "keep"), writes the assumption into its contract and
  evidence, and has a little less confidence. If it asks a second time
  after that, the question waits for you. Code tasks ask, unless the
  project's `.machinefriends.json` sets `"question_hours": 12`: then they go
  ahead on the most cautious reading after that many hours. `machinefriends
  answer ID "..."` works afterwards too: the task runs again with the answer.
- **Stuck chores.** A task queued by a standing order that has waited for an
  answer, or been blocked, longer than `worker.unblock_hours` (6 by default;
  negative turns it off) is cancelled, so the order carries on: its next
  tick sees the batch cancelled and moves on.
- **Failing or stuck orders.** A standing order whose runs keep failing, or
  make no progress (the same work left as the run before, or a report with
  `"progress": false`), or whose submitted batches fail two or more times
  in a row, waits twice as long after each, up to 6 hours, and doesn't
  chain straight into its next run; one that goes well resets it. `status`
  shows the longer interval (`10 min → 1h20m`) and why, each order's
  batches done and failed in the last 24 hours, and "no change since ..."
  when its backlog hasn't moved for two hours or more.

What happened while you were away is in `machinefriends inbox`, under
"Decided without you".

## Rigor

| `--rigor` | what it adds |
|---|---|
| `quick` | understand, execute, evaluate (no confirm step) |
| `standard` (default) | understand, confirm, execute, evaluate |
| `thorough` | as standard, and an acceptance needs a second, independent evaluator; data tasks get a second model's pass over every item |

## Calibration: do the numbers mean anything?

Your decisions are recorded: `apply` counts as good, `discard` of a finished
task as bad, and `machinefriends mark ID good|bad` works for any task with a
verdict (answers, data). `machinefriends calibration` then shows, per
confidence band, verdict and final evaluator, how often the result was good.
A well-calibrated 0.85 is good about 85% of the time; if it isn't, the
evidence weights (in `pipeline.go`) or the evaluators need changing.

## Comparing models on a coding task

The REPL compares chat replies side by side. For coding work, queue the same
task once per model, either by sending one message to several agent-mode slots
in the REPL, or from the command line:

```sh
machinefriends submit --compare local-coder,cloud-coder,cloud-devstral "Add a Median func with tests"
```

Each runs in its own worktree (no understand or confirm stage, so each
actually tries; each is still evaluated), and
`machinefriends queue` / `show` give the outcome, time, tokens and cost of each,
with a branch per model to diff.

## Other programs

Other programs on the Mac can find MachineFriends (`capabilities --json`,
or `~/.machinefriends/capabilities.json`), queue work and read results as
JSON, and get a turn on the machine for GPU work MachineFriends doesn't do
itself (`machinefriends lease -- CMD`; leases count toward fair shares and
show in the queue). The contract is in [clients.md](clients.md).

## Files

```
~/.machinefriends/
  config.json        models, prices, budget, busy rules, overflow, standing orders
  queue/<id>.json    one file per task
  tasks/<id>/        log.txt (everything the model did), conversation.json (paused), worktree/
  spend.jsonl        every cloud call: model, tokens, cost
  health.json        models on cooldown and why (and how long they've been failing)
  summary.json       when the last daily summary went out
  worker.json        the worker's heartbeat, machine state and budget (read by the TUI)
  capabilities.json  what this installation offers other programs (docs/clients.md)
  worker.log         the worker's decisions
```

## Running the worker all the time

`machinefriends worker install` writes a LaunchAgent
(`~/Library/LaunchAgents/com.machinefriends.worker.plist`) that starts the
worker now and at every login, in the background, and restarts it if it
stops. It runs the installed binary with Homebrew's tools on its `PATH`, and
logs to `~/.machinefriends/worker.out.log` (its decisions go to
`worker.log`). Check on it from anywhere with `machinefriends status` or
`/status` in the REPL.

```sh
machinefriends worker restart        # e.g. after installing a new build
machinefriends worker uninstall      # stop it and don't start at login
machinefriends worker install --print  # show the LaunchAgent without installing it
machinefriends worker                # or run it in a terminal instead
```

The first time the worker opens a project in a protected folder
(Documents, Desktop, Downloads), macOS asks whether "machinefriends" may
access it, and the worker waits until you answer; allow it, or change it
later in System Settings → Privacy & Security → Files and Folders. Builds
signed by `make install` keep the answer; a rebuilt, unsigned binary is
asked again.

Only one worker runs at a time. If you start `machinefriends worker` in a
terminal, the background one waits (it retries every minute) and takes over
when yours stops. Stopping a worker pauses its running tasks; they resume
later.
