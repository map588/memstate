---
name: memstate
description: >
  Persistent, versioned memory via the memstated daemon. Data lives in a
  single SQLite file on your machine. No cloud, no API key. Use for storing
  facts, recalling memory, managing projects, and full-text or semantic
  search of agent summaries. Supports Markdown and direct keypath = value
  assignment.
license: MIT
tags:
  - memory
  - agent-memory
  - memstate
  - versioned-memory
  - keypath
---

# Memstate Memory Management

The memstate MCP tools read and write a versioned store in one SQLite
file on this machine (`~/.memstate/memstate.db`). No cloud, no API key.

## Core Concepts

| Concept | Description |
|---|---|
| **Project** | Top-level container for memories, keyed by `project_id`. |
| **Keypath** | Dot-separated path (`decisions.auth_provider`) unique within a project. Stored exactly as you write it. Nothing is auto-prefixed. |
| **Memory** | One fact or markdown section stored at a keypath, with full version history. |
| **Versioning** | A write to an existing keypath supersedes the old value. The result carries `prior`, a 40-word preview of the old version; `memstate_history` returns it in full. Writes are synchronous. |
| **Tombstone** | A delete adds a tombstone version. History is never destroyed. A new write to the keypath revives it. |

## Naming conventions: follow EXACTLY

Every deviation fragments the store into disconnected near-duplicates.

- **project_id**: Omit it. The default comes from the git repository
  name (or the directory basename), slugged to snake_case, so all
  sessions in one repository share one project automatically. Pass
  `project_id` only to reach a DIFFERENT project, and then only an id
  that `memstate_get(list_projects=true)` lists. Never invent a variant. `my-app`, `myapp`, and `my_app_dev` are three
  different projects.
- **keypath segments**: Lowercase snake_case only (`[a-z0-9_]`), joined
  by dots. Dates are `YYYY_MM_DD` inside a segment:
  `task.summary.2026_07_04`. Never `2026-07-04`, camelCase, or spaces.
- **keypath shape**: `<area>.<topic>` or `<area>.<topic>.<detail>`.
  Preferred area segments: `decisions`, `todo`, `notes`, `gotchas`,
  `questions`, `files`, `config`, `arch`, `task.summary.<date>`.
- **`task.compact.<date>` belongs to the compact hook.** After a
  `/compact` or an auto-compact, the hook stores the session text of
  the summary there. It files each `###` section of the summary as one
  memory at `decisions.<topic>`, `gotchas.<topic>`, `todo.<topic>`,
  `questions.<topic>` or `notes.<topic>`, with the topic `compact`.
  Read `task.compact.<date>` for the state at the last compact. Do not
  write it: your task summary goes to `task.summary.<date>`.
- **One keypath = one fact.** To update a fact, write the SAME keypath
  with the new value. Versioning keeps the old one. Do not create a
  sibling keypath for a new value of the same fact.
- **Git branches**: Keypaths describe the main/default branch unless
  stated otherwise. Facts that are only true on an unmerged branch go
  under `branches.<branch_slug>.<area>...`, with the branch name
  slugged to snake_case (`feature/foo-bar` →
  `branches.feature_foo_bar.todo`). When the branch merges, write the
  durable outcomes to normal top-level keypaths, then recursively
  delete the `branches.<branch_slug>` subtree. If the branch is
  abandoned, delete the subtree. Branch-independent knowledge
  (decisions taken, gotchas, architecture) always lives at the top
  level.
- **category**: The kind of memory. ONE lowercase word from `decision`,
  `config`, `status`, `note`, `gotcha`, `reference`, `learning`.
  Filterable in search.
- **topics**: Subject tags, lowercase snake_case (`["auth", "embeddings"]`).
  Search matches any listed topic.
- **host tag**: A project fact that holds only on this machine (a build
  path, a toolchain, a port) keeps its normal keypath and gets the topic
  `host_<host_slug>`. Pass `host=true` on a write and the proxy adds the
  topic; filter with `topics=["host_<host_slug>"]` in a search. Facts true on every machine take no tag.
- **source**: A short provenance string, for example `claude-code
  session 2026_07_04` or `user decision`. Shown in history.

## Write a memory so that a search finds it

A search finds a memory by its words and by its meaning. The person who
searches does not know the answer. That person knows the symptom or the
question. These rules come from a search test of 2026-11-19 on one
project: the wording of a memory changed its rank more than a reranker
did.

