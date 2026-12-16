// Command memstated is the HTTP backend for versioned agent memory.
//
// It speaks REST — NOT MCP. The MCP surface lives in the TypeScript proxy
// under ../client/, which spawns this binary as a child and forwards MCP
// tool calls here over HTTP loopback.
//
// Lifetime model:
//   - Default ("child mode"): listen on :0 (OS-picked port), print a banner
//     "MEMSTATE_READY addr=127.0.0.1:<port>" on stderr, watch --owner-pid
//     via kill(pid, 0) every 2s and shut down if it vanishes. The parent
//     reads the banner to learn our address, and kills us on its way out.
//   - "Shared daemon" mode (explicit --addr or MEMSTATE_ADDR): bind to the
//     named address. If EADDRINUSE and /health says it's us, exit 0 quietly.
//     If EADDRINUSE and the occupant is alien, exit 2 loudly.
//
// Subcommands:
//   - memstated          — run the daemon (default)
//   - memstated stop     — POST /admin/shutdown at the configured addr
//   - memstated status   — GET /health and print the response
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"text/tabwriter"
	"time"
)

const (
	defaultAddr       = "127.0.0.1:8765" // used only in --addr / stop / status
	healthServiceName = "memstate"
	healthVersion     = "0.15.0"
	readyBanner       = "MEMSTATE_READY addr="
)

func defaultDBPath() string {
	if v := os.Getenv("MEMSTATE_DB"); v != "" {
		return expandHome(v)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}
	return filepath.Join(home, ".memstate", "memstate.db")
}

// addrFilePath is where a shared-mode daemon (--addr) records its bind
// address, next to the database, so hooks and CLI subcommands can find it
// without MEMSTATE_ADDR. Child-mode daemons do not write it: their address
// is private to the parent that spawned them.
func addrFilePath() string {
	return filepath.Join(filepath.Dir(defaultDBPath()), "daemon.addr")
}

// daemonLogPath is the daemon log, next to the database. The MCP proxy
// (openDaemonLog) and the Python scripts (_spawn_child) use the same rule, so
// a daemon on a test database does not write to the log of the user's daemon.
func daemonLogPath() string {
	return filepath.Join(filepath.Dir(defaultDBPath()), "memstated.log")
}

// resolveListenAddr picks the bind address: the --addr flag, else
// MEMSTATE_ADDR, else a random port. explicit reports whether the daemon
// is a shared one that must publish its address. A daemon with an owner
// is private: it ignores MEMSTATE_ADDR, so a child spawned in a shell
// that names the shared daemon does not try the shared port and exit, and
// it never publishes daemon.addr.
func resolveListenAddr(flagAddr string, ownerPID int) (addr string, explicit bool) {
	addr = flagAddr
	if addr == "" && ownerPID == 0 {
		addr = os.Getenv("MEMSTATE_ADDR")
	}
	if addr == "" {
		return "127.0.0.1:0", false // random port
	}
	return addr, true
}

// writeAddrFile records addr atomically (temp file + rename).
func writeAddrFile(addr string) error {
	path := addrFilePath()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(addr+"\n"), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// removeAddrFile deletes the addr file when it still names addr. A file
// that names another daemon is left alone.
func removeAddrFile(addr string) {
	path := addrFilePath()
	b, err := os.ReadFile(path)
	if err != nil || strings.TrimSpace(string(b)) != addr {
		return
	}
	_ = os.Remove(path)
}

// discoverAddr finds a running shared daemon: MEMSTATE_ADDR wins, then the
// addr file, which is trusted only when a memstate daemon answers /health
// there (the file goes stale when a daemon is killed without cleanup).
func discoverAddr() (string, bool) {
	if v := os.Getenv("MEMSTATE_ADDR"); v != "" {
		return v, true
	}
	b, err := os.ReadFile(addrFilePath())
	if err != nil {
		return "", false
	}
	addr := strings.TrimSpace(string(b))
	if addr == "" || !looksLikeOurDaemon(addr) {
		return "", false
	}
	return addr, true
}

// expandHome resolves a leading ~/ or bare ~ to the current user's home dir.
// Shells normally do this, but MEMSTATE_DB is commonly set in config files
// (e.g. an MCP server JSON entry) where the shell never touches it.
func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return p
		}
		if p == "~" {
			return home
		}
		return filepath.Join(home, p[2:])
	}
	return p
}

