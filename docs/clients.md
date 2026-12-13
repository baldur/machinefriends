# Using MachineFriends from other programs

Programs on the same Mac can hand their model work to MachineFriends: a
reading tool that summarises articles, a script that labels photos, a coding
agent with a long refactor. They get the worker's scheduling (local models
when the Mac is free, fair shares with everything else, a daily cloud
budget), its checks (a verdict, a confidence and the evidence) and its
privacy rules.

This page is the **client contract**: the commands, JSON and exit codes a
client may rely on. It has a version, `contract_version` (now `1.1.0`). Within
a major version, fields are only added, never renamed or removed; ignore
fields you don't know.

## The rule for clients

**Work without MachineFriends, and use it only for what it advertises.**
It may not be installed, the worker may not be running, and an older
version may not offer a kind of task. So:

1. Check once at start (and now and then): run `machinefriends capabilities
   --json`. If the command is missing, fails, or its `contract_version` has a
   major version you don't know, do the work yourself (e.g. call Ollama
   directly).
2. Use only the task kinds, inputs and features it lists.
3. Expect work to wait: local work starts when the person steps away from
   the Mac. If you need an answer now, either do it yourself or say so with
   a `--now` lease (below).

## Is it there? `capabilities`

```sh
machinefriends capabilities --json
```

```json
{
  "version": "0.15.0",
  "contract_version": "1.1.0",
  "written": "2026-12-12T09:30:00Z",
  "worker": {
    "installed": true,
    "running": true,
    "heartbeat": "2026-12-12T09:29:55Z",
    "machine_free_now": false,
    "busy_reasons": ["you're using the computer"],
    "last_free": "2026-12-12T08:10:00Z",
    "queued": 3,
    "running_tasks": 0
  },
  "task_kinds": ["code", "chat", "data_per_item", "data_whole"],
  "inputs": ["text", "image"],
  "schema_features": ["enum", "number", "description"],
  "features": ["lease", "wait", "local_only", "after", "priority", "source"],
  "models": [
    {"name": "local-big", "model": "qwen3-next:80b-a3b-instruct-q4_K_M", "strength": 3, "local": true, "vision": false}
  ],
  "max_strength": {"local": 3, "any": 4},
  "privacy": {"local_only_enforced": true, "local_only_flag": "--local-only", "network_listener": false},
  "cloud": {"configured": true, "budget_usd_today": 2, "spent_usd_today": 0.12},
  "limits": {"task_minutes": 60, "max_inputs": null, "max_input_bytes": 2147483648,
             "max_item_chars": 8000, "max_whole_chars": 60000, "max_whole_images": 8, "image_max_side": 1024},
  "memory": {"total_bytes": 137438953472, "free_bytes": 61203283968},
  "commands": {"submit": "machinefriends submit --json [--wait] ...", "...": "..."}
}
```

- `worker.running` is true only with a fresh heartbeat from a live process.
  `machine_free_now` says whether local work would start now; there is no
  estimate of when the Mac will be free (that depends on the person).
- `models` lists every configured model with its strength (1–5) and whether
  it runs on this Mac. `max_strength.local` is the strongest work that can
  stay private.
- `privacy.local_only_enforced`: a task submitted with `--local-only` (or in
  a project whose `.machinefriends.json` says `"cloud": "never"`) never
  reaches a cloud model; if no local model is strong enough it is
  `blocked`, not sent out.
- `limits.max_inputs` is `null`: no limit on the number of input files, only
  on their total size.

