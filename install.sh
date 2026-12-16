#!/usr/bin/env bash
# install.sh installs memstate: the memstated daemon and the memstate-mcp
# MCP server. It can also connect the server to your MCP clients and
# install the Claude Code skill and hooks.
#
# Usage:
#   curl -fsSL https://raw.githubusercontent.com/map588/memstate/main/install.sh | bash
#
# Requirements: curl, tar and Node 18 or later. The Claude Code skill also
# needs Python 3.
#
# The script checks each download against the SHA256SUMS asset of the same
# release before it runs or unpacks the download.
#
# Environment:
#   MEMSTATE_VERSION        release tag to install, for example v0.7.8 (default: latest)
#   MEMSTATE_INSTALL_DIR    directory for the commands (default: ~/.local/bin)
#   MEMSTATE_SETUP          1 runs `memstate-mcp setup`, 0 skips it
#                           (default: run it when a terminal is present)
#   MEMSTATE_INSTALL_SKILL  1 installs the Claude Code skill and hooks, 0 skips
#                           them (default: ask when a terminal is present)
#   MEMSTATE_MEMDIR         on uses memory directories (.memstate/ in git
#                           repositories, shared through git), off does not.
#                           The script writes the value to config.env. Default:
#                           the value in config.env, else ask when a terminal is
#                           present, else off. When off, the script does not
#                           install the memstate-merge skill and skips the git
#                           ignore step.
#   MEMSTATE_GIT_IGNORE     1 adds .memstate/ to the global ignore file of git,
#                           0 skips it (default: ask when a terminal is present)
#   MEMSTATE_DOWNLOAD_URL   directory (http:// or file://) that holds the
#                           release assets; for tests of a local `make release`
#
# The programs go to ${XDG_DATA_HOME:-~/.local/share}/memstate, in the same
# layout as the repository, so the MCP proxy finds the daemon next to it:
#   server/memstated        the daemon
#   client/                 the MCP proxy and its node_modules
#   skill/ skill-rectify/ skill-merge/ hooks/ configure-claude-hook.py   the Claude Code skills and hooks
# MEMSTATE_INSTALL_DIR gets three links: memstated, memstate (the human CLI)
# and memstate-mcp. Run the script again to update both parts.
set -euo pipefail

REPO="map588/memstate"
BUNDLE="memstate-mcp.tar.gz"
# The release asset that lists the SHA-256 of every other asset.
SUMS="SHA256SUMS"
# The last release that has no SHA256SUMS. A release after it must have the
# file, or the script stops.
LAST_WITHOUT_SUMS="0.9.1"
VERSION="${MEMSTATE_VERSION:-latest}"
INSTALL_DIR="${MEMSTATE_INSTALL_DIR:-$HOME/.local/bin}"
ROOT="${XDG_DATA_HOME:-$HOME/.local/share}/memstate"
CLAUDE_HOME="$HOME/.claude"
tmp=""

log() { printf 'install.sh: %s\n' "$*" >&2; }
die() { log "error: $*"; exit 1; }

# has_tty reports whether the user can answer a prompt. Under `curl | bash`
# the script itself is stdin, so prompts read /dev/tty. In CI /dev/tty
# exists but does not open.
has_tty() { (exec </dev/tty) 2>/dev/null; }

# check01 stops the script when the variable named $1 is set to a value
# other than 0 or 1.
check01() {
  case "${!1:-}" in
    ""|0|1) ;;
    *) die "$1 must be 0 or 1, not '${!1}'" ;;
  esac
}

# check_on_off stops the script when the variable named $1 is set to a
# value other than on or off.
check_on_off() {
  case "${!1:-}" in
    ""|on|off) ;;
    *) die "$1 must be on or off, not '${!1}'" ;;
  esac
}

# ask QUESTION DEFAULT reads y or n from the terminal. DEFAULT is y or n.
ask() {
  local hint="[y/N]" ans=""
  [ "$2" = y ] && hint="[Y/n]"
  printf '%s %s ' "$1" "$hint" >/dev/tty
  read -r ans </dev/tty || ans=""
  case "$ans" in
    [Yy]*) return 0 ;;
    [Nn]*) return 1 ;;
    *) [ "$2" = y ] ;;
  esac
}