func main() {
	// Settings file first, so flags, env and config.env resolve the same
	// way for the daemon, every subcommand and the `memstate` CLI.
	loadConfigFile()

	// Invoked through the `memstate` link (make install creates it): the
	// human CLI only, never the daemon.
	if prog := strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe"); prog == "memstate" {
		os.Exit(cmdCLI(os.Args[1:]))
	}

	// Dispatch subcommands before flag parsing; the subcommands have their
	// own simple arg handling and don't spin up the server.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "tree", "get", "show", "cat", "history", "log", "set", "edit", "rm", "delete", "ui", "tui", "init", "save", "load", "merge", "repo-key", "gitignore", "join", "completions", "__complete":
			os.Exit(cmdCLI(os.Args[1:]))
		case "stop":
			os.Exit(cmdStop(os.Args[2:]))
		case "restart":
			os.Exit(cmdRestart(os.Args[2:]))
		case "config":
			os.Exit(cmdConfig(os.Args[2:]))
		case "status":
			os.Exit(cmdStatus(os.Args[2:]))
		case "export":
			os.Exit(cmdExport(os.Args[2:]))
		case "import":
			os.Exit(cmdImport(os.Args[2:]))
		case "projects":
			os.Exit(cmdProjects(os.Args[2:]))
		case "dump":
			os.Exit(cmdDump(os.Args[2:]))
		case "search":
			os.Exit(cmdSearch(os.Args[2:]))
		case "upgrade":
			os.Exit(cmdUpgrade(os.Args[2:]))
		case "embed":
			os.Exit(cmdEmbed(os.Args[2:]))
		case "recall":
			os.Exit(cmdRecall(os.Args[2:]))
		case "compact-hook":
			os.Exit(cmdCompactHook(os.Args[2:]))
		case "-h", "--help", "help":
			printUsage()
			os.Exit(0)
		}
	}

	// --- server mode -----------------------------------------------------
	fs := flag.NewFlagSet("memstated", flag.ExitOnError)
	addrFlag := fs.String("addr", "",
		"bind address (default: random port via :0). "+
			"Set explicitly (e.g. 127.0.0.1:8765) for shared-daemon mode.")
	ownerPIDFlag := fs.Int("owner-pid", 0,
		"parent PID to monitor — daemon exits when the PID disappears (0 = disabled)")
	idleTimeoutFlag := fs.Duration("idle-timeout", 0,
		"shut down after this duration with no HTTP requests (0 = disabled). "+
			"Ignored when --owner-pid is set. Env: MEMSTATE_IDLE_TIMEOUT.")
	embedModelFlag := fs.String("embed-model", "",
		"embedding model for semantic search (default nomic-embed-text). Env: MEMSTATE_EMBED_MODEL.")
	var embeddingURLFlag string
	fs.StringVar(&embeddingURLFlag, "embedding-url", "",
		"embedding server base URL (default http://127.0.0.1:11434); a URL that ends in /v1 selects an OpenAI-compatible API. Env: MEMSTATE_EMBEDDING_URL.")
	fs.StringVar(&embeddingURLFlag, "ollama-url", "", "deprecated alias of --embedding-url")
	embedTimeoutFlag := fs.Duration("embed-timeout", 0,
		"max time for one embedding call, must cover a cold model load (default 60s). "+
			"Env: MEMSTATE_EMBED_TIMEOUT.")
	rerankModelFlag := fs.String("rerank-model", "",
		"reranker model for hybrid search (default: none). Env: MEMSTATE_RERANK_MODEL.")
	rerankURLFlag := fs.String("rerank-url", "",
		"rerank server base URL, an OpenAI-compatible base ending in /v1 (default: the embedding URL). Env: MEMSTATE_RERANK_URL.")
	rerankTimeoutFlag := fs.Duration("rerank-timeout", 0,
		"max time for one rerank call (default 15s). Env: MEMSTATE_RERANK_TIMEOUT.")
	if err := fs.Parse(os.Args[1:]); err != nil {
		os.Exit(2)
	}
	// The daemon takes flags only. A word here is a verb that this binary
	// does not have, for example from a hook script that is newer than
	// the binary. Before 2026-11-15 the word was ignored and a daemon
	// started, which did not exit and held the hook. The exit code is 1
	// and not 2: Claude Code reads exit 2 from a hook as "block", and the
	// proxy reads exit 2 from a daemon as "port occupied".
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "memstated: unknown command %q; `memstated --help` lists the commands\n", fs.Arg(0))
		os.Exit(1)
	}

	idleTimeout := *idleTimeoutFlag
	if idleTimeout == 0 {
		if v := os.Getenv("MEMSTATE_IDLE_TIMEOUT"); v != "" {
			d, err := time.ParseDuration(v)
			if err != nil {
				log.Fatalf("memstated: bad MEMSTATE_IDLE_TIMEOUT %q: %v", v, err)
			}
			idleTimeout = d
		}
	}

	resolved, explicitAddr := resolveListenAddr(*addrFlag, *ownerPIDFlag)

	ln, err := net.Listen("tcp", resolved)
	if err != nil {
		if explicitAddr && isAddrInUse(err) {
			handleBusyPort(resolved)
		}
		log.Fatalf("memstated: listen %s: %v", resolved, err)
	}

	actualAddr := ln.Addr().String()

	dbPath := defaultDBPath()
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		ln.Close()
		log.Fatalf("memstated: mkdir %s: %v", filepath.Dir(dbPath), err)
	}
	store, err := OpenStore(dbPath)
	if err != nil {
		ln.Close()
		log.Fatalf("memstated: open store %s: %v", dbPath, err)
	}
	defer store.Close()

	ctx, stop := signal.NotifyContext(context.Background(),
		syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Wire the admin shutdown route so POST /admin/shutdown cleanly ends
	// the server by cancelling the root context.
	shutdownFn := func() { stop() }

	fs.Visit(func(f *flag.Flag) {
		if f.Name == "ollama-url" {
			deprecatedName("--ollama-url", "--embedding-url")
		}
	})
	embedder := NewEmbedder(embeddingURLFlag, *embedModelFlag, *embedTimeoutFlag)
	// Say what is in effect and where it came from, so the log answers
	// "which server is it talking to" without a second command.
	if configFileLoaded != "" {
		fmt.Fprintf(os.Stderr, "memstated: config %s: %d settings, %d applied (the rest came from env or flags)\n",
			configFileLoaded, len(configFileValues), len(configApplied))
	} else {
		fmt.Fprintf(os.Stderr, "memstated: no config file at %s\n", configFilePath())
	}
	fmt.Fprintf(os.Stderr, "memstated: embeddings model=%s url=%s timeout=%s threshold=%g\n",
		embedder.Model, embedder.URL, embedder.timeout(), envThreshold())
	// Eagerly repair any missing vectors (post-migration wipe, model switch,
	// writes made while the embedding server was down). Non-blocking; failures just log.
	if dims, err := store.EmbeddingDims(embedder.Model); err == nil && len(dims) > 1 {
		fmt.Fprintf(os.Stderr, "memstated: the store holds vectors of %d sizes %v for model %s; new vectors are refused until `memstated embed rebuild --model %s`\n",
			len(dims), dims, embedder.Model, embedder.Model)
	}
	embedder.BackfillEmbeddings(store)
	reranker := NewReranker(*rerankURLFlag, *rerankModelFlag, *rerankTimeoutFlag, embedder.URL)
	if reranker != nil {
		fmt.Fprintf(os.Stderr, "memstated: reranker model=%s url=%s timeout=%s\n",
			reranker.Model, reranker.URL, reranker.timeout())
	}

	// Idle-exit is only meaningful for long-lived detached daemons; when
	// --owner-pid is set the parent already owns our lifetime.
	if *ownerPIDFlag == 0 {
		daemonIdleTimeout = idleTimeout
	}
	daemonBindHost = bindHostName(resolved)
	handler := newRouter(store, shutdownFn, embedder, reranker)
	if idleTimeout > 0 && *ownerPIDFlag == 0 {
		var lastActivity atomic.Int64
		lastActivity.Store(time.Now().UnixNano())
		handler = activityMiddleware(handler, &lastActivity)
		go watchIdle(ctx, &lastActivity, idleTimeout, shutdownFn)
	}

	// ReadTimeout bounds a slow request body and IdleTimeout a silent
	// keep-alive connection, so neither holds a connection open without
	// end. There is no WriteTimeout: a search waits for the embedding
	// server for up to the embed timeout, which the handler bounds itself.
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}

	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	// Parent-death watchdog. kill(pid, 0) returns ESRCH when the pid no
	// longer names a live process. We poll because Unix does not give Go
	// an "exit when parent dies" primitive that works cross-platform.
	if *ownerPIDFlag > 0 {
		go watchOwner(*ownerPIDFlag, shutdownFn)
	}

	// Nudge toward `memstated upgrade` when a newer release exists: one
	// stderr line + latest_available in /health. Never blocks startup.
	if os.Getenv("MEMSTATE_NO_UPDATE_CHECK") == "" {
		go watchUpdates(ctx)
	}

	// A shared daemon publishes its address in the addr file so that
	// `memstated recall` and other local tools can find it without env.
	if explicitAddr {
		if err := writeAddrFile(actualAddr); err != nil {
			log.Printf("memstated: write addr file: %v", err)
		} else {
			defer removeAddrFile(actualAddr)
		}
	}

	// Announce our bind address on stderr so the spawning parent can find us.
	// Print the banner BEFORE Serve blocks so the parent's stderr reader
	// sees it deterministically.
	fmt.Fprintf(os.Stderr, "%s%s db=%s\n", readyBanner, actualAddr, dbPath)

	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("memstated: serve: %v", err)
	}
}

