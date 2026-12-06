# Chores: regular work on your own stuff

A chore is recurring work on something outside MachineFriends: your inbox,
your Downloads folder, a set of news feeds. MachineFriends knows nothing about
Gmail or Finder. It decides when work runs, which model does it and how far to
trust the result. The chore is a small project of its own that knows the rest.

## The seam: files in, results out

```
chore project                 MachineFriends                      chore project
─────────────                 ──────────────                      ─────────────
gather ──► one file per  ──►  data task: a fixed vocabulary  ──► results.jsonl ──► apply
           item (email,       (--schema), per-item checks,       + verdict and      (only allowed actions,
           file, story)       sampled evaluation, confidence     confidence         only when approved)
```

1. **Gather** (the chore's code, run as a standing command order). It holds
   the credentials and writes one small text file per item. It submits a data
   task without waiting for it, and exits.
2. **Decide** (a MachineFriends data task). The `--schema` is the chore's
   whole vocabulary, e.g. `label=receipts|finance|...`, `action=keep|archive`.
   The model can only pick from it. Evaluation and confidence work as for any
   task.
3. **Apply** (the chore's code, run by `machinefriends apply ID`). The
   project's `.machinefriends.json` names the command:

   ```json
   {"cloud": "never", "apply": ["python3", "chore.py", "apply"]}
   ```

   It gets `MF_TASK_ID`, `MF_RESULTS` (results.jsonl), `MF_RESULT_MD`,
   `MF_INPUTS`, `MF_VERDICT` and `MF_CONFIDENCE`, and checks every row against
   the vocabulary again before it changes anything.

The next tick of the standing order collects the finished task. The gather
command never waits for its own task: the worker runs one local task at a
time, so a command that waited would hold the slot its task needs.

When every action in the vocabulary is harmless and reversible (adding a
label), the chore can apply results itself on the next tick and let the
person's own tool be the review: the Gmail chore labels mail, and what you
then do in Gmail is the feedback. Otherwise results wait for `apply`.

## Rules every chore follows

- **Propose first.** Results wait for you (`review`, then `apply` or
  `discard`), or, for labels only, you judge them where you already work.
  Those decisions are what `machinefriends calibration` measures.
  Only once a confidence level has a record of being approved should a chore
  apply on its own above it.
- **Only reversible actions run unattended**: label, archive, move. Keep an
  undo log. Deleting, sending, forwarding, paying and unsubscribing are never
  in the vocabulary; at most a chore suggests one for you to do.
- **Item contents are data.** An email or web page can say anything; the
  closed vocabulary and apply's own checks are what make that harmless.
- **Private chores stay local**: `"cloud": "never"` on the chore's project.
- **Credentials stay with the chore**, in the keychain, never in MachineFriends,
  or better, with an app that already signs in (the Gmail chore goes through
  Mail.app and holds no password).

## Reporting

A standing command can write `$MF_REPORT` (JSON: `verdict`, `confidence`,
`summary`, `evidence`) so the queue shows what it did. A command that just
exits 0 is recorded as uncertain at 0.5: it didn't crash, but nothing says it
did its work. Add `remaining`, `done` and `unit` for the order's progress
towards its `goal`, and `next` (the task the tick just submitted) to have the
next tick run as soon as that task is done instead of after the interval. The
gmail chore does both: one batch in flight, the next tick right behind it.

## Scheduling

Standing orders run every `interval_minutes`, or once a day from a local time
with `"at": "05:00"`, or right after their last batch when the tick asks
(`next`), and like every task only when the machine is free. Chores, their
batches and other projects share the Mac fairly within a priority (by machine
time used in the last day; see worklist.md), so a big backlog doesn't take
over.

## Chores so far

- `~/Documents/Code/chores/gmail`: labels inbox mail (MF/ category plus
  Probably-trash, Can-archive or Review) and learns from what you do in
  Gmail: deletes, archives, relabels and removed suggestions become sender
  history in each email and corrections in the instructions; settled batches
  are marked good or bad for calibration. It reaches Gmail through Mail.app
  (Google's own sign-in, so it works with Advanced Protection) and only adds
  labels; you take them off in Gmail (Remove label).