# fetch URL FILE downloads URL to FILE.
fetch() {
  log "downloading $1"
  curl -fsSL --retry 3 -o "$2" "$1"
}

# sha256 FILE prints the SHA-256 of FILE as hex. Node is a requirement of
# this script, so no other hash program is necessary.
sha256() {
  node -e 'const c = require("crypto"), f = require("fs");
process.stdout.write(c.createHash("sha256").update(f.readFileSync(process.argv[1])).digest("hex"));' "$1" </dev/null
}

# verify FILE NAME LIST stops the script when the SHA-256 of FILE is not the
# one that LIST gives for NAME. LIST has "<hex>  <name>" lines.
verify() {
  local want got
  want="$(awk -v n="$2" '$2 == n || $2 == "*" n { print tolower($1); exit }' "$3")"
  [ -n "$want" ] || die "$SUMS has no entry for $2"
  got="$(sha256 "$1")" || die "cannot compute the SHA-256 of $2"
  [ "$got" = "$want" ] ||
    die "checksum mismatch for $2 (got $got, want $want). The download is damaged or was replaced."
}

# released_without_sums TAG is true when TAG is a release at or before
# LAST_WITHOUT_SUMS. Every other value is false, for example the text that
# stands for MEMSTATE_DOWNLOAD_URL.
released_without_sums() {
  node -e 'const parse = (s) => (/^v?(\d+)\.(\d+)\.(\d+)/.exec(s) || []).slice(1).map(Number);
const [tag, last] = process.argv.slice(1).map(parse);
if (tag.length !== 3) process.exit(1);
for (let i = 0; i < 3; i++) if (tag[i] !== last[i]) process.exit(tag[i] < last[i] ? 0 : 1);' "$1" "$LAST_WITHOUT_SUMS" </dev/null
}

install_skill() {
  if ! command -v python3 >/dev/null 2>&1; then
    log "warning: python3 not found. The skill scripts and the hook setup need it."
    log "skipped the Claude Code skill."
    return 0
  fi
  local skill_dir="$CLAUDE_HOME/skills/memstate" hooks_dir="$CLAUDE_HOME/hooks"
  # The pre-compact skill of an older release. The compact hook replaced
  # it, so the script only removes it.
  local precompact_dir="$CLAUDE_HOME/skills/memstate-precompact"
  mkdir -p "$CLAUDE_HOME/skills" "$hooks_dir"
  rm -rf "$skill_dir" "$precompact_dir"
  cp -R "$ROOT/skill" "$skill_dir"
  # The rectify skill came after v0.11.0, so an older release has none.
  local rectify_dir="$CLAUDE_HOME/skills/memstate-rectify"
  if [ -d "$ROOT/skill-rectify" ]; then
    rm -rf "$rectify_dir"
    cp -R "$ROOT/skill-rectify" "$rectify_dir"
  fi
  # The merge skill came after v0.13.2, so an older release has none. It
  # works on memory directories, so a machine with them off does not get it.
  local merge_dir="$CLAUDE_HOME/skills/memstate-merge"
  rm -rf "$merge_dir"
  if [ -d "$ROOT/skill-merge" ] && [ "$memdir" != off ]; then
    cp -R "$ROOT/skill-merge" "$merge_dir"
  fi
  local hook hook_paths=()
  # This script installs a release that can be older than the script: the
  # latest release until the next one is published, or MEMSTATE_VERSION. A
  # release from before a hook has no file for it (the compact hook came
  # with v0.11.0), and its configure-claude-hook.py does not know the name.
  # So the script installs the hooks that the release holds.
  for hook in memstate-persist-reminder.sh memstate-recall.sh memstate-compact.sh; do
    if [ ! -f "$ROOT/hooks/$hook" ]; then
      log "this release has no $hook. Skipped it."
      continue
    fi
    install -m 0755 "$ROOT/hooks/$hook" "$hooks_dir/$hook"
    hook_paths+=("$hooks_dir/$hook")
  done
  if [ "${#hook_paths[@]}" -eq 0 ]; then
    log "installed the skill in $skill_dir. This release has no hooks."
    return 0
  fi
  python3 "$ROOT/configure-claude-hook.py" install "${hook_paths[@]}" </dev/null
  log "installed the skill in $skill_dir"
  log "installed the hooks in $hooks_dir and added them to $CLAUDE_HOME/settings.json"
  log "the recall hook needs a shared daemon: set MEMSTATE_ADDR, or start 'memstated --addr 127.0.0.1:8765'"
}

