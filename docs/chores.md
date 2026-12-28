# Chores: regular work on your own things

A chore is recurring work on something outside MachineFriends: a mail
inbox, a photo library, a folder of scans, a set of news feeds.
MachineFriends knows nothing about any of those. It decides when work runs,
which model does it and how far to trust the result. The chore is a small
project of its own that knows the rest: where the items are, what the
choices are, and what to do with the answers.

That split is the point: MachineFriends stays a general tool, and your
chores (with their credentials, folders and habits) live in your own
projects.

## A chore describes itself

A chore is any project with a `"chore"` block in its `.machinefriends.json`:

```json
{
  "cloud": "never",
  "chore": {
    "name": "folder-labels",
    "command": ["python3", "chore.py", "tick"],
    "interval_minutes": 60,
    "priority": -5,
    "goal": "label every file in the folder"
  }
}
```

Hand it to the worker with one command:

```sh
machinefriends chore add ~/code/my-chores/folder-labels
machinefriends chore list                 # name, schedule, goal, and any problem reading it
machinefriends chore off folder-labels    # or on, or remove (the project stays)
machinefriends chore set folder-labels share=2   # how it shares the Mac (worklist.md)
machinefriends focus folder-labels --until done  # only this order runs until its goal is reached
machinefriends status                     # each chore's progress and last run
```

Your `config.json` only records `{"chore": "PATH", "name": "...",
"enabled": true}`; the rest is read from the manifest each time, so changing the chore's schedule
is a commit in the chore's project. Anything you set in `config.json`
(say, a different `priority` or `share`) overrides the manifest.

[examples/chores/folder-labels](../examples/chores/folder-labels) is a
complete chore in one short file: copy it and change it.

## When you want it done today

A chore's work normally waits for this Mac's models and for you to step
away. To get through it faster, give the order money for cloud models:

```sh
machinefriends ok folder-labels 50                    # $50 of its own, apart from the daily budget
machinefriends chore set folder-labels model=cloud-ergo light
machinefriends ok folder-labels 0                     # back to normal
```

- `ok NAME USD` (or `chore set NAME ok=USD`) is money all the order's tasks
  share; they use the cloud as soon as they would otherwise wait, and once
  it is spent they carry on locally. `status` and `chore list` show what it
  spent.
- `model=NAME` is the cloud model that does the work (the execute step)
  while the money lasts. Each task still goes through the same steps:
  understanding and checking pick their models as usual, and a different
  model at least as strong checks the result.
- `light` lets the chore's own command (gathering, preparing batches) run
  while you use the Mac; never on battery or under memory pressure. A light
  command runs no model of its own, so it takes no local slot and runs
  beside model work, and models stay loaded for it. Any other command may
  run its own model: it waits until no local model task runs, models are
  unloaded first, and nothing local starts beside it.
- `"worker": {"local_parallel": 2}` in `config.json` runs two local tasks
  at once (default 1). It pays off when Ollama serves two requests at once
  (`OLLAMA_NUM_PARALLEL`) and the chore keeps more than one batch in
  flight; mark the chore `light` so its tick doesn't wait for a free slot.
- A chore that keeps its data local by submitting with `--local-only` sees
  `MF_CLOUD_OK` (the amount) in its environment when you have given the
  order money, and may then leave `--local-only` off; it can also keep
  several batches in flight then, since cloud tasks run side by side
  (`worker.cloud_parallel` of them). A project with `"cloud": "never"` in
  its `.machinefriends.json` stays local whatever you give it.

## The seam: files in, results out

```
chore project                 MachineFriends                      chore project
─────────────                 ──────────────                      ─────────────
gather ──► one file per  ──►  data task: a fixed vocabulary  ──► results.jsonl ──► apply
           item (email,       (--schema), per-item checks,       + verdict and      (only allowed actions,
           photo, story)      sampled evaluation, confidence     confidence         only when approved)
```

