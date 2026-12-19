# CLAUDE.md

Guidance for agents that work in this repository. This file holds the rules that a change can break. The reasons, measurements and history are in memstate (project `memstate_mcp`: `decisions`, `gotchas`, `notes`). Search there before you reverse a rule, and put new history there, not here.

## Build and test

Two processes: a Go daemon in `server/` and a TypeScript MCP proxy in `client/`. Go 1.27+ and Node 18+.

```bash
make build            # server/memstated and client/dist/
make test             # go test + go vet (both systems) + proxy smoke run + MCP regression suite
make install          # memstated and memstate on GOBIN, memstate-mcp on PATH (npm link)
make install-skill    # the skills and the Claude Code hooks in ~/.claude
make release          # five platform binaries + memstate-mcp.tar.gz + SHA256SUMS in dist/

cd server && go test -run TestStoreRoundTrip    # one Go test
node client/dist/index.js --test                # start a daemon, check /health, list the tools
node client/test/regression.mjs                 # each MCP tool over stdio against a temporary store
```

- `make test` rebuilds `server/memstated` and `client/dist`. An npm-linked `memstate-mcp` starts these files, so a build in the linked checkout can serve the live store. Use a separate git worktree for feature work.
- **Each test or smoke run that starts the binary or the proxy sets `MEMSTATE_CONFIG=off`**, its own `MEMSTATE_DB` and `MEMSTATE_NO_UPDATE_CHECK=1`. Without them the config file, the store or the network of the developer leaks in.
- The Makefile also runs on native Windows in `cmd.exe`. A recipe uses the macros at the top (`RM_RF`, `CP_FILE`, `SAY`, ...) and no direct shell command.
- Do not add `Co-Authored-By:` trailers to commits.

`memstated --help` and `memstate --help` list every command and flag.

## Architecture

```
MCP client ──stdio──> client/dist/index.js ──HTTP loopback──> server/memstated ──> SQLite
              (MCP)        (thin TS proxy)                     (Go daemon, REST)
```

**All storage logic is in the daemon.** The proxy speaks MCP, renders results for a model, and holds the state of one session. A new tool needs a route in `server/http.go` (`newRouter`) and an entry in `client/src/index.ts` (`TOOLS`).

| File | Job |
|---|---|
| `server/store.go` | versioned keypath store, FTS, vectors, projects |
| `server/hybrid.go`, `embed.go`, `rerank.go` | hybrid search, embedding server, optional reranker |
| `server/http.go`, `guard.go` | REST routes, refusal of browser requests |
| `server/names.go`, `scope.go` | names that the store accepts, the `_shared` allowlist |
| `server/extract.go` | heading split of `memstate_remember` |
| `server/recall.go`, `compact.go` | the Claude Code hooks `memstated recall` and `memstated compact-hook` |
| `server/cli.go`, `dump.go`, `join.go`, `tui*.go` | the human CLI `memstate` and the terminal browser |
| `server/export.go`, `purge.go` | export, import, purge |
| `server/config.go`, `upgrade*.go`, `main.go` | settings, self-upgrade, daemon start |
| `client/src/index.ts` | tools, session project, daemon lifecycle, result rendering |
| `client/src/rules.ts` | the write rules (the only copy) |
| `client/src/audit.ts`, `snapshot.ts` | `memstate-mcp audit` and `memstate-mcp snapshot` |
| `client/skill*/`, `.claude/hooks/` | the skills and hook scripts that the installers copy |

## Rules of the store

- Each write appends a row to `memories` and never updates one. The same content and metadata as the current version is `unchanged` and adds no row.
- A delete appends a tombstone. Any write revives a soft-deleted project (`ensureProject`); `ProjectDeleted` gates reads and deletes only.
- `Purge` is the only operation that removes rows. It is a human action in `memstate ui`: no route and no MCP tool, because a program that reaches the daemon must not erase history. An import does not bring a purged version back (table `purged`).
- A subtree is `keypathScope`, in one place. Never use `LIKE` for a keypath: it ignores ASCII case, and stores hold upper case.
- Only the current version is in `memories_fts` and `keypath_embeddings`. Both insert sites (`writeExec`, `mergeKeypath`) write the `project_id` column of the FTS table.
- The daemon refuses unknown request fields. Accept a field only when it does something. A proxy that sends a new field sends the request again without it when an older daemon refuses it (`readKeypaths` shows the pattern).
- `checkWriteNames` is an alphabet for safety, not the snake_case convention, and a tombstone skips it. An import converts an unsafe keypath and reports it.
- The pool has 2 to 4 connections with `_txlock=immediate`. More connections made it slower.