# memdir is on, off, or "release" for a release from before the setting.
memdir=release

# choose_memdir BIN sets memdir. The value comes from MEMSTATE_MEMDIR (the
# script writes it to config.env), else from config.env, else from a
# question in a terminal (the script writes the answer). With none of these
# it is off, and config.env stays without a value, which means off.
choose_memdir() {
  local bin="$1" path
  path="$("$bin" config path </dev/null)"
  if [ -n "${MEMSTATE_MEMDIR:-}" ]; then
    memdir="$MEMSTATE_MEMDIR"
    "$bin" config set MEMSTATE_MEMDIR "$memdir" </dev/null >/dev/null
    log "memory directories are $memdir (MEMSTATE_MEMDIR in $path)"
    return 0
  fi
  if [ -f "$path" ] && grep -Eq '^[[:space:]]*(export[[:space:]]+)?MEMSTATE_MEMDIR[[:space:]]*=' "$path"; then
    memdir=off
    grep -Eq '^[[:space:]]*(export[[:space:]]+)?MEMSTATE_MEMDIR[[:space:]]*=[[:space:]]*["'"'"']?on["'"'"']?[[:space:]]*$' "$path" && memdir=on
    log "memory directories are $memdir (MEMSTATE_MEMDIR in $path)"
    return 0
  fi
  if has_tty && ask "Use memory directories? memstate init then keeps the memories of a git repository in .memstate/, and git shares them between your machines. With no, save and load stop in each repository that has a .memstate/ already." n; then
    memdir=on
  else
    memdir=off
  fi
  if has_tty; then
    "$bin" config set MEMSTATE_MEMDIR "$memdir" </dev/null >/dev/null
  fi
  log "memory directories are $memdir. To change it: memstated config set MEMSTATE_MEMDIR on (or off)"
}