// handleBusyPort is only reached in --addr mode. It distinguishes
// "another memstated" (exit 0 — benign double-start) from "an unrelated
// process squatting on the port" (exit 2 — loud human-visible failure).
func handleBusyPort(addr string) {
	if looksLikeOurDaemon(addr) {
		fmt.Fprintf(os.Stderr, "memstated: already running on %s\n", addr)
		os.Exit(0)
	}
	fmt.Fprintf(os.Stderr,
		"memstated: port %s is occupied by a non-memstate process; refusing to start\n",
		addr)
	os.Exit(2)
}

func isAddrInUse(err error) bool {
	var opErr *net.OpError
	if errors.As(err, &opErr) && errors.Is(opErr.Err, errAddrInUse) {
		return true
	}
	return strings.Contains(err.Error(), "address already in use")
}

func looksLikeOurDaemon(addr string) bool {
	h, err := fetchHealth(addr)
	return err == nil && h.Service == healthServiceName
}

// fetchHealth returns the /health document of the daemon at addr, or an
// error when nothing answers within 500ms or the reply is not ours.
func fetchHealth(addr string) (*healthResponse, error) {
	client := &http.Client{Timeout: 500 * time.Millisecond}
	resp, err := client.Get("http://" + addr + "/health")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("health: HTTP %d", resp.StatusCode)
	}
	return decodeHealth(resp.Body)
}

