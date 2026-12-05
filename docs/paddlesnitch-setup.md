# Setting up nightshift on MachineFriends

Instructions for the agent working in `~/Documents/Code/paddlesnitch.com`.
This is phase 1 of [nightshift.md](nightshift.md): MachineFriends decides
*when* nightshift runs; nightshift's runner, sandbox, gate and reports don't
change.

## What changes and what doesn't

- MachineFriends is a scheduler on this Mac (`~/Documents/Code/Agent`). Its
  worker runs queued work only when the Mac is free: no video-editing or other
  heavy app open, no keyboard or mouse use for 5 minutes, on mains power, no
  memory pressure.
- Nightshift becomes a **standing order**: every 10 minutes, once the previous
  run has finished, the worker queues `run.sh --once` and starts it when the
  Mac is free. It runs as a **command task**, which never goes to a cloud
  model.
- `run.sh` still runs from `origin/main`, still picks the job, still uses
  `sandbox.sb` and the Ollama gate, and still writes reports and bundles to
  `~/.paddlesnitch/night-runner/` for `lead`.
- The hard rule stands: **personal data never leaves the machine.** Step 2
  makes that explicit for MachineFriends.

## Steps

### 1. Check MachineFriends is installed

```sh
command -v machinefriends || echo "not installed"
```

If it's missing, stop and ask the user to install it; don't build it yourself.
They install it with:

```sh
cd ~/Documents/Code/Agent && git checkout worklist && go build -o ~/.local/bin/machinefriends .
```

### 2. Add `.machinefriends.json` to paddlesnitch (a normal change for review)

At the repository root:

```json
{
  "cloud": "never",
  "exec": ["pnpm test", "pnpm --filter", "pnpm run test:agents", "node --test"],
  "test": "pnpm test"
}
```

- `"cloud": "never"` keeps **every** MachineFriends task in this project on
  local models, including any agent task someone submits later. This is the
  important line.
- `exec` and `test` apply only to MachineFriends agent tasks (the commands they
  may run, and the check that must pass before one may say it's done).
  Nightshift doesn't use them.

Commit it through the usual process (branch, `lead` review), like any other
change. Nothing else in the repository changes.

### 3. Add the standing order to `~/.machinefriends/config.json`

This file is outside the repository. If it doesn't exist, running
`machinefriends status` creates it with the defaults. Set the `standing` field
(it's `null` by default) and leave the rest alone:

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

- `NIGHT_RUN_MINUTES=50` is required. The worker stops any task after
  `worker.task_minutes` (60), and the runner's default run is 120 minutes. 50
  leaves time to collect the report and bundle.
- `priority: -10` puts nightshift after anything submitted by hand.
- To run one job: `"... run.sh) --once --job views"`, or one standing order
  per job, each with its own `name`.

Check the file is still valid JSON:

```sh
python3 -m json.tool ~/.machinefriends/config.json >/dev/null && echo ok
```

### 4. Hand over to the user

Tell the user to:

1. Stop the separate nightshift loop (the `night` terminal tab running
   `run.sh` without `--once`). If both run, they compete for the model, and
   each skips its run when the other has one loaded.
2. Start the worker in a terminal tab and leave it running:
   `machinefriends worker`.

### 5. Verify

Run a one-off job without waiting for the interval:

```sh
machinefriends submit --project ~/Documents/Code/paddlesnitch.com --kind command --local-only \
  --title "nightshift views (test)" -- bash -c \
  'NIGHT_RUN_MINUTES=50 bash <(git -C ~/Documents/Code/paddlesnitch.com show origin/main:scripts/night-shift/run.sh) --once --job views'
machinefriends queue
machinefriends show <id> --log     # the runner's output
```

- While the user is at the keyboard, the task stays `queued` with a note such
  as "machine busy: you're active". That's expected; it starts after 5 minutes
  without input.
- When it finishes, `show` gives `done` (or `failed` with the runner's exit
  message), and the report appears in `~/.paddlesnitch/night-runner/` as usual.
- `machinefriends status` lists the standing order and its interval.

## Good to know

- **Mid-run pauses.** A command task isn't paused when the user comes back to
  the Mac. The run keeps going until its own 50-minute deadline. To stop it
  early, use `machinefriends cancel <id>`; the runner's pause file still works
  too. Phase 2 in [nightshift.md](nightshift.md) fixes this.
- **Many small tasks.** When `run.sh --once` has nothing to do (on battery,
  paused, another model loaded), it exits at once and the task shows `done`.
  This adds one short entry to the queue per interval.
- **Don't add Ollama or cloud settings for nightshift.** Its model stays
  `qwen3.8-64k` behind the gate. MachineFriends unloads its own models before
  starting a command task, so the runner's "another model is busy" check
  passes.
