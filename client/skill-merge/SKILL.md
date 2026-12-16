---
name: memstate-merge
description: >
  Resolve the conflicts of the memory directory (.memstate/) of a git
  repository: memories that two machines changed and that memstate does
  not select between. Use when "memstate load" or a git hook reports a
  conflict, when "memstate merge" exits 1, or when the user asks to
  resolve or merge memstate conflicts.
license: MIT
tags:
  - memory
  - memstate
  - git
---

# Resolve the conflicts of the memory directory

`memstate load` merges the memory files of the other machines into the
store. When two machines changed one memory and neither saw the change of
the other, the keypath is a **conflict**. memstate keeps the version of
the store and does not select a version. You prepare the answers, and
`memstate merge --answers` applies them.

**Target:** the git repository of the working directory. Its project is
the cwd project. When the clone has another directory name, the user
gives `--project ID`; pass it on each command.

## Rules for the work

- **Ask the user for each contradiction.** These are the cases:
  - the options say different things about one fact (another value,
    another decision, another reason);
  - one option is `deleted` and the other is a live memory;
  - an option has `"replaced": true` (a version of this store that a
    file of another host replaced).
- **Do not ask for the other cases.** Decide them, then report each
  decision:
  - the options differ only in form (spelling, order, line breaks,
    words with the same meaning): take the option that the most hosts
    hold, else the newest `updated`;
  - each option adds facts and no fact contradicts another: write one
    text that holds each fact of each option (a `content` answer).
- **Do not add a fact. Do not drop a fact.** A `content` answer holds
  only the facts of the options.
- **Never put a credential into an answer.** `memstate merge` does not
  check the text, as the MCP tools do.
- **Do not edit a file below `.memstate/`.** Do not edit
  `memstate.json`. Do not run `memstate repo-key` with `--forget`,
  `--get` or `--set`.
- **Do not commit.** Tell the user what to commit.

## 1. Get the conflicts

```bash
d=$(mktemp -d); memstate merge --json > "$d/conflicts.json"; echo "exit $? dir $d"
```

Write stdout to a file and read the file: `--json` first saves the
store to the files, and it writes the report of that save on stderr,
which your shell shows with stdout. Keep the files in the temporary
directory, never in the repository: they hold the text of the memories,
also when the memory directory is encrypted.

Stop and tell the user when the command fails with one of these:

| The error says | What the user does |
|---|---|
| `names no key` or `names the key` | Somebody changed `memstate.json`. The user restores it from git history. Do not run `repo-key --forget`: that accepts the change. |
| `no key` and `repo-key --set` | The user runs `memstate repo-key --set` in a terminal and pastes the key. You do not see the key. |
| `joined` and `init --hooks --project` | The project of this directory was joined into another. Give the user the command of the message. |
| `run "memstate init"` | The repository has no memory directory. There is nothing to merge. |
| `memory directories are off` | The user turned memory directories off on this machine, or never turned them on. Do not turn them on yourself: give the user the command of the message. |

## 2. Read the plan

The file has this form:

```json
{
  "project": "my_repo",
  "conflicts": [
    {
      "keypath": "decisions.cache_size",
      "guard": "3f9a0c1d2e4b5a69",
      "options": [
        {"id": "a1b2c3d4e5f6", "hosts": ["laptop"], "store": true, "updated": "2026-12-10T09:12:00Z", "content": "The cache holds 64 entries..."},
        {"id": "0f1e2d3c4b5a", "hosts": ["desktop"], "store": false, "updated": "2026-12-11T17:40:00Z", "content": "The cache holds 128 entries..."}
      ]
    }
  ]
}
```

- `conflicts` is empty: there is no conflict. Report that and stop.
- `hosts`: the machines whose file holds the option. `store`: this
  machine holds it now.
- `deleted: true`: the option is a deletion and has no content.
- `category`, `topics`, `source` can also be in an option.

## 3. Write the answers

Write one answer for each conflict that you decided or that the user
answered, to `answers.json` in the same temporary directory:

```json
{
  "answers": [
    {"keypath": "decisions.cache_size", "guard": "3f9a0c1d2e4b5a69", "take": "0f1e2d3c4b5a"},
    {"keypath": "notes.build_flags", "guard": "9c8b7a6f5e4d3c2b", "content": "The release build uses -trimpath. The reason: ..."},
    {"keypath": "todo.old_task", "guard": "1a2b3c4d5e6f7a8b", "delete": true}
  ]
}
```

- Copy `keypath` and `guard` from the plan without a change.
- Set exactly one of `take` (the `id` of an option), `content` (a new
  text) or `delete` (`true`). memstate refuses an answer with two, and
  a field that it does not know.
- A `content` answer keeps the category and the topics of the version of
  this store.
- Leave out a conflict that has no answer yet. It stays a conflict.

## 4. Apply the answers

```bash
memstate merge --answers "$d/answers.json"; echo "exit $?"
```

`--answers -` reads the answers from stdin.

- Exit 0: each answer applied.
- Exit 1 with "the conflict changed after the question": a pull, a load
  or a write changed the conflict after step 1. Do not send the answers
  again. Go back to step 1 and decide the new plan.
- Exit 1 with "not a conflict now": another machine or a load resolved
  it. Nothing to do.

Then run step 1 again. The plan must have no conflict, or only the
conflicts that wait for the user. Remove the temporary directory
(`rm -r "$d"`) when the work is done.

## 5. Report

Tell the user:

- each keypath that you resolved, and the rule that decided it (same
  fact in another form, or a combination of facts);
- each keypath that waits for an answer, with its options in short;
- that the resolutions are in the files of this machine below
  `.memstate/<host>/`, and that a commit and a push send them to the
  other machines. With the git hooks of `memstate init --hooks`, the
  commit stages them.