// activityMiddleware stamps lastActivity on every incoming request so the
// idle watchdog can tell whether anyone is still using us.
func activityMiddleware(next http.Handler, lastActivity *atomic.Int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastActivity.Store(time.Now().UnixNano())
		next.ServeHTTP(w, r)
	})
}

// watchIdle polls lastActivity and triggers shutdown once no request has
// arrived for `timeout`. The check interval is timeout/4 bounded to [5s, 60s]
// so short timeouts stay responsive without burning wakeups on long ones.
func watchIdle(ctx context.Context, lastActivity *atomic.Int64, timeout time.Duration, shutdown func()) {
	interval := min(max(timeout/4, 5*time.Second), 60*time.Second)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			last := time.Unix(0, lastActivity.Load())
			if time.Since(last) >= timeout {
				fmt.Fprintf(os.Stderr,
					"memstated: idle for %v (limit %v) — shutting down\n",
					time.Since(last).Round(time.Second), timeout)
				shutdown()
				return
			}
		}
	}
}

// watchOwner lives in platform_unix.go / platform_windows.go: liveness
// probing of a foreign PID has no portable primitive.

// ---------- subcommands ----------

func printUsage() {
	fmt.Fprint(os.Stderr,
		`Usage:
  memstated                        run the daemon (random port by default)
  memstated --addr HOST:PORT       run on an explicit address (shared mode)
  memstated --owner-pid N          shut down when process N disappears
  memstated --idle-timeout 30m     shut down after N of no-request idleness
  memstated --embed-model NAME     embedding model for semantic search
  memstated --embedding-url URL    embedding server base URL (Ollama, or an OpenAI-compatible base ending in /v1)
  memstated --embed-timeout 60s    max time per embedding call (cold load included)
  memstated --rerank-model NAME    reranker model for hybrid search (default: none)
  memstated --rerank-url URL       rerank server base URL ending in /v1 (default: the embedding URL)
  memstated --rerank-timeout 15s   max time per rerank call
  memstated stop   [--addr HOST:PORT]   send a shutdown request to a running daemon
  memstated status [--addr HOST:PORT]   query /health
  memstated restart [--addr HOST:PORT]  stop the shared daemon and start it again,
                                   detached, with the same flags plus the current
                                   environment and config.env; only a daemon of
                                   this machine
  memstated config                 every setting with its value and source, and
                                   whether the running daemon matches
  memstated config set KEY VALUE   persist a setting in ~/.memstate/config.env
  memstated config unset KEY       remove it again

  memstated projects [--db PATH]   list live projects with memory counts
  memstated dump [--keys] [--db PATH] PROJECT [KEYPATH]
                                   alias of "memstate get --project PROJECT"
                                   (--keys: "memstate tree")
  memstated search QUERY...        alias of "memstate search"
  memstate <verb>                  browse and edit the store: tree, get,
                                   history, search, set, edit, rm, ui, join,
                                   projects, status; init, save, load, merge
                                   and gitignore for the memory directory
                                   .memstate/ of a repository. See
                                   "memstate --help".
  memstated upgrade [--addr HOST:PORT]
                                   download the latest release binary over this
                                   one and restart the shared daemon of this
                                   machine if it runs
  memstated export --project ID | --all [--out FILE] [--db PATH] [--overwrite]
                                   write project memory (full history) to a JSON file
  memstated import [--project ID] [--force] [--db PATH] FILE
                                   timestamp-merge an export file into the local DB
                                   (newer keys win; new keys keep their history)
  memstated embed status [--watch] [--probe] [--model NAME] [--addr HOST:PORT] [--db PATH]
                                   coverage bar per model, missing counts, content
                                   sizes, cosine histogram and threshold fit;
                                   --watch redraws every 2s, --probe times one embedding call;
                                   --model defaults to the running daemon's model
  memstated embed rebuild [--model NAME] [--embedding-url URL] [--embed-timeout D] [--db PATH]
                                   drop and recompute every vector for one model
  memstated embed prune [--keep NAME] [--db PATH]
                                   delete vectors of every model except --keep
                                   (default: the configured model)
  memstated recall                 Claude Code UserPromptSubmit hook: read the
                                   hook event on stdin, search the shared daemon
                                   (MEMSTATE_ADDR, else daemon.addr) with the
                                   prompt, print unseen hits; always exits 0
  memstated compact-hook           Claude Code PreCompact and PostCompact hook:
                                   read the hook event on stdin; before a
                                   compact print the summary instructions,
                                   after it file each "###" section of the
                                   summary as one memory (decisions.<topic>,
                                   gotchas.<topic>, ...) and the session text
                                   at task.compact.<date>; starts the shared
                                   daemon when none runs; exits 2 when a
                                   part of the summary is not stored

Environment:
  MEMSTATE_ADDR           default for --addr
  MEMSTATE_DB             SQLite file path (default ~/.memstate/memstate.db)
  MEMSTATE_CONFIG         settings file (default ~/.memstate/config.env; "off" skips it).
                          Every MEMSTATE_* name below may be set there; flags beat
                          the environment, which beats the file.
  MEMSTATE_IDLE_TIMEOUT   default for --idle-timeout (e.g. 30m)
  MEMSTATE_EMBED_MODEL    default for --embed-model (nomic-embed-text)
  MEMSTATE_EMBEDDING_URL  default for --embedding-url (http://127.0.0.1:11434; a /v1 URL is OpenAI-compatible)
  MEMSTATE_EMBED_TIMEOUT  default for --embed-timeout (60s)
  MEMSTATE_RERANK_MODEL   default for --rerank-model (empty: no reranker)
  MEMSTATE_RERANK_URL     default for --rerank-url (the embedding URL)
  MEMSTATE_RERANK_TIMEOUT default for --rerank-timeout (15s)
  MEMSTATE_NO_UPDATE_CHECK  set to disable the daemon's daily release check
  MEMSTATE_MEMDIR         on: the memory directory verbs (init, save, load, merge,
                          repo-key) run; off or unset: they refuse
`)
}