# The script body is one function that runs on the last line. Bash then
# reads the whole script before it runs a command, so a download that
# stops part way runs nothing.
main() {
  check01 MEMSTATE_SETUP
  check01 MEMSTATE_INSTALL_SKILL
  check01 MEMSTATE_GIT_IGNORE
  check_on_off MEMSTATE_MEMDIR
  command -v curl >/dev/null 2>&1 || die "curl is required"
  command -v tar >/dev/null 2>&1 || die "tar is required"

  # Map uname output to the GOOS/GOARCH pair that `make release` builds.
  # Asset names match releaseAssetName() in server/upgrade.go.
  local os arch goos goarch asset
  os="$(uname -s)"
  arch="$(uname -m)"
  case "$os" in
    Linux)  goos=linux ;;
    Darwin) goos=darwin ;;
    MINGW*|MSYS*|CYGWIN*)
      die "on Windows, run this in PowerShell: irm https://raw.githubusercontent.com/$REPO/main/install.ps1 | iex" ;;
    *) die "unsupported OS: $os" ;;
  esac
  case "$arch" in
    x86_64|amd64)  goarch=amd64 ;;
    aarch64|arm64) goarch=arm64 ;;
    *) die "unsupported architecture: $arch" ;;
  esac
  asset="memstated-$goos-$goarch"

  # The MCP proxy is a Node program. Check for Node before any download.
  command -v node >/dev/null 2>&1 ||
    die "Node 18 or later is required for the MCP server. Install it from https://nodejs.org, then run this script again."
  node -e 'process.exit(Number(process.versions.node.split(".")[0]) >= 18 ? 0 : 1)' </dev/null ||
    die "Node 18 or later is required for the MCP server; found $(node --version </dev/null)"

  # Find the tag once, so both assets come from the same release.
  local base tag url
  if [ -n "${MEMSTATE_DOWNLOAD_URL:-}" ]; then
    base="${MEMSTATE_DOWNLOAD_URL%/}"
    tag="from $base"
  else
    case "$VERSION" in
      latest|v*) ;;
      *) VERSION="v$VERSION" ;;
    esac
    tag="$VERSION"
    if [ "$tag" = latest ]; then
      # GitHub redirects /releases/latest to /releases/tag/<tag>.
      url="$(curl -fsSLI -o /dev/null -w '%{url_effective}' "https://github.com/$REPO/releases/latest")" ||
        die "cannot reach https://github.com/$REPO/releases/latest"
      tag="${url##*/}"
      case "$tag" in
        v[0-9]*) ;;
        *) die "cannot find the latest release (GitHub sent $url)" ;;
      esac
    fi
    base="https://github.com/$REPO/releases/download/$tag"
  fi
  log "installing memstate $tag"

  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT

  fetch "$base/$asset" "$tmp/memstated" || die "download failed: $base/$asset"
  fetch "$base/$BUNDLE" "$tmp/$BUNDLE" ||
    die "download failed: $base/$BUNDLE (releases before v0.7.8 do not have it)"
  # Check both downloads before the script runs or unpacks them. The list
  # comes from the same release: it finds a damaged or replaced download.
  if fetch "$base/$SUMS" "$tmp/$SUMS"; then
    verify "$tmp/memstated" "$asset" "$tmp/$SUMS"
    verify "$tmp/$BUNDLE" "$BUNDLE" "$tmp/$SUMS"
    log "checksums match $SUMS"
  elif released_without_sums "$tag"; then
    log "warning: release $tag has no $SUMS. The downloads are not verified."
  else
    die "download failed: $base/$SUMS. A release after v$LAST_WITHOUT_SUMS has this file. Without it the downloads cannot be verified."
  fi
  chmod 0755 "$tmp/memstated"
  "$tmp/memstated" --help </dev/null >/dev/null 2>&1 || die "the downloaded memstated does not run"
  mkdir "$tmp/bundle"
  tar -xzf "$tmp/$BUNDLE" -C "$tmp/bundle" || die "cannot unpack $BUNDLE"
  [ -f "$tmp/bundle/client/dist/index.js" ] || die "$BUNDLE has no client/dist/index.js"

  mkdir -p "$ROOT/server" "$INSTALL_DIR"
  # mv replaces the file by rename, so a running daemon keeps its old inode.
  mv -f "$tmp/memstated" "$ROOT/server/memstated"
  local entry name
  for entry in "$tmp/bundle"/*; do
    name="${entry##*/}"
    rm -rf "${ROOT:?}/$name"
    mv "$entry" "$ROOT/$name"
  done
  # memstate-mcp links to index.js, so index.js must be executable.
  chmod 0755 "$ROOT/client/dist/index.js"
  # memstated dispatches on the name it runs as: as memstate it is the CLI.
  ln -sfn "$ROOT/server/memstated" "$INSTALL_DIR/memstated"
  ln -sfn "$ROOT/server/memstated" "$INSTALL_DIR/memstate"
  ln -sfn "$ROOT/client/dist/index.js" "$INSTALL_DIR/memstate-mcp"
  log "installed $ROOT"
  log "linked memstated, memstate and memstate-mcp in $INSTALL_DIR"

  # The proxy starts its own daemon on a scratch DB. The check never uses
  # the DB, the log or the shared daemon of the user. MEMSTATE_CONFIG=off
  # keeps the proxy from reading config.env: a MEMSTATE_ADDR there made the
  # check attach to the running daemon, so it checked the old binary.
  local out
  mkdir "$tmp/smoke"
  if ! out="$(env -u MEMSTATE_ADDR -u MEMSTATE_BIN MEMSTATE_CONFIG=off \
      MEMSTATE_DB="$tmp/smoke/memstate.db" MEMSTATE_NO_UPDATE_CHECK=1 \
      node "$ROOT/client/dist/index.js" --test </dev/null 2>&1)"; then
    printf '%s\n' "$out" >&2
    die "memstate-mcp did not start the daemon"
  fi
  log "check passed: memstate-mcp started memstated $(printf '%s' "$out" | sed -n 's/.*"version":"\([^"]*\)".*/v\1/p')"

  local cmd found
  case ":$PATH:" in
    *":$INSTALL_DIR:"*)
      # An older copy earlier on PATH, for example from `make install`.
      for cmd in memstated memstate memstate-mcp; do
        found="$(command -v "$cmd" 2>/dev/null || true)"
        if [ -n "$found" ] && [ "$found" != "$INSTALL_DIR/$cmd" ]; then
          log "warning: '$cmd' runs $found, not $INSTALL_DIR/$cmd. Remove the other copy or put $INSTALL_DIR first on PATH."
        fi
      done
      ;;
    *) log "note: $INSTALL_DIR is not on PATH. Add it first: export PATH=\"$INSTALL_DIR:\$PATH\"" ;;
  esac

  # setup finds the MCP clients, asks for the embed model, and asks before
  # it writes a config.
  local run_setup="${MEMSTATE_SETUP:-}"
  if [ -z "$run_setup" ]; then
    run_setup=0
    has_tty && run_setup=1
  fi
  if [ "$run_setup" = 1 ]; then
    local setup_in=/dev/null
    has_tty && setup_in=/dev/tty
    node "$ROOT/client/dist/index.js" setup <"$setup_in" ||
      log "warning: memstate-mcp setup failed. Run it again later: memstate-mcp setup"
  else
    log "to connect memstate to your MCP clients, run: memstate-mcp setup"
  fi

  # memdir is on or off: memory directories on this machine. A release
  # from before MEMSTATE_MEMDIR has the verbs on, and the script then keeps
  # the steps of that release (the value "release").
  local bin="$ROOT/server/memstated" help
  help="$("$bin" --help </dev/null 2>&1 || true)"
  memdir=release
  case "$help" in
    *MEMSTATE_MEMDIR*) choose_memdir "$bin" ;;
  esac

  local skill_default=n
  [ -d "$CLAUDE_HOME" ] && skill_default=y
  case "${MEMSTATE_INSTALL_SKILL:-}" in
    1) install_skill ;;
    0) ;;
    *)
      if has_tty && ask "Install the Claude Code skill and hooks?" "$skill_default"; then
        install_skill
      else
        log "skipped the Claude Code skill. To install it later, run this script with MEMSTATE_INSTALL_SKILL=1."
      fi
      ;;
  esac

  # memstate gitignore keeps the memory directory of each repository on
  # this machine until the repository opts in with the line !.memstate/ in
  # its .gitignore. It asks only in a terminal; without one it says how to
  # make the change. A release from before the verb does not have it, and
  # the help text says if the verb is there.
  if [ "$memdir" = off ]; then
    : # memory directories are off: there is nothing to ignore.
  elif [ "${MEMSTATE_GIT_IGNORE:-}" != 0 ]; then
    case "$help" in
      *gitignore*)
        if [ "${MEMSTATE_GIT_IGNORE:-}" = 1 ]; then
          "$bin" gitignore </dev/null
        elif has_tty; then
          "$bin" gitignore --ask </dev/tty
        else
          "$bin" gitignore --ask </dev/null
        fi || log "warning: memstate gitignore failed. Run it again later: memstate gitignore"
        ;;
      *) log "this release has no 'memstate gitignore'. Skipped the git ignore step." ;;
    esac
  fi

  log "done. Later, run this script again to update memstated and memstate-mcp together."
}

main "$@"
