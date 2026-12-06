#!/usr/bin/env python3
"""An example MachineFriends chore: label every file in a folder.

It shows the whole chore protocol in one small file:

  * .machinefriends.json describes the chore (command, schedule, goal), so
    `machinefriends chore add PATH` is all the setup there is.
  * Each tick collects the batch it submitted last time, then submits the
    next one as a data task with a fixed vocabulary (--schema) and exits;
    it never waits, since the worker runs one local task at a time.
  * It reports through $MF_REPORT: what it did, how much is left
    (remaining/done/unit: progress towards the goal) and `next`, the task
    it just submitted, so the next tick runs as soon as that is done.
  * Results go to labels.csv next to this file. Nothing in the folder is
    moved, renamed or deleted: what to do with the labels is up to you.

Usage: chore.py tick | status
"""
import csv
import json
import os
import shutil
import subprocess
import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent
STATE = HERE / "state.json"
LABELS = HERE / "labels.csv"


def config() -> dict:
    cfg = json.loads((HERE / "config.json").read_text())
    cfg["folder"] = Path(os.path.expanduser(cfg["folder"]))
    return cfg


def load_state() -> dict:
    return json.loads(STATE.read_text()) if STATE.exists() else {"pending": None, "batch": [], "done": []}


def save_state(st: dict) -> None:
    STATE.write_text(json.dumps(st, indent=1))


def mf(*args: str) -> subprocess.CompletedProcess:
    exe = os.environ.get("MF_BIN") or shutil.which("machinefriends") or "machinefriends"
    return subprocess.run([exe, *args], capture_output=True, text=True)


def report(summary: str, remaining: int, done: int, next_task: str = "", verdict: str = "accepted") -> None:
    print(summary)
    if os.environ.get("MF_REPORT"):
        r = {"verdict": verdict, "confidence": 0.9, "summary": summary,
             "remaining": remaining, "done": done, "unit": "files"}
        if next_task:
            r["next"] = next_task
        Path(os.environ["MF_REPORT"]).write_text(json.dumps(r))


def todo(cfg: dict, st: dict) -> list[str]:
    seen = set(st["done"]) | set(st["batch"])
    files = sorted(p for p in cfg["folder"].rglob("*") if p.is_file() and not p.name.startswith("."))
    return [str(p.relative_to(cfg["folder"])) for p in files if str(p.relative_to(cfg["folder"])) not in seen]


def collect(cfg: dict, st: dict) -> str:
    """Read the finished batch's results into labels.csv. Returns what happened."""
    tid = st["pending"]
    r = mf("show", tid, "--json")
    info = json.loads(r.stdout) if r.returncode == 0 else {}
    status = info.get("status", "unknown")
    if status not in ("done", "review", "failed", "cancelled"):
        return f"batch {tid} is still {status}"
    results = next((Path(a) for a in info.get("artifacts") or [] if a.endswith("results.jsonl")), None)
    st["pending"] = None
    if status in ("failed", "cancelled") or not results or not results.exists():
        st["batch"] = []  # its files are tried again
        return f"batch {tid} did not work ({status}); its files will be tried again"
    allowed = set(cfg["labels"])
    new = not LABELS.exists()
    n = 0
    with LABELS.open("a", newline="") as f:
        w = csv.writer(f)
        if new:
            w.writerow(["file", "label", "why"])
        names = {Path(p).name: p for p in st["batch"]}
        for line in results.read_text().splitlines():
            row = json.loads(line)
            path = names.get(Path(row.get("item", "")).name)
            if path and row.get("label") in allowed:  # anything outside the vocabulary is dropped
                w.writerow([path, row["label"], row.get("why", "")])
                n += 1
    st["done"] += st["batch"]
    st["batch"] = []
    return f"labelled {n} files from batch {tid}"


def tick() -> int:
    cfg, st = config(), load_state()
    notes = []
    if st["pending"]:
        notes.append(collect(cfg, st))
        save_state(st)
        if st["pending"]:  # still running: check again when it's done
            report(notes[-1], len(todo(cfg, st)), len(st["done"]), st["pending"])
            return 0
    left = todo(cfg, st)
    batch = left[: int(cfg["batch"])]
    if not batch:
        report("; ".join(notes + ["nothing left to label"]), 0, len(st["done"]))
        return 0
    schema = {"label": "|".join(cfg["labels"]), "why": "one short sentence"}
    inputs = [arg for p in batch for arg in ("--input", str(cfg["folder"] / p))]
    prompt = "Label each file with one of:\n" + "\n".join(f"- {k}: {v}" for k, v in cfg["labels"].items())
    r = mf("submit", "--project", str(HERE), "--local-only", "--schema", json.dumps(schema),
           "--title", f"label {len(batch)} files", *inputs, prompt)
    tid = next((w.rstrip(":") for w in r.stdout.split() if w[:4].isdigit() and "-" in w), "")
    if r.returncode != 0 or not tid:
        report(f"submit failed: {(r.stdout + r.stderr).strip()[:200]}", len(left), len(st["done"]), verdict="rejected")
        return 1
    st["pending"], st["batch"] = tid, batch
    save_state(st)
    report("; ".join(notes + [f"submitted {len(batch)} files as {tid}"]), len(left) - len(batch), len(st["done"]), tid)
    return 0


def status() -> int:
    cfg, st = config(), load_state()
    print(f"{cfg['folder']}: {len(st['done'])} labelled, {len(todo(cfg, st))} to go, batch running: {st['pending'] or 'none'}")
    return 0


if __name__ == "__main__":
    sys.exit({"tick": tick, "status": status}.get(sys.argv[1] if len(sys.argv) > 1 else "", lambda: print(__doc__) or 2)())