func subAddr(args []string) string {
	fs := flag.NewFlagSet("subcmd", flag.ExitOnError)
	addr := fs.String("addr", "", "")
	_ = fs.Parse(args)
	if *addr != "" {
		return *addr
	}
	if v := os.Getenv("MEMSTATE_ADDR"); v != "" {
		return v
	}
	return defaultAddr
}

// openStoreCLI opens the SQLite store for an offline subcommand:
// --db flag beats MEMSTATE_DB beats ~/.memstate/memstate.db. Safe to run
// next to a live daemon — WAL plus busy_timeout serialize the writers, and
// the daemon reads every query fresh from SQLite.
func openStoreCLI(dbFlag string) (*Store, string, error) {
	path := dbFlag
	if path == "" {
		path = defaultDBPath()
	} else {
		path = expandHome(path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, "", err
	}
	s, err := OpenStore(path)
	if err != nil {
		return nil, "", err
	}
	return s, path, nil
}

func cmdProjects(args []string) int {
	fs := flag.NewFlagSet("projects", flag.ExitOnError)
	db := fs.String("db", "", "SQLite file (default MEMSTATE_DB or ~/.memstate/memstate.db)")
	_ = fs.Parse(args)
	store, dbPath, err := openStoreCLI(*db)
	if err != nil {
		fmt.Fprintf(os.Stderr, "memstated projects: %v\n", err)
		return 1
	}
	defer store.Close()
	ps, err := store.ListProjects()
	if err != nil {
		fmt.Fprintf(os.Stderr, "memstated projects: %v\n", err)
		return 1
	}
	if len(ps) == 0 {
		fmt.Printf("no live projects in %s\n", dbPath)
		return 0
	}
	fmt.Printf("%d live project(s) in %s\n\n", len(ps), dbPath)
	tw := tabwriter.NewWriter(os.Stdout, 2, 8, 2, ' ', 0)
	fmt.Fprintln(tw, "PROJECT\tMEMORIES\tLAST UPDATED")
	for _, p := range ps {
		last := "-"
		if p.LastUpdatedAt > 0 {
			last = time.Unix(p.LastUpdatedAt, 0).Format("2006-01-02 15:04")
		}
		fmt.Fprintf(tw, "%s\t%d\t%s\n", p.ID, p.MemoryCount, last)
	}
	_ = tw.Flush()
	return 0
}

func cmdExport(args []string) int {
	fs := flag.NewFlagSet("export", flag.ExitOnError)
	project := fs.String("project", "", "project id to export")
	all := fs.Bool("all", false, "export every live project")
	out := fs.String("out", "",
		"destination file (default ~/.memstate/exports/<name>_<timestamp>.json)")
	db := fs.String("db", "", "SQLite file (default MEMSTATE_DB or ~/.memstate/memstate.db)")
	overwrite := fs.Bool("overwrite", false, "replace the destination file if it exists")
	_ = fs.Parse(args)
	if *all == (*project != "") {
		fmt.Fprintln(os.Stderr, "memstated export: pass exactly one of --project ID or --all")
		return 2
	}
	store, dbPath, err := openStoreCLI(*db)
	if err != nil {
		fmt.Fprintf(os.Stderr, "memstated export: %v\n", err)
		return 1
	}
	defer store.Close()

	label, ids := *project, []string{*project}
	if *all {
		label = "all"
		ps, err := store.ListProjects()
		if err != nil {
			fmt.Fprintf(os.Stderr, "memstated export: %v\n", err)
			return 1
		}
		ids = ids[:0]
		for _, p := range ps {
			ids = append(ids, p.ID)
		}
		if len(ids) == 0 {
			fmt.Fprintf(os.Stderr, "memstated export: no live projects in %s\n", dbPath)
			return 1
		}
	}
	data, err := store.Export(ids)
	if err != nil {
		fmt.Fprintf(os.Stderr, "memstated export: %v\n", err)
		return 1
	}

	dest := *out
	if dest == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			fmt.Fprintln(os.Stderr, "memstated export: no home directory; pass --out")
			return 1
		}
		dest = filepath.Join(home, ".memstate", "exports",
			fmt.Sprintf("%s_%s.json", safeFilename(label),
				time.Now().UTC().Format("20060102T150405Z")))
	} else {
		dest = expandHome(dest)
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "memstated export: %v\n", err)
		return 1
	}
	blob, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		fmt.Fprintf(os.Stderr, "memstated export: %v\n", err)
		return 1
	}
	blob = append(blob, '\n')
	flags := os.O_WRONLY | os.O_CREATE | os.O_EXCL
	if *overwrite {
		flags = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	}
	f, err := os.OpenFile(dest, flags, 0o644)
	if err != nil {
		if os.IsExist(err) {
			fmt.Fprintf(os.Stderr,
				"memstated export: %s already exists; pass --overwrite or a different --out\n", dest)
			return 1
		}
		fmt.Fprintf(os.Stderr, "memstated export: %v\n", err)
		return 1
	}
	_, werr := f.Write(blob)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		fmt.Fprintf(os.Stderr, "memstated export: write %s: %v\n", dest, werr)
		return 1
	}
	keypaths, versions := 0, 0
	for _, pe := range data.Projects {
		versions += len(pe.Memories)
		for i := range pe.Memories {
			if i == 0 || pe.Memories[i-1].Keypath != pe.Memories[i].Keypath {
				keypaths++
			}
		}
	}
	fmt.Printf("exported %d project(s), %d keypaths, %d versions (%d bytes)\n",
		len(data.Projects), keypaths, versions, len(blob))
	fmt.Printf("from %s\nto   %s\n", dbPath, dest)
	return 0
}