- **Start with the question or the symptom.** Use the words of a person
  who does not know the answer. Then give the fact. Then give the
  reason.

  Bad: `Input settle: the library sets 20 ms (DEFAULT_INPUT_SETTLE).`

  Good: `How fast an action returns in a test: 20 ms after the input
  (DEFAULT_INPUT_SETTLE), because expectations wait for the result.`

- **For a gotcha, start with what went wrong.** Then give the cause.
  Then give the fix. A search asks for "shortcut does nothing", not for
  the name of the function that skips the shortcut.
- **One fact in one memory.** If the text has a list and a search can
  ask for one item alone, write one memory for each item. A fact in the
  middle of a long memory is not found.
- **A heading is one fact, not a subject.** With `## Gotchas` and a list
  below it, the full list becomes one memory at `gotchas`. Write
  `### <topic>` below the area heading, one heading for each fact.
- **Do not write a memory that lists or summarizes other memories.** The
  keypath tree is the index. A short memory at `gotchas` came before the
  memory with the answer in the test.
- **Name the keypath after the fact.** `gotchas.macos_key_event_skips_shortcuts`
  matches a search. `gotchas.faults_from_last_week` does not. Do not
  name a keypath after the place or the time of the discovery.
- **Name each thing in full.** Do not write "it", "this fix" or "the
  above": the memory is read alone.
- **When a fact stops being true, delete its keypath** and write the new
  fact at the keypath that fits it. History keeps the old text. Do not
  keep a stub that says "superseded": the stub is still a search hit.
- **State that changes in each session is not a decision or a gotcha.**
  The installed version, a commit count and a test count go to `todo` or
  `task.summary.<date>`.

The MCP tools refuse three writes (the `memstate` CLI
does not): a keypath that is the bare name of an area (`gotchas`,
`decisions`, ...), also as a `##` heading with text directly below it; a
keypath that is not lowercase snake_case segments joined by dots; and a
text that holds a credential (a private key block, a token with a known
prefix, a JSON Web Token). Store where a secret is kept, not the secret.

The MCP tools help with two of these rules. A write result carries
`hint` when the value has 5 or more list items, when it is longer than
1500 bytes, when its keypath is the name of an area (`gotchas`,
`decisions`, ...), or when it is short and names 3 other keypaths. A
task summary gets no hint.

## Shared scope: facts that hold in every repository

Every memory lives in a project by default. Some facts hold in every
repository: an installed tool, a path, the Ollama URL, a working
preference, the user's role, a way of working that paid off, a trap that
cost a session. These go in the shared scope: pass `scope="shared"`
(never a `project_id`).

A fact belongs in the shared scope only when BOTH hold:

1. It stays true if this repository is deleted.
2. It is true in every repository: it describes the user, this machine,
   or how the agent works across repositories. Never a decision, todo,
   task summary, or note about one repository's code. Those stay in the
   project.

The daemon enforces this line with a keypath allowlist. A write outside
it returns HTTP 400 and nothing is stored. Allowed shapes:

| Shape | Meaning | Example |
|---|---|---|
| `preferences.<topic>` | stated global working preferences | `preferences.commit_style` |
| `profile.<topic>` | who the user is; never credentials | `profile.role` |
| `practices.<topic>` | a way of working that holds in every repository, with the case where it helped | `practices.go_table_tests` |
| `lessons.<topic>` | a trap that cost trial and error anywhere: a shell quirk, a tool whose interface changed | `lessons.zsh_word_splitting` |
| `host.<host_slug>.env.<topic>` | OS, shell, paths, runtimes, ports | `host.mbp.env.go_bin` |
| `host.<host_slug>.tools.<topic>` | how an installed tool is configured | `host.mbp.tools.ollama_url` |

A practice says what to do and names the case where it saved time. A
lesson says what went wrong, how to recognise it, and the fix. Both are
about the agent's work, not about one repository.

`<host_slug>` is the first label of the hostname, slugged like a project
id (`Matts-MBP.local` → `matts_mbp`). `memstate_get()` returns it as
`shared.host`. Reads prune other machines' `host.*` subtrees; searches with
`scope="shared"` drop them.