The worker also writes the same JSON to `~/.machinefriends/capabilities.json`
with every heartbeat (every few seconds), and once more with
`"running": false` when it stops. Reading the file is cheaper than starting a
process; treat it as a hint and check `written` (more than a minute old means
the worker isn't running). The command is the authority.

## Hand it work: `submit`, `show`, `wait`

```sh
# a question; returns at once with the task as JSON
machinefriends submit --json --kind chat --local-only "Summarise: ..."

# label files; wait for the verdict
machinefriends submit --json --wait --timeout 60 --local-only \
  --kind data --input ~/Pictures/to-sort --schema 'scene=people|places|other,count=number' \
  "Label each photo"

machinefriends show ID --json      # the task as JSON, any time
machinefriends wait ID --json      # block until it has a verdict
```

With `--json`, stdout carries exactly one JSON document per task and every
message goes to stderr. Without `--wait`, `submit --json` returns
immediately with the id and `"state": "queued"`.

Task kinds: `code` is the default kind (`--kind agent`: changes to a git
project, made in a worktree and left on a branch for review);
`chat` is a question whose answer is the result; `data_per_item` and
`data_whole` are `--kind data` with `--input`: one result per file, or one
result from all files together. With `--schema` the task is always per item
(fields: `a|b|c` for an enum, `number`, or a description of the field);
without it, the model that reads the task decides ("label each photo" is per
item, "summarise these notes" is whole).

Useful flags: `--local-only`; `--priority N` (higher first); `--title`;
`--project DIR` (default: the current directory); `--after ID`;
`--rigor quick|standard|thorough`. A program that submits from inside a
MachineFriends task inherits its source and priority (`MF_SOURCE`,
`MF_PRIORITY`).

### The task JSON

Fields covered by the contract (others may appear):

| field | |
|---|---|
| `contract_version` | the contract this document follows |
| `id`, `title`, `kind`, `project` | |
| `state` | `queued`, `running`, `needs-input`, `review`, `done`, `failed`, `blocked`, `cancelled`, `split` |
| `stage` | while unfinished: `understand`, `confirm`, `execute`, `evaluate` |
| `note` | what it is doing or waiting for, in words |
| `question` | with `needs-input`: answer with `machinefriends answer ID "..."` |
| `verdict`, `confidence`, `evidence` | `accepted`, `uncertain` or `rejected`; 0–1; the reasons |
| `result` | the answer, or a summary of the results |
| `artifacts` | result files, e.g. `out/results.jsonl` (one JSON object per input, with `item`, and `_check` once checked: `ok` or `wrong: why`) and `results.csv` (with a `check` column) |
| `assumptions` | questions the task went ahead without asking, on the most cautious reading (1.1) |
| `branch`, `base`, `diff_stat` | code tasks: the change waiting for review |
| `cost_usd` | cloud spending on this task |
| `exit_code` | what `wait` would exit with |
| `lease` | lease tasks only |

### Exit codes

`submit --wait` and `wait`:

| code | meaning |
|---|---|
| 0 | accepted |
| 3 | rejected: no stronger model was left that the task may use (with `--local-only`, the strongest local one); `result` and `evidence` are kept |
| 4 | uncertain: a result, but the checks didn't settle; read `evidence` |
| 5 | needs input: a question for the person |
| 6 | failed, blocked or cancelled, without a verdict |
| 7 | `--timeout` passed; the task carries on |

`submit` without `--wait` exits 0 once the task is queued, and non-zero with
a message on stderr if it couldn't be.

### When the work isn't all good, or raises a question

A data task's results are checked item by item. Items judged wrong are done
again, alone, with the checker's reason; items judged correct are kept. So
even a `rejected` or `uncertain` batch tells you which items you can use:
the ones whose `_check` is `ok`.

A data task, or work queued by a chore, doesn't stop at a question: it goes
ahead on the most cautious reading and lists the question in `assumptions`
(its confidence is a little lower). Code tasks still ask (`needs-input`),
unless the project sets `question_hours`. Your program can answer a question
afterwards with `machinefriends answer ID "..."`, which runs the task again
with the answer.

## Run your own GPU work in turn: `lease`

Some work MachineFriends doesn't do itself: embeddings, transcription with
a local Whisper, an image model. Running it while the worker has a 50 GB
model loaded makes both slow or runs the Mac out of memory. A lease asks for
a turn instead:

```sh
machinefriends lease --memory 8G --minutes 20 --source braingym -- \
  whisper-cli -m ggml-large.bin -f talk.wav
```

1. The lease waits in the queue like any local task: for the person to step
   away, for the local slot, and in fair-share order with everything else.
   The worker decides every `poll_seconds` (10 by default), so even a lease
   with nothing ahead of it takes a few seconds to start.
2. When its turn comes, the worker unloads its own models if `--memory` isn't
   free, and grants it.
3. `lease` runs your command (stdin, stdout and stderr are its own) with
   `MF_LEASE_ID`, `MF_SOURCE` and `MF_PRIORITY` set, and ends the lease when
   it exits, however it exits. If the `lease` process itself is killed, the
   worker notices and ends the lease.

| flag | |
|---|---|
| `--memory 8G` | memory your command needs; also `512M` |
| `--minutes N` | your command is stopped after this long (default 30) |
| `--now` | wait only for the local slot, not for the person to step away |
| `--priority N` | higher goes first (default `$MF_PRIORITY` or 0) |
| `--source NAME` | whose machine time it counts as (default `$MF_SOURCE` or `lease:CMD`) |
| `--wait-max MIN` | give up if no turn comes within this long |
| `--report FILE` | write the outcome as JSON: `id`, `outcome` (`done`, `failed`, `timeout`, `cancelled`, `no_worker`), `waited_seconds`, `exit_code` |

Exit code: your command's own, except when it didn't run to the end:
**8** no worker is running (nothing was run: run it yourself), **6** the
lease ended before its turn (e.g. cancelled), **7** no turn within
`--wait-max`, or your command reached `--minutes`. Since a command may use
these codes too, use `--report` when the difference matters.

Things to know:

- A lease is never paused when the person comes back: MachineFriends can't
  pause another program. That is why it has a time limit. Keep leases short,
  or split long work into several.
- `--memory` decides when the lease starts; it isn't enforced while your
  command runs.
- Your command runs as you, outside MachineFriends' sandbox: it is your
  program, not code a model wrote.
- Ctrl-C (or SIGTERM) while waiting withdraws the lease; while running, it
  is passed on to your command.
- Leases show in `machinefriends queue` and count toward fair shares, so
  one program can't take over the Mac. `cancel ID` ends one.

## Trust

Only programs running as you can use MachineFriends: everything goes
through the `machinefriends` command and files in `~/.machinefriends`. There
is no network port, on purpose. A task's code runs against your files, so
nothing on the network (or a web page making local requests) should be able
to queue work.

## For coding agents

An agent can use all of the above through its shell: check `capabilities`,
then `submit --json --wait` long refactors or test runs on a project, and
read the verdict. Work on code happens in a git worktree and comes back as
a branch for the person to review (`machinefriends apply ID`), never as
changes to their working copy. A project's `.machinefriends.json` sets the
test command, setup (`setup`, `setup_writable`), time limits and network
rules (see [worklist.md](worklist.md#per-project-settings-machinefriendsjson)).