func cmdImport(args []string) int {
	fs := flag.NewFlagSet("import", flag.ExitOnError)
	project := fs.String("project", "",
		"import a single-project file under this id instead of the one recorded in the file")
	force := fs.Bool("force", false,
		"take the file's latest value even when the local version is newer")
	db := fs.String("db", "", "SQLite file (default MEMSTATE_DB or ~/.memstate/memstate.db)")
	_ = fs.Parse(args)
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: memstated import [--project ID] [--force] [--db PATH] FILE (flags before FILE)")
		return 2
	}
	src := expandHome(fs.Arg(0))
	blob, err := os.ReadFile(src)
	if err != nil {
		fmt.Fprintf(os.Stderr, "memstated import: %v\n", err)
		return 1
	}
	var data ExportData
	if err := json.Unmarshal(blob, &data); err != nil {
		fmt.Fprintf(os.Stderr, "memstated import: %s is not a memstate export: %v\n", src, err)
		return 1
	}
	store, dbPath, err := openStoreCLI(*db)
	if err != nil {
		fmt.Fprintf(os.Stderr, "memstated import: %v\n", err)
		return 1
	}
	defer store.Close()

	stats, err := store.Merge(&data, *project, *force)
	for _, st := range stats {
		printMergeStats(os.Stdout, st)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "memstated import: %v\n", err)
		return 1
	}
	if len(stats) == 0 {
		fmt.Println("nothing to merge: file has no projects")
		return 0
	}
	fmt.Printf("merged into %s\n", dbPath)
	backfillAfterMerge(store)
	return 0
}