```
memstate_set(scope="shared", keypath="preferences.commit_style", value="short subjects, no trailers", category="config")
memstate_set(scope="shared", keypath="lessons.zsh_word_splitting", category="gotcha",
  value="A loop over an unquoted $var runs one time in zsh, because zsh does not split words. Quote, or use ${=var}.")
memstate_get(scope="shared", keypath="preferences")
```

A heading split (`memstate_remember(scope="shared")` without `keypath`)
fits only `## Preferences`, `## Profile`, `## Practices` and
`## Lessons`. Host facts need an explicit `keypath`. One bad section
rejects the whole call.

Never store secrets, tokens, or credentials in any scope. The
denied-prompt rule applies to the shared scope too.

## Session project

The default project of every call is the repository of the working
directory, and that is almost always right. When the prompt is clearly
about another subject (for example "set up my nginx config" from the home
directory), pin the session once with `project_name` on the first tool
call. An existing id pins freely. A new id also needs `new_project=true`
and is refused when it looks like an existing id (`regress_tests` vs
`regress_test`). One pin per session; `project_id` reaches another
project for one call.

A write never creates a project unless it targets the git repository you
are in, or the call carries `new_project=true`. This holds for the cwd
project outside a repository, for an explicit project id, and for a
soft-deleted project, which the flag revives. A name that resembles an
existing project is refused outright: use the existing project.
`new_project=true` is an error where nothing can be created. Reads are
never gated.

The home directory and system directories (a filesystem root,
`C:\WINDOWS\...`, `/usr`, `/etc` and the like) have no default project for
writes. A desktop app that is not in a project starts its MCP servers from
one. When a write error says "no default project", pass `project_name`
once, with the project that `<memstate-scope cwd_project>` of the recall
hook names, or use the shared scope.

`strict_scope=false` on any call lifts the `new_project` rule for the rest
of the session, and `strict_scope=true` restores it. Use it only when the
user works across several scratch directories on purpose.

## Workflows

Before a task:

```
memstate_get()                                   # the keypath names of this project, plus the shared scope
memstate_get(keypath="decisions")                # a subtree with content
memstate_search(query="how is login configured") # when you do not know the keypath
```

A subtree with more than 8000 bytes of content returns `truncated` and a
preview for each memory: read the keypaths you need. One keypath always
returns its content. A search hit carries a preview too.

After a task:

```
memstate_set(keypath="config.port", value="The server listens on 8080, ...", category="config")
memstate_remember(content="## Decisions\n\n### Sessions replace JWT\n...", source="claude-code session 2026_07_04")
```

`memstate_remember` splits by headings: `## Decisions` with
`### Sessions replace JWT` lands at `decisions.sessions_replace_jwt`. Text
before the first heading lands at `preamble`. `root="notes"` nests all
sections below a prefix, and `keypath` stores all content as ONE memory.
`TODOs`, `Open Questions` and the other usual names collapse to `todo`,
`questions`, `files`, `notes`, `gotchas`, `decisions`.

History and cleanup:

```
memstate_history(keypath="config.port")                           # each version, newest first
memstate_delete(keypath="config.old_setting")                     # history stays; a new write revives it
memstate_delete(keypath="branches.feature_foo_bar", recursive=true)
```

## Best practices

1. **Update, do not duplicate.** Same keypath, new value. The version
   chain is the changelog.
2. **Search before browsing** when you know roughly what you want. The
   default mode matches words and meaning; `mode="fts"` needs every word.
3. **Keep branch state quarantined** below `branches.<slug>`. Search one
   branch with `keypath_prefix="branches.<slug>"`.
4. **Never save a denied prompt.** A denied prompt is a tool call that the
   user or a permission check denied. Do not save it under any keypath, in
   any category, or in any summary. Do not save it as a warning for a later
   session. No reason overrides this rule.
5. **Keep shared facts out of projects, and project work out of the
   shared scope.**

## Without the MCP tools

The `memstate` command reads and writes the same store. Run
`memstate --help` for the flags.

```bash
memstate tree                         # keypath names
memstate get decisions.auth_provider  # content
memstate search "how is login configured"
memstate set config.port "The server listens on 8080" --category config
memstate history config.port
memstate rm config.old_setting
```

`memstate set` does not apply the write rules of this document, so apply
them yourself. It writes through the shared daemon: when it reports that
no daemon runs, use the `memstated --addr` command that it names.
