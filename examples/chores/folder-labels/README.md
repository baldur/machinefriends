# folder-labels: an example chore

Labels every file in a folder with a local model (images go to a vision
model), a batch at a time while your Mac is free, and writes the labels to
`labels.csv` here. It never moves or deletes anything.

```sh
cp -r examples/chores/folder-labels ~/code/folder-labels   # make it yours
$EDITOR ~/code/folder-labels/config.json                    # the folder and the labels
machinefriends chore add ~/code/folder-labels
machinefriends status                                       # progress towards its goal
```

Read `chore.py` to see the protocol: the `"chore"` block in
`.machinefriends.json`, one data task in flight, and `$MF_REPORT` with
`remaining`, `done` and `next`. See [docs/chores.md](../../../docs/chores.md).