// printMergeStats prints what Merge did to one project. cmdImport and the
// load of a memory directory share it.
func printMergeStats(w io.Writer, st MergeStats) {
	fmt.Fprintf(w, "%s: %d restored, %d updated, %d deleted, %d unchanged, %d kept (local newer)\n",
		st.ProjectID, st.Restored, st.Updated, st.Deleted, st.Unchanged, st.SkippedOlder)
	for _, r := range st.Renamed {
		fmt.Fprintf(w, "  renamed %q to %q (unsafe characters in the keypath)\n", r.From, r.To)
	}
	for _, kp := range st.Relabeled {
		fmt.Fprintf(w, "  converted the unsafe characters in a category or topic of %q\n", kp)
	}
	for _, kp := range st.SkippedPurged {
		fmt.Fprintf(w, "  did not restore %q (purged here with memstate ui)\n", kp)
	}
}

// backfillAfterMerge makes the vectors that a merge left missing, with the
// embedder of this machine. Vectors were dropped for changed keys and never
// existed for restored ones; rebuild synchronously so semantic search works
// immediately. If the embedding server is down this logs and moves on — the
// daemon's startup backfill is the safety net. Tests replace it.
var backfillAfterMerge = func(store *Store) {
	emb := NewEmbedder("", "", 0)
	emb.BackfillEmbeddings(store)
	emb.WaitForPending()
}

// cmdEmbed manages the stored vector sets: `status` lists models with row
// counts, `rebuild` recomputes one model from scratch, `prune` drops every
// other model. Direct SQLite access, like dump and export; safe next to a
// live daemon because the daemon reads every vector fresh from the DB.
func cmdEmbed(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: memstated embed status|rebuild|prune [flags]")
		return 2
	}
	verb, rest := args[0], args[1:]
	fs := flag.NewFlagSet("embed "+verb, flag.ExitOnError)
	db := fs.String("db", "", "SQLite file (default MEMSTATE_DB or ~/.memstate/memstate.db)")
	model := fs.String("model", "", "embed model (default MEMSTATE_EMBED_MODEL or nomic-embed-text)")
	keep := fs.String("keep", "", "prune: model to keep (default MEMSTATE_EMBED_MODEL or nomic-embed-text)")
	var embeddingURL string
	fs.StringVar(&embeddingURL, "embedding-url", "", "embedding server base URL, or an OpenAI-compatible base ending in /v1 (default MEMSTATE_EMBEDDING_URL or http://127.0.0.1:11434)")
	fs.StringVar(&embeddingURL, "ollama-url", "", "deprecated alias of --embedding-url")
	embedTimeout := fs.Duration("embed-timeout", 0, "max time per embedding call (default MEMSTATE_EMBED_TIMEOUT or 60s)")
	watch := fs.Bool("watch", false, "status: redraw every 2s until interrupted")
	probe := fs.Bool("probe", false, "status: time one live embedding call")
	addr := fs.String("addr", "", "running daemon to read the model from (default MEMSTATE_ADDR or 127.0.0.1:8765)")
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	// The daemon's own model and threshold are the truth for what search
	// uses. Without --model, prefer them over the shell environment, which
	// may be empty when the model was given as a daemon flag.
	live := runningEmbedConfig(*addr)
	if *model == "" {
		*model = live.EmbedModel
	}
	if embeddingURL == "" && os.Getenv("MEMSTATE_EMBEDDING_URL") == "" {
		embeddingURL = live.EmbeddingURL
	}
	threshold := envThreshold()
	if live.SemanticThreshold > 0 && os.Getenv("MEMSTATE_SEMANTIC_THRESHOLD") == "" {
		threshold = live.SemanticThreshold
	}
	store, _, err := openStoreCLI(*db)
	if err != nil {
		fmt.Fprintf(os.Stderr, "memstated embed: %v\n", err)
		return 1
	}
	defer store.Close()

	switch verb {
	case "status":
		emb := NewEmbedder(embeddingURL, *model, *embedTimeout)
		for {
			report, err := collectEmbedStatus(store, emb, threshold, *probe)
			if err != nil {
				fmt.Fprintf(os.Stderr, "memstated embed status: %v\n", err)
				return 1
			}
			if *watch {
				fmt.Print("\033[H\033[2J") // clear screen, cursor home
			}
			renderEmbedStatus(os.Stdout, report)
			if !*watch {
				return 0
			}
			fmt.Printf("\n%s  refresh 2s, Ctrl-C to stop\n", time.Now().Format("15:04:05"))
			time.Sleep(2 * time.Second)
		}
	case "rebuild":
		emb := NewEmbedder(embeddingURL, *model, *embedTimeout)
		dropped, done, skipped, err := emb.Rebuild(store, os.Stdout)
		fmt.Printf("model %s: dropped %d, embedded %d, skipped %d\n",
			emb.Model, dropped, done, skipped)
		if err != nil {
			fmt.Fprintf(os.Stderr, "memstated embed rebuild: %v\n", err)
			return 1
		}
		return 0
	case "prune":
		keepModel := NewEmbedder("", *keep, 0).Model
		n, err := store.DeleteEmbeddingsExcept(keepModel)
		if err != nil {
			fmt.Fprintf(os.Stderr, "memstated embed prune: %v\n", err)
			return 1
		}
		fmt.Printf("kept %s, dropped %d rows of other models\n", keepModel, n)
		return 0
	}
	fmt.Fprintf(os.Stderr, "memstated embed: unknown verb %q (expected status|rebuild|prune)\n", verb)
	return 2
}

