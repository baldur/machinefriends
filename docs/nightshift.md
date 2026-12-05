# Nightshift on MachineFriends: a proposal

Paddlesnitch's night shift (`docs/night-shift/README.md` in that repo) is a
careful setup: a runner loop picks a job, starts a local model (opencode +
`qwen3.8-64k`) in a deny-by-default `sandbox-exec` profile inside a fresh clone,
and collects a report and a git bundle for `lead` to triage. Its hard rules
include **personal data never leaves the machine**.

This proposal moves the *scheduling* to MachineFriends and keeps everything
that makes nightshift safe exactly where it is. Nothing here requires changing
paddlesnitch for phase 1; I haven't touched that repository.

## What each side is good at

| | nightshift today | MachineFriends |
|---|---|---|
| When to run | loop: on mains power, Ollama up, no other model loaded; checks every 10 min | heavy apps (video editing), keyboard/mouse activity, battery, memory pressure; pauses and unloads models when you start working |
| Sharing the Mac | only "is another model loaded?" | one queue for every project, priorities, one local task at a time |
| Isolation | sandbox.sb, fresh clone, Ollama gate (only chat, only one model) | git worktree + command allowlist (not a sandbox) |
| Results | report + bundle in the runner folder, `lead` triages | task status, logs, branches, `review` / `apply` / `discard` |
| Cloud | never (footage is private) | optional per task/project |

## Phase 1: MachineFriends decides *when* (works today)

Run the existing runner in its one-shot mode as a **standing order**. In
`~/.machinefriends/config.json`:

```json
"standing": [
  {"name": "nightshift",
   "project": "~/Documents/Code/paddlesnitch.com",
   "command": ["bash", "-c",
     "NIGHT_RUN_MINUTES=50 bash <(git -C ~/Documents/Code/paddlesnitch.com show origin/main:scripts/night-shift/run.sh) --once"],
   "interval_minutes": 10,
   "priority": -10,
   "enabled": true}
]
```

and stop the separate `night` tab. `NIGHT_RUN_MINUTES=50` keeps a run inside
the worker's 60-minute limit per task (`worker.task_minutes`); the runner's own
default is 120. Step-by-step setup: [paddlesnitch-setup.md](paddlesnitch-setup.md).
What changes:

- The run starts only when MachineFriends says the Mac is free, so not while
  you're editing video or using the computer. `run.sh --once` keeps its own
  checks (power, pause file, Ollama, no other model) and simply exits when one
  fails.
- It never competes with other queued work: one local task at a time,
  priority -10 puts it after anything you submitted yourself, and the worker
  unloads its own models before starting it (nightshift skips its run when
  another model is loaded).
- `run.sh` still picks the job (least recently run, or `only:` in
  `steer.md`), still runs from `origin/main`, still sandboxes the model.
- Its output lands in the task log (`machinefriends show <id> --log`); reports
  and bundles stay in `~/.paddlesnitch/night-runner/` for `lead` as now.
- Command tasks are always local; nothing about nightshift can reach a cloud
  model.

To run one job now: `machinefriends submit --project ~/Documents/Code/paddlesnitch.com
--kind command --local-only -- bash -c '…run.sh --once --job views'`.

**One gap to know about**: a command task isn't paused when you come back to the
Mac mid-run (only model tasks are); a nightshift run keeps going until its own
deadline. If that matters, phase 2 fixes it.

## Phase 2: one queue, nightshift jobs as tasks

Changes in paddlesnitch (small, and `lead` reviews them like any other):

1. **Jobs as queued tasks.** Instead of `run.sh` looping and picking jobs, a
   standing order per job (`--job views`, `--job mutants`, …) with its own
   interval and priority. The per-job history `pick_job` reads from
   `log.jsonl` moves to the queue, so `machinefriends queue` shows the night's
   work next to everything else.
2. **Pause, don't just skip.** `run.sh` gets a `--pause-file` option (it
   already honours `~/.paddlesnitch/night-runner/pause` between runs); the
   MachineFriends worker writes it when the Mac gets busy and the runner stops
   the model at the next step instead of running on to its deadline.
3. **Report → task result.** After a run, the runner's front matter (`result`,
   `metric`, `before`, `after`) becomes the task's result line, and the bundle
   path its branch, so the worklist panel shows "mutants: 61% → 74%".
4. **lead's triage as a status.** `review` means "lead hasn't looked";
   `apply` stays lead's job (its gate and re-measure-in-sandbox steps don't
   change).

## Phase 3: MachineFriends as the model gateway (optional)

opencode talks to the model through `ollama-gate.mjs` on :11435. The gate
could instead forward to a small MachineFriends endpoint that adds the same
token/speed/context accounting the REPL shows, and logs each call to the task.
The gate's two rules (only chat endpoints, only the night-shift model) stay in
the gate: the sandbox only reaches the gate. Routing nightshift to a cloud model
is **not** proposed: its footage rule forbids it, and `cloud: "never"` in
paddlesnitch's `.machinefriends.json` would make that explicit:

```json
{ "cloud": "never", "exec": ["pnpm test", "pnpm --filter"], "test": "pnpm test" }
```

## What MachineFriends could borrow from nightshift

Nightshift's isolation is stronger than MachineFriends' worktree + allowlist.
The obvious next step for MachineFriends' own agent tasks is the same
`sandbox-exec` approach: a profile that allows writes only to the task's
worktree and network only to Ollama and Bedrock. Its idea of measuring a metric
before and after is also a better definition of "done" than "the tests pass".