## Search

- `hybrid` fuses words (any word) and meaning (cosine above the threshold) by reciprocal rank. With no embedder, or after a failed call, it answers with words only and a `degraded` reason, never 5xx. Only the explicit `semantic` mode fails.
- Embedding calls go through two budgets, `embedContentSem` and `embedQuerySem`. Do not call the model server outside them: a write storm took a laptop down.
- A store holds one vector length per model name (`UpsertKeypathEmbedding`, `vectorSizeError`). `checkVector` refuses a vector of zeros, because a failed vector arrives as zeros.
- The reranker is off until `MEMSTATE_RERANK_MODEL` is set. Without one a search must cost nothing more. A failure gives the fused order with `rerank_degraded`. The recall hook sends `rerank: false`, because it runs on each prompt.

## Daemon lifecycle

`ensureDaemon` in the proxy selects one of three modes:

- **Shared** (default): one daemon per database. Attach to the address in `daemon.addr` next to the store, else to `127.0.0.1:8765`, else start a detached daemon there. A custom `MEMSTATE_DB` with no daemon gets child mode, because the default port belongs to the default store.
- **Attach** (`MEMSTATE_ADDR`): attach, or start a detached daemon on a local address. A program that is not memstate on the port is an error.
- **Child** (`MEMSTATE_CHILD=1`): a private daemon on a random port. It prints `MEMSTATE_READY addr=...` on stderr and stops when the process of `--owner-pid` is gone.

A shared daemon can stop on its idle timeout while a proxy is open. `daemonFetch` then runs `ensureDaemon` again and sends the request one more time. `compact-hook` starts a daemon too (`ensureSharedDaemon`). `recall` and the CLI do not.

`stop`, `restart` and `upgrade` can meet the daemon of another machine through `MEMSTATE_ADDR`. `restart` and `upgrade` touch a daemon only when `locateDaemon` says that it is here.

An unknown word is an error with exit 1, never a daemon start. Exit 2 is reserved: a hook reads it as "block", and the proxy as "port occupied".

## Settings

`~/.memstate/config.env` holds `MEMSTATE_*` lines. The daemon and the proxy export each key that the environment does not set, so the order is flag, environment, file, default, and no other code knows the file. A new setting goes into `configSettings` and the README table. `memstate-mcp setup` writes settings there and never into the arguments of an agent config, which installers rewrite.

## The request guard

The daemon has no login. A loopback address is the access control for programs, and `requestGuard` refuses what only a browser sends: a `Host` name with a dot that is not the bind name, an `Origin` header, a `Sec-Fetch-Site` other than `none`, a body that is not JSON. Each client must send JSON and no `Origin`. Do not set `WriteTimeout`: a search waits for the embedder.

## What a model reads

- **`INSTRUCTIONS` and `tools/list` have a size budget** (3,900 and 9,500 characters, held by the regression suite), because Claude Code cuts MCP instructions at 4,096. State a rule once, the most important first. A description holds what the model needs to fill in that field and no more.
- An agent reads the tool list and not `SKILL.md`. A rule that is only in `SKILL.md` does not reach it. Keep the two in agreement; `SKILL.md` has the full naming and writing rules.
- The proxy renders results (`slimWrite`, `slimMemories`, `slimSearch`, `treeOutline`), because each later turn reads them again. Writes and search hits carry a 40-word preview and no content. A subtree read above `READ_BUDGET` answers with previews. The REST shapes do not change: the CLI, the browser and the hooks read them.
- Text from the store is untrusted. The recall hook prints it through `escapeMarkup` and `safeInline`, so a note cannot end its block. The CLI and the browser print it through `sanitizeTerm` or `oneLine`.

## Write rules (`client/src/rules.ts`)