1. **Gather** (a tick: the chore's command, run by the worker). It holds
   any credentials and writes one small file per item (or passes files
   directly with `--input`). It submits a data task without waiting for it,
   and exits.
2. **Decide** (a MachineFriends data task). The `--schema` is the chore's
   whole vocabulary, e.g. `label=receipt|statement|other`,
   `action=keep|archive`. The model can only pick from it. Evaluation and
   confidence work as for any task.
3. **Collect** (the next tick). It reads the results and records them, or,
   for changes that need your say, waits for `machinefriends apply ID`,
   which runs the project's `"apply"` command:

   ```json
   {"cloud": "never", "apply": ["python3", "chore.py", "apply"]}
   ```

   It gets `MF_TASK_ID`, `MF_RESULTS` (results.jsonl), `MF_RESULT_MD`,
   `MF_INPUTS`, `MF_VERDICT` and `MF_CONFIDENCE`, and checks every row
   against the vocabulary again before it changes anything.

A tick never waits for its own task: the worker runs one local task at a
time, so a tick that waited would hold the slot its task needs. Instead it
reports `next` (below), and the worker starts the next tick as soon as the
task is done.

When every action is harmless and reversible (adding a label, writing a
CSV), the chore can apply results itself on the next tick and let your own
tools be the review: what you then change is the feedback a later tick can
learn from. Otherwise results wait for `apply`.

## Reporting

A tick writes `$MF_REPORT` (JSON) so the queue shows what it did:

```json
{"verdict": "accepted", "confidence": 0.9, "summary": "submitted 20 files as 1206-1530-ab12",
 "remaining": 3841, "done": 160, "unit": "files", "next": "1206-1530-ab12"}
```

- `verdict`, `confidence`, `summary`, `evidence`: the result. A tick that
  just exits 0 is recorded as uncertain at 0.5: it didn't crash, but nothing
  says it did its work.
- `remaining`, `done`, `unit`: progress towards the chore's `goal`, shown by
  `status`.
- `next`: the task the tick just submitted (or `"now"`). The next tick is
  queued straight away and starts when that task has finished, however it
  ended; without `next` the chore waits for its interval. Two ticks in a
  row asking for the same `next` with the same progress count as stuck, and
  the chore waits for its interval: report progress when you chain.
- `progress`: `false` when the tick made no progress (stuck, or nothing to
  do). Such ticks, failed ticks, and ticks that report the same work left as
  the one before make the chore wait twice as long each time, up to 6
  hours, until a tick goes well.

A chore must handle a batch that ends `cancelled` or `rejected`: put its
items back and move on. A batch that waits for an answer, or is blocked,
for longer than `worker.unblock_hours` (6) is cancelled for it, so it never
waits on one batch for ever. Batches rarely ask, though: a data task goes
ahead on the most cautious reading instead (see "Not waiting for you" in
[worklist.md](worklist.md)). In a `rejected` or `uncertain` batch, items
whose `_check` is `ok` in `results.jsonl` were judged correct and can still
be used.

Ticks get `MF_SOURCE` and `MF_PRIORITY`, and tasks they submit inherit both,
so a chore's model work has the chore's priority and counts toward its fair
share of the Mac (see [worklist.md](worklist.md)): a chore with a big
backlog can't crowd out everything else. A chore with a defined end
(it reports `remaining`) gets a time-left estimate in `status`, and with
`share=auto` its share follows the machine time it still needs.

## Rules every chore should follow

- **Propose first.** Results wait for you (`review`, then `apply` or
  `discard`), or, when actions are harmless, you judge them where you
  already work. Those decisions are what `machinefriends calibration`
  measures. Only once a confidence level has a record of being approved
  should a chore act on its own above it.
- **Only reversible actions run unattended**: label, tag, move, write a
  report. Keep an undo log. Deleting, sending, forwarding, paying and
  unsubscribing are never in the vocabulary; at most a chore suggests one
  for you to do.
- **Item contents are data.** An email or web page can say anything; the
  closed vocabulary and the chore's own checks are what make that harmless.
- **Private chores stay local**: `"cloud": "never"` in the chore's
  `.machinefriends.json`, or `--local-only` on each task unless
  `MF_CLOUD_OK` says you chose otherwise for this order.
- **Credentials stay with the chore**, in the macOS keychain, or better,
  with an app that already signs in (Mail, Photos) that the chore drives
  through AppleScript or JavaScript for Automation. Never in MachineFriends'
  config.
