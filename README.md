# memstate

A memory server for AI agents. It stores facts, notes, and decisions
in a versioned, hierarchical SQLite database. Your agent reads the
database before a task and writes to it after the task.

The server speaks MCP to Claude Code, Cursor, or any MCP-capable
client. The backing store is one SQLite file on your machine. No API
keys. No hosted service. No daemon to manage. The first agent starts
the daemon, and all later agents on the same machine use it.

## Install

### Install script

You need Node 18 or later. The script checks for it before it downloads
anything.

macOS or Linux (amd64 or arm64):

```bash
curl -fsSL https://raw.githubusercontent.com/map588/memstate/main/install.sh | bash
```

Windows 10 1803 or later on amd64, or Windows 11 on arm64 (it runs the
amd64 build), in PowerShell:

```powershell
irm https://raw.githubusercontent.com/map588/memstate/main/install.ps1 | iex
```

The script does these steps:

1. It downloads the newest [release](https://github.com/map588/memstate/releases):
   the `memstated` daemon for your platform and `memstate-mcp.tar.gz`,
   which holds the MCP proxy and its Node packages.
2. It installs both. Then it starts the proxy once with a scratch
   database, to make sure that the proxy finds the daemon.
3. In a terminal, it runs `memstate-mcp setup`. Setup finds Claude Code,
   Claude Desktop, Cursor and Windsurf, asks for the embedding model, and
   asks before it changes a config.
4. It asks whether to install the Claude Code skill and hooks (see
   below).

Where the files go:

| | macOS, Linux | Windows |
|---|---|---|
| Programs | `~/.local/share/memstate/` (`$XDG_DATA_HOME/memstate` when set) | `%LOCALAPPDATA%\Programs\memstate\` |
| Commands | links in `~/.local/bin`: `memstated`, `memstate`, `memstate-mcp` | the `server\` directory of the programs, added to your user PATH |

The proxy finds the daemon next to it, in `server/`, so the MCP config
does not depend on PATH. Your memories stay in `~/.memstate/`.

Set these environment variables to change what the script does:

- `MEMSTATE_VERSION=v0.8.0` installs that release, not the newest one.
- `MEMSTATE_INSTALL_DIR` changes the directory for the links (macOS, Linux).
- `MEMSTATE_SETUP=0` or `1` skips or runs `memstate-mcp setup` with no prompt.
- `MEMSTATE_INSTALL_SKILL=0` or `1` skips or installs the skill with no prompt.

For example:

```bash
curl -fsSL https://raw.githubusercontent.com/map588/memstate/main/install.sh | MEMSTATE_INSTALL_SKILL=1 bash
```

```powershell
$env:MEMSTATE_INSTALL_SKILL = '1'; irm https://raw.githubusercontent.com/map588/memstate/main/install.ps1 | iex
```

To update, run `memstated upgrade` or run the script again. Both
replace the daemon and the proxy. `memstated upgrade` checks the two
apart: it also replaces a proxy that an older upgrade left behind. A
running MCP session keeps its old proxy until it restarts. The skills
and hooks in `~/.claude` are copies, so only the script with
`MEMSTATE_INSTALL_SKILL=1` refreshes them. With `make install` the
proxy is an npm link to the checkout, and `memstated upgrade` replaces
only the daemon.

Each release has a `SHA256SUMS` file. The install scripts and
`memstated upgrade` check every download against it before they run or
unpack the download, and stop when a checksum is different. The file
comes from the same release, so the check finds a damaged or replaced
download. It does not replace trust in the release itself.

To uninstall on macOS or Linux:

```bash
python3 ~/.local/share/memstate/configure-claude-hook.py uninstall   # removes the hooks from settings.json
rm -rf ~/.local/share/memstate ~/.claude/skills/memstate ~/.claude/skills/memstate-rectify ~/.claude/hooks/memstate-*.sh
rm -f ~/.local/bin/memstated ~/.local/bin/memstate ~/.local/bin/memstate-mcp
claude mcp remove memstate --scope user
```

To uninstall on Windows:

```powershell
python "$env:LOCALAPPDATA\Programs\memstate\configure-claude-hook.py" uninstall
Remove-Item -Recurse -Force "$env:LOCALAPPDATA\Programs\memstate", "$HOME\.claude\skills\memstate", "$HOME\.claude\skills\memstate-rectify", "$HOME\.claude\hooks\memstate-*.sh"
claude mcp remove memstate --scope user
```

Then remove `%LOCALAPPDATA%\Programs\memstate\server` from your user PATH.
Remove the `memstate` entry from the config of each other MCP client.

### Build from source

You need Go 1.27+ and Node 18+.

```bash
git clone git@github.com:map588/memstate.git
cd memstate
make install
```

This puts two programs on your PATH:

- `memstated`: the Go daemon. It installs to `$(go env GOPATH)/bin`, or to `$GOBIN` when set.
- `memstate-mcp`: the MCP stdio proxy, linked from `client/` with `npm link`.

`make uninstall` removes both. `make build` compiles in place and does
not touch PATH. `make test` runs the Go tests, the end-to-end smoke
test, and the MCP regression suite (`client/test/regression.mjs`). The
regression suite calls each tool through the real proxy and daemon
against a temporary database.

On Windows the same `make` targets run from cmd.exe or PowerShell with
GNU make (for example `choco install make`), Go, Node and Python on PATH.
You do not need bash or coreutils. The build produces `memstated.exe`,
and `make install` copies it to GOBIN as `memstated.exe` and
`memstate.exe` instead of a symlink. Git Bash and WSL work too. The hook
scripts that `make install-skill` copies are bash scripts and need Git
Bash to run.

### Embeddings (optional)

Search by meaning needs a local embedding server. Two kinds work:

- [Ollama](https://ollama.com), the default, at `http://127.0.0.1:11434`.
- A server with an OpenAI-compatible embeddings API, for example the
  llama.cpp server, LM Studio or vLLM. Its base URL ends in `/v1`.

Pick the server and the model once. The settings file keeps them through
each later install, upgrade and restart:

```bash
# Ollama
ollama pull qwen3-embedding:4b
memstated config set MEMSTATE_EMBED_MODEL qwen3-embedding:4b

# llama.cpp server
llama-server -m Qwen3-Embedding-4B-Q8_0.gguf --embeddings --pooling last --alias qwen3-embedding-4b --port 8081
memstated config set MEMSTATE_EMBEDDING_URL http://127.0.0.1:8081/v1
memstated config set MEMSTATE_EMBED_MODEL qwen3-embedding-4b

memstated restart     # a running daemon applies the change
memstated config      # shows what is in effect, and whether the daemon matches
```

The model name must be the one that the server answers to. For llama.cpp
that is the `--alias`. `memstate-mcp setup --embedding-url URL` lists the
models of the server and writes the same keys.

Without an embedding server, writes work and search matches words only.
`MEMSTATE_OLLAMA_URL` and `--ollama-url` are old names that still work and
print a notice.

### Claude Code skills and hooks (optional)

The install script asks whether to install them. From a clone, use
`make install-skill` and `make uninstall-skill`. You can run the install
again at any time: it replaces its own entries in `settings.json`.

| Part | What it does |
|---|---|
| `memstate` skill | The conventions for names and for how to write a memory so that a search finds it. |
| `/memstate-rectify` skill | Brings the memories of one project into that form. It uses `memstate-mcp audit`. |
| Recall hook (each prompt) | Searches the project with the text of the prompt and adds up to three memories that the session has not seen. `MEMSTATE_NO_RECALL=1` turns it off. |
| Persist reminder (each prompt) | Points the agent to `memstate_remember` after three or more file edits. Needs `jq`. |
| Compact hook (`/compact`, auto-compact) | Asks for a summary with one section for each decision, gotcha, todo, question and note, and stores each section as one memory. The rest goes to `task.compact.<YYYY_MM_DD>`. |

The recall hook prints the memories that match the prompt by meaning.
Only when there is none does it print word matches, and those are
shorter. It needs the shared daemon, so a private one
(`MEMSTATE_CHILD=1`) is not visible to it. When the daemon runs another
build than the hook, the hook asks one time for a restart.

The compact hook starts the daemon when none runs. It stores nothing from
the home directory or for a subagent, and it does not create a project
outside a git repository. When it cannot store a part of the summary,
Claude Code shows you the reason. The summary is the text of the model:
the instructions tell it to leave out secrets and denied tool calls, and
the hook does not check that.

Python 3 registers the hooks in `settings.json`. The hooks are bash
scripts. On Windows, Claude Code runs them with Git Bash, so the install
script adds them only when it finds Git Bash.

## Connect memstate to your agent

The install script runs `memstate-mcp setup`, which writes the config
for you (with `node` and the full path of the proxy). To do it by hand:

**Claude Code** (one command):

```bash
claude mcp add --scope user -- memstate memstate-mcp
```

**Other clients that read an MCP JSON config** (Cursor, Windsurf,
Claude Desktop, and more):

```json
{
  "mcpServers": {
    "memstate": {
      "command": "memstate-mcp"
    }
  }
}
```

Restart the agent. The first proxy starts the shared storage daemon on
`127.0.0.1:8765`. Later proxies attach to it. The daemon continues
to run after the agent exits (see "One daemon for all agents").

### Verify

```bash
memstate-mcp --test
```

From a clone without `make install`, use `make build`, and put `node` with
the full path of `client/dist/index.js` in the MCP config.

Expected result: the proxy attaches to the shared daemon or starts one.
It prints the daemon address, the daemon mode (`shared`, `attach` or
`child`), and the seven tool names. Then it exits.

## The seven tools

Every tool is scoped by `project_id`. The proxy derives the default id
from the git repository name (the directory basename outside a
repository), slugged to snake_case. Omit `project_id` in tool calls.
Pass it only to reach a different project. Keypaths use dot notation.

| Tool | Purpose |
|---|---|
| `memstate_set` | Write a short value at a keypath (`config.port = "8080"`). `host=true` adds the topic `host_<host_slug>` for a fact that holds only on this machine. |
| `memstate_remember` | Write a markdown summary. An explicit keypath stores all content there. Without a keypath, each `## heading` becomes its own versioned memory, nested by `###` depth. |
| `memstate_get` | Read a keypath, browse a subtree, or return the full project tree. |
| `memstate_search` | Search current memories by words and meaning. Filters: `category`, `topics`, `keypath_prefix`. See [Search](#search). |
| `memstate_history` | Return every version of a keypath, newest first, with tombstones. |
| `memstate_delete` | Add a tombstone to a keypath. History is kept. |
| `memstate_delete_project` | Soft-delete a project. |

The loop for an agent:

- At the start of a task, call `memstate_get()`. It returns the keypath
  names of the project, and the shared scope under `shared`. Use
  `memstate_search(query=...)` when you do not know the keypath.
- At the end, call `memstate_remember` with the decisions, the reasons,
  the unfinished work and the traps. One heading is one fact.
- Never save a denied prompt. A denied prompt is a tool call that the
  user or a permission check denied.

`memstate-mcp init` writes rule files with this loop for several agents
(`CLAUDE.md`, `AGENTS.md`, `.cursor/rules/`, and more).

### What a write returns

A write returns `action` (`created`, `superseded` or `unchanged`), the
keypath and the version, and never the content. `prior` is a 40-word
preview of the version that the write replaced, so the agent sees a
conflict. `hint` gives advice when a search will not find the memory well,
for example because it holds a list of facts.

`memstate_remember` without a keypath splits the text by headings:

- `## Auth` lands at `auth`, and `### Login` below it at `auth.login`.
  `root="notes"` nests all sections below a prefix.
- Usual names collapse: `## TODOs` is `todo`, `## Open Questions` is
  `questions`, `## Files to touch` is `files`.
- Text before the first heading lands at `preamble`.

The proxy refuses three writes: a keypath that is the bare name of an
area such as `decisions`, a keypath that is not lowercase snake_case, and
a text with the shape of a credential. The `memstate` command does not
refuse them, so you can store what an agent cannot.
`memstate-mcp audit` lists the memories of a project that break these
rules, and it writes nothing.

### Projects

The default project is the git repository you are in. A write creates a
project only for that repository, or when the call carries
`new_project=true`. A name that resembles an existing project is always
refused. The home directory and system directories have no default project
for writes, because a desktop app can start the proxy there.

When a prompt is about another subject than the directory, the agent pins
the session to another project with `project_name`, one time. The recall
hook shows which projects match the first prompt.

### Shared scope

`scope="shared"` holds facts that are true in every repository. The daemon
accepts only these keypaths there, so a decision about one project cannot
leak into it: `preferences.*`, `profile.*`, `practices.*`, `lessons.*`,
`host.<host_slug>.env.*` and `host.<host_slug>.tools.*`.

## Search

| `mode` | What it does |
|---|---|
| `hybrid` (default) | Merges a match of any word with a match by meaning (reciprocal rank fusion). Each hit carries `score` and `sources`. |
| `fts` | SQLite FTS5. Each word must match. |
| `semantic` | Cosine similarity of the query and the current content. Drops hits below `threshold`. |

A hybrid search never fails because the embedding server is down: it
returns the word matches, and `degraded` names the reason. The
`semantic` mode returns an error then.

The daemon embeds new content in the background after a write, and it
fills in missing vectors at each start. It sends at most two content calls
and four query calls at the same time, so many agents cannot overload one
local model server. It halves a text that the server rejects as too long.

### Embedding models

Vectors are stored by model name, so a switch of the model keeps the old
set. The daemon fills in the new set at its next start.

```bash
memstated embed status [--watch] [--probe]           # coverage, sizes, fit of the threshold
memstated embed rebuild --model qwen3-embedding:4b   # drop and compute one set again
memstated embed prune --keep qwen3-embedding:4b      # delete the sets of all other models
```

`embed status` shows how similar the memories are to one another and which
share of the pairs passes `MEMSTATE_SEMANTIC_THRESHOLD`. For a new model,
raise the threshold until few pairs pass but most nearest neighbors still
do.

A store holds one vector size per model name. When a server returns
another size for the name, the daemon refuses the vector and names the
repair: `memstated embed rebuild --model NAME`.

### Reranker (optional)

A reranker is a second model that reads the query and one memory together
and gives a score. It finds the memory that answers the query among
memories that only share words with it. Without one, a search costs
nothing more and `memstated config` shows the reranker as off.

Serve it from a server that answers `POST /v1/rerank`: the llama.cpp
server or vLLM. Ollama has no rerank API. `bge-reranker-v2-m3` (a 440 MB
file) is a good first choice and works with each embedding model:

```bash
llama-server -m bge-reranker-v2-m3-Q4_K_M.gguf --reranking \
  --alias bge-reranker-v2-m3 --host 127.0.0.1 --port 8082 -ngl 99 -c 8192

memstated config set MEMSTATE_RERANK_MODEL bge-reranker-v2-m3
memstated config set MEMSTATE_RERANK_URL http://127.0.0.1:8082/v1   # not needed when the embedding server is the same
memstated restart
memstate search --json "words of a question" | grep reranker        # must name the model
```

A hybrid search then sends its first 10 hits to the server, with at most
1200 bytes of each, and orders them by `rerank_score`. When the server
fails or is too slow, the search keeps the fused order and
`rerank_degraded` gives the reason. `rerank=false` skips the reranker for
one search, and the recall hook always skips it. Use the order of the
hits, not the score: its scale comes from the model.

Measured on 2026-11-19 on an Apple M4 Max with the llama.cpp server and
`qwen3-embedding-4b` as the embedder, for 8 questions on one project:

| Reranker | Time for 10 hits |
|---|---|
| `bge-reranker-v2-m3` (Q4_K_M, 0.6 B) | 0.3 to 0.5 seconds |
| Qwen3-Reranker-4B (Q4_K_M) | 2.6 to 3.9 seconds |

The two put the same memory first for 7 of the 8 questions.

For llama.cpp, a Qwen3-Reranker GGUF must come from
`convert_hf_to_gguf.py` of llama.cpp. A file from another tool gives
scores without meaning. One llama.cpp server can serve the two models in
router mode (`--models-preset`). The section names must then equal
`MEMSTATE_EMBED_MODEL` and `MEMSTATE_RERANK_MODEL`, with no colon in them.

## How storage works

Data is a versioned tree of keypaths, one tree per project:

```
project_id = "my_app"
├── auth.provider            v1: "JWT"   v2: "SuperTokens"   v3: tombstone
├── db.engine                v1: "Postgres 16"
└── task.summary.2026_04_21  v1: "## Refactor auth middleware …"
```

Each write appends a version, and `memstate_history` returns all of them.
A delete appends a tombstone: the memory leaves reads and search, and its
history stays. A deleted project comes back with the next write to it.
Only a purge in `memstate ui` erases content.

## Configuration

Every setting is a `MEMSTATE_*` name. It can come from three places, and
the first one that sets it wins:

1. a flag on the `memstated` command line (`--embed-model`, `--embedding-url`, `--embed-timeout`, `--idle-timeout`, `--addr`),
2. the environment of the process,
3. the settings file `~/.memstate/config.env`, `KEY=VALUE` lines:

```bash
# ~/.memstate/config.env
MEMSTATE_EMBEDDING_URL=http://127.0.0.1:8081/v1
MEMSTATE_EMBED_MODEL=qwen3-embedding-4b
MEMSTATE_SEMANTIC_THRESHOLD=0.6
```

The daemon, the MCP proxy, the `memstate` CLI and the recall hook all
read the file at startup, so there is one place to edit. `memstated config`
shows each setting, its value, where it came from, and whether the
running daemon matches:

```
config file   /home/me/.memstate/config.env   (3 settings)
precedence    daemon flag > environment > config.env > default

SETTING                      VALUE                                    SOURCE
MEMSTATE_EMBEDDING_URL       http://127.0.0.1:8081/v1                 config.env
MEMSTATE_EMBED_MODEL         qwen3-embedding-4b                       config.env
MEMSTATE_EMBED_TIMEOUT       1m0s                                     default
MEMSTATE_SEMANTIC_THRESHOLD  0.6                                      config.env
...
running daemon  127.0.0.1:8765   pid 4242   started as: memstated --addr 127.0.0.1:8765
  embedding_url        http://127.0.0.1:8081/v1                 ok
  embed_model          nomic-embed-text                         DIFFERS: config gives qwen3-embedding-4b
  -> `memstated restart` starts a daemon from the config above; flags it was started with still win
```

`memstated config set KEY VALUE` and `memstated config unset KEY` edit
the file; `memstated restart` applies it to a running daemon. A restart
or upgrade replays the flags the old daemon was started with and reads
the environment and file afresh, then prints every embedding or idle
setting that changed. `MEMSTATE_CONFIG` names another file, and
`MEMSTATE_CONFIG=off` ignores it (the tests do this).

## Where your data lives

| Thing | Path |
|---|---|
| Settings file | `~/.memstate/config.env` (override with `MEMSTATE_CONFIG`; see [Configuration](#configuration)) |
| SQLite DB | `~/.memstate/memstate.db` (override with `MEMSTATE_DB`, and `~/` is expanded) |
| Daemon log | `memstated.log` next to the DB (default `~/.memstate/memstated.log`) |
| Shared daemon address | `~/.memstate/daemon.addr`, next to the DB. A `--addr` daemon writes it at startup and removes it at shutdown. |
| Embedding URL | `http://127.0.0.1:11434` (override with `MEMSTATE_EMBEDDING_URL` or `--embedding-url`). A URL that ends in `/v1` selects an OpenAI-compatible API. |
| Embed model | `nomic-embed-text` (override with `MEMSTATE_EMBED_MODEL` or `--embed-model`) |
| Embed timeout | `60s` per embedding call (override with `MEMSTATE_EMBED_TIMEOUT` or `--embed-timeout`). Must cover a cold model load: a 4B model needs about 20s on first use. |
| Semantic threshold | `0.5` (override with `MEMSTATE_SEMANTIC_THRESHOLD` or per request) |
| Rerank model | none (set `MEMSTATE_RERANK_MODEL` or `--rerank-model`); see [reranker](#reranker-optional) |
| Rerank URL | the embedding URL (override with `MEMSTATE_RERANK_URL` or `--rerank-url`). It must end in `/v1`. |
| Rerank timeout | `15s` per rerank call (override with `MEMSTATE_RERANK_TIMEOUT` or `--rerank-timeout`) |
| Network | The daemon binds `127.0.0.1` unless `--addr` or `MEMSTATE_ADDR` names another address; see [Who can reach the daemon](#who-can-reach-the-daemon). Embedding calls, when enabled, go to the configured embedding URL, which is usually also loopback. |

For a per-project database, set `MEMSTATE_DB` in the MCP config's
`env:` block:

```json
{
  "memstate": {
    "command": "memstate-mcp",
    "env": { "MEMSTATE_DB": "/abs/path/to/my_project.db" }
  }
}
```

## One daemon for all agents

The first proxy starts one shared daemon on `127.0.0.1:8765`, and the
daemon writes its address to `~/.memstate/daemon.addr`. Each later proxy,
the hooks and the `memstate` command find it through that file. It
outlives the clients. With `MEMSTATE_IDLE_TIMEOUT=30m` it exits when
nothing has used it for that time, and the next tool call starts it again.

- `MEMSTATE_ADDR=HOST:PORT` names the daemon to use, on another port or
  another machine. The proxy starts one there when nothing answers and the
  address is on this machine.
- `MEMSTATE_CHILD=1` gives the proxy a private daemon that ends with it. A
  custom `MEMSTATE_DB` with no daemon gets one too, and so does a machine
  where another program holds port 8765.

```bash
memstated --addr 127.0.0.1:8765 --idle-timeout 30m   # run in the foreground
memstated status                                     # version, settings, pid
memstated restart                                    # stop, then start detached
memstated stop
```

`restart` and `upgrade` stop a daemon only when it runs on this machine.

## Who can reach the daemon

The daemon has no login. Every program that can connect to its address
can read, write and stop it. On the default address that is every program
on the machine. If you start it on a network address with `--addr`, that
is every machine that can reach the address, so use only an address on a
private network such as a VPN.

A web page can make a browser on the same machine send requests. The
daemon refuses what only a browser sends: a request with an `Origin`
header or a cross-site `Sec-Fetch-Site` header, a `Host` that is a DNS
name with a dot (unless `--addr` names it), and a body that is not
`application/json`. It also refuses a body larger than 4 MiB, and a name
with characters other than letters, digits, `_` and `-`.

The recall hook prints stored text into the session. It writes `<` as
`&lt;` there, so a note cannot end the block that holds it.

## Browse and edit from the shell (`memstate`)

`make install` links `memstate` to the daemon binary. It reads the SQLite
file directly and sends writes through the shared daemon, so versioning,
embeddings and the user-scope rules apply exactly as they do for an agent.
The project defaults to the repository you are in.

```bash
memstate tree                          # keypath tree for this repo, plus the shared scope
memstate get decisions                 # content under one keypath
memstate get todo --raw | less         # content only
memstate history config.port           # every version, newest first
memstate search "why sqlite" --limit 5 # hybrid search via the daemon
memstate set config.port 8080 --category config
memstate edit notes.setup              # $EDITOR on the current content
memstate rm branches.old --recursive   # asks y/N; --yes to skip
memstate tree --shared                 # preferences, profile, practices, lessons, this host's env and tools
memstate tree --json | jq .shared       # raw shapes for scripts
memstate projects                      # every live project
memstate join old_name real_name       # move a project's memories into another, then delete it
memstate ui                            # terminal browser, see below
```

`--project ID` reaches another project, `--shared` the reserved shared scope,
`--all` (search) the whole store. Flags may follow positionals. Without a
shared daemon, reads still work and `search` falls back to FTS. `set`,
`edit` and `rm` need the daemon and tell you how to start one.

`memstate join SRC DST` is for one project that got two names, for example
from a directory that was renamed. It moves the memories of SRC into DST
and deletes SRC. When both hold a keypath in different states, it shows
the two and asks, or `--newest` takes the newer one. It shows the plan and
asks before it writes, and all writes are one transaction. After that, SRC
is a second name for DST on this machine, so a session in the old
directory reaches DST. There is no undo: run `memstated export --all`
first. An import that brings memories of SRC back makes SRC a project of
its own again.

### Terminal browser (`memstate ui`)

Screen 1 shows the projects, the keypath tree and the content. Screen 2
shows the raw SQLite tables, with each version and each tombstone.

| Key | Action |
|---|---|
| `1` `2` | browser screen, raw tables screen |
| `h` `l` `←` `→` | the pane to the left, to the right; on the raw tables screen, the columns to the left, to the right |
| `tab` `shift+tab` | next pane, previous pane |
| `j` `k` `g` `G` `pgup` `pgdn` | move |
| `/` | filter the projects or the keypaths by name (`esc` clears it) |
| `s` `S` | search the content of this project, of each project; `enter` opens a match |
| `enter` `space` | fold or open a branch |
| `v` | versions of the keypath |
| `n` | new memory: keypath, category, topics, then `$EDITOR` |
| `e` | edit the content in `$VISUAL` or `$EDITOR`; category and topics stay |
| `m` | change category and topics |
| `d` | delete the keypath, or each keypath below a branch (you confirm with `y`) |
| `D` | soft-delete the project (you type its id to confirm) |
| `X` | purge: erase the keypath, or each keypath below a branch (you type `purge`) |
| `r` | read the store again |
| `?` `q` | keys, quit |

Writes go through the shared daemon, as with `set`, `edit` and `rm`.
Without a daemon, or with `--db PATH` and no `--addr`, the browser is
read-only.

**Purge (`X`)** is for a note that must not be in the store at all. It
erases the content, each version, the search row and the vectors, and it
has no undo. For a keypath that is deleted already, use `X` on one of its
rows in the raw `memories` table. A purge is local: an import does not
bring the purged versions back, but another machine keeps its copy until
you purge there too.

Tab completion for zsh completes verbs, flags, project ids, config keys and
keypaths (one dotted segment at a time, in the project that `--project` or
`--shared` selects). Save the script in a directory on `$fpath` and open a
new shell:

```bash
memstate completions zsh > "${fpath[1]}/_memstate"
```

## Memories in git: a snapshot

```bash
memstate-mcp snapshot                        # MEMSTATE.md at the top of the repository
memstate-mcp snapshot notes.md --project ID  # another file, another project
```

The command writes the current memories of a project to one Markdown file,
sorted by keypath, so that git can show and diff them. It is one way:
nothing reads the file back. An unchanged store gives the same bytes. The
command does not stage or commit.

**The file is plain text. Everyone who can read the repository can read
it.** The command refuses a memory with the shape of a credential, but it
cannot find every secret. It does not take the shared scope, and it does
not replace a file that is not a snapshot.

## Several machines

Use one daemon for all of them (`MEMSTATE_ADDR`, on a private network), or
copy the memories by hand:

```bash
memstated export --all            # full history, to ~/.memstate/exports/
memstated import FILE             # on the other machine
```

An import merges by time. A keypath that the store does not hold arrives
with its history. For a keypath that both hold, the newer version wins.
`--force` takes the version of the file.

Releases v0.13 to v0.15 could also sync through git, in a directory
`.memstate/`. That is removed. A clone that still has its git hooks prints
the commands that remove them, and its commits continue to work.

## How the pieces fit

```
Claude Code ──stdio──> client/dist/index.js ──HTTP loopback──> server/memstated ──> SQLite
               (MCP)        (thin TS proxy)                       (Go daemon)
```

The agent starts the proxy from its MCP config, and the proxy attaches to
the daemon or starts it. The storage logic is in the daemon. `CLAUDE.md`
holds the rules for a change to the code.

## License

MIT. The project derives from
[memstate-ai/memstate-mcp](https://github.com/memstate-ai/memstate-mcp).
The storage engine, the lifecycle model, and the wire shape are all
new.