The proxy refuses a keypath that is the bare name of an area, a keypath or root that is not snake_case, and a text with the shape of a credential. The error never repeats the text. For a heading split the daemon refuses an area (`deny_keypaths`), because only it knows where a heading goes. A write result can carry a `hint` for a memory that a search will not find. The `memstate` CLI and the compact hook do not apply these rules: the CLI is the way for a person to store what the proxy refuses. `memstate-mcp audit` applies them to the memories that the store holds already, for the `memstate-rectify` skill.

## Projects and the shared scope

- The default project is the slug of the git repository name, and a linked worktree gets the name of its main repository. The rule is in Go (`deriveProject`) and in the proxy (`deriveProjectId`), and the two must agree. So must `hostSlug` and `HOST_SLUG`.
- **A write through MCP creates a project only for the git repository of the session, or with `new_project=true`** (`checkWriteTarget`). A near-duplicate name is refused with the flag too. The home directory and system directories have no default project; a desktop app can start the proxy in `C:\WINDOWS\system32`.
- `project_name` pins a session, one time (`pinSession`). The pin file `recall/pins/<pid>` tells the recall hook. `strict_scope=false` lifts only the `new_project` rule, only for the session, and has no setting on purpose.
- `_shared` is the one reserved project: facts that hold in every repository. `checkReservedWrite` allows only `preferences`, `profile`, `practices`, `lessons`, `host.<slug>.env` and `host.<slug>.tools`. The proxy offers it as `scope="shared"`, never as a project id. `legacyProject` maps the old name `_user`.
- After `memstate join SRC DST` the id SRC is an alias of DST (`ProjectAlias`, table `joined`) until a write to the store file revives SRC. `requestProject` maps each request except `/projects/delete`. `GET /projects` lists the alias with `joined_into`, so no client needs the rule.

## Hooks

- `memstated recall` (UserPromptSubmit) always exits 0. It prints at most three hits that the session has not seen: hits by meaning first, word matches only when there is none. On the first prompt it prints the `<memstate-scope>` block. It needs a shared daemon of the same build and prints one notice when the builds differ.
- `memstated compact-hook`: PreCompact prints the summary instructions (below 10,000 characters, or Claude Code cuts them) and always exits 0, because exit 2 stops the compact. PostCompact files each `###` section as one memory and the rest at `task.compact.<date>`. It never writes `task.summary.<date>` or an area keypath.
- A new hook script goes into `HOOK_EVENTS` of `scripts/configure-claude-hook.py`, `make install-skill`, both install scripts, the release bundle and the CI `install-scripts` job.
- `memstate save --git-hook` and `load --git-hook` are stubs (`retiredVerb`). Old clones call them from their git config, and git refuses each commit when they fail. They must exit 0.

## The `memstate` CLI

The same binary as the daemon; `main` looks at the name it was started with, and `memstated <verb>` works too, so a new verb goes into the list in `main` and into `cmdCLI`. Reads open SQLite directly. `set`, `edit` and `rm` go through the daemon, so embeddings and the shared allowlist apply.

**Human actions stay out of HTTP and MCP:** export, import, join, purge, `embed status|rebuild|prune` and the browser. Do not add a route or a tool for them.

- Import is a merge by time: a new keypath brings its history, and an existing one changes only for a newer version, which keeps the time of the file.
- Join is one transaction and asks for each conflict. A deletion in SRC does not cross into DST.
- In the browser, `tui.go` touches the store, `tui_model.go` only changes state, `tui_view.go` only renders. A new write key checks for the daemon before a form opens.

There is no sync between machines, with a timer or through git. Both were built and removed. Machines share one daemon, or use export and import. `memstate-mcp snapshot` writes a file for people to read, and nothing reads it back.

## Releases

- `healthVersion` in `server/main.go` is the version. CI refuses a tag that does not match, builds with `make release`, and publishes the assets.
- Asset names must agree in `releaseAssetName()`, the `release` target and both install scripts. `SHA256SUMS` is the last file that the target writes, and each download is checked against it.
- The install scripts on `main` can install a release that is older than they are. A new file in the bundle is optional for them.
- `memstated upgrade` replaces the daemon, and the proxy too in an install by script. It starts the daemon again with the arguments of the old one and prints each setting that changed. It never writes into a source checkout.
- Never install the proxy by its npm name: `@memstate/mcp` on npm is the upstream project.
- Keep the `toolchain` line of `server/go.mod` at the newest Go patch release. CI runs `govulncheck`.