// runningEmbedConfig returns the /health document of a live daemon (its
// embed_model, embedding_url and semantic_threshold are what search uses),
// or an empty document when none answers within 500ms. addr "" means
// MEMSTATE_ADDR, then the default shared address.
func runningEmbedConfig(addr string) healthResponse {
	if addr == "" {
		addr = os.Getenv("MEMSTATE_ADDR")
	}
	if addr == "" {
		addr = defaultAddr
	}
	h, err := fetchHealth(addr)
	if err != nil {
		return healthResponse{}
	}
	return *h
}

// cmdRestart stops the shared daemon at addr, when one answers, and starts
// a detached one with the config it reported in /health (restartPlan), so
// no terminal is tied to the daemon. With nothing running it just starts
// one on addr with the environment's defaults. Same path `upgrade` uses.
// It refuses a daemon that does not run on this machine (locateDaemon):
// it cannot start that one again.
func cmdRestart(args []string) int {
	addr := subAddr(args)
	exePath, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "memstated restart: %v\n", err)
		return 1
	}
	prev, site := locateDaemon(addr)
	switch site {
	case daemonElsewhere:
		fmt.Fprintf(os.Stderr, "memstated restart: %s\n", elsewhereNote(addr, prev, "restart"))
		return 1
	case daemonHere:
		if err := stopAndWait(addr, 5*time.Second); err != nil {
			fmt.Fprintf(os.Stderr, "memstated restart: %v\n", err)
			return 1
		}
		fmt.Fprintf(os.Stderr, "memstated restart: stopped %s\n", addr)
		if flags := restartPlan(prev, addr)[2:]; len(flags) > 0 {
			fmt.Fprintf(os.Stderr, "memstated restart: replaying flags %s (flags beat env and config.env)\n",
				strings.Join(flags, " "))
		}
	default:
		fmt.Fprintf(os.Stderr, "memstated restart: nothing running at %s, starting fresh\n", addr)
	}
	if err := startDetachedDaemon(exePath, addr, prev); err != nil {
		fmt.Fprintf(os.Stderr, "memstated restart: %v\n", err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "memstated restart: daemon answering at %s\n", addr)
	if next, err := fetchHealth(addr); err == nil {
		reportRestartDiff(os.Stderr, prev, next)
		fmt.Fprintf(os.Stderr, "memstated restart: embeddings model=%s url=%s threshold=%g\n",
			next.EmbedModel, next.EmbeddingURL, next.SemanticThreshold)
	}
	return 0
}

func cmdStop(args []string) int {
	addr := subAddr(args)
	req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/admin/shutdown",
		bytes.NewReader(nil))
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "memstated stop: could not reach %s: %v\n", addr, err)
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		body, _ := io.ReadAll(resp.Body)
		fmt.Fprintf(os.Stderr, "memstated stop: HTTP %d %s\n", resp.StatusCode, body)
		return 1
	}
	fmt.Fprintf(os.Stderr, "memstated stop: shutdown requested at %s\n", addr)
	return 0
}

func cmdStatus(args []string) int {
	addr := subAddr(args)
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://" + addr + "/health")
	if err != nil {
		fmt.Fprintf(os.Stderr, "memstated status: %s unreachable: %v\n", addr, err)
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		fmt.Fprintf(os.Stderr, "memstated status: HTTP %d %s\n", resp.StatusCode, body)
		return 1
	}
	var h map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&h); err != nil {
		fmt.Fprintf(os.Stderr, "memstated status: decode error: %v\n", err)
		return 1
	}
	out, _ := json.MarshalIndent(h, "", "  ")
	fmt.Println(string(out))
	if h["service"] != healthServiceName {
		return 2
	}
	return 0
}
