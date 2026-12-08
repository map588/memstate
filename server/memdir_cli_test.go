package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// memRepo is a git repository that a test works in, with a temporary store
// for the verbs.
type memRepo struct {
	root      string // the memory directory
	db        string
	backfills int // calls of backfillAfterMerge
}

// useMemRepo makes a git repository with the directory name name, moves
// the test into it and gives the verbs a temporary store. The machine is
// "alpha", and no verb reaches a daemon or an embedding server.
func useMemRepo(t *testing.T, name string) *memRepo {
	t.Helper()
	repo := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	t.Chdir(repo)
	// git gives the path with the links of the system resolved.
	real, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	r := &memRepo{root: filepath.Join(real, memDirName), db: filepath.Join(t.TempDir(), "store.db")}
	t.Setenv("MEMSTATE_DB", r.db)
	t.Setenv("MEMSTATE_ADDR", "")
	prevHost, prevBackfill := memDirHost, backfillAfterMerge
	memDirHost = func() string { return "alpha" }
	backfillAfterMerge = func(*Store) { r.backfills++ }
	t.Cleanup(func() { memDirHost, backfillAfterMerge = prevHost, prevBackfill })
	return r
}

// seedMemory writes one memory into the store file at db.
func seedMemory(t *testing.T, db, project, keypath, content string) {
	t.Helper()
	s, err := OpenStore(db)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, _, err := s.Write(project, keypath, content, WriteMeta{}, false); err != nil {
		t.Fatalf("seed %s: %v", keypath, err)
	}
}

func liveKeypaths(t *testing.T, db, project string) []string {
	t.Helper()
	s, err := OpenStore(db)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	live, err := s.List(project, "")
	if err != nil {
		t.Fatal(err)
	}
	var keypaths []string
	for _, m := range live {
		keypaths = append(keypaths, m.Keypath)
	}
	return keypaths
}

func TestInitSaveLoadVerbs(t *testing.T) {
	r := useMemRepo(t, "demo-repo") // the project is demo_repo
	seedMemory(t, r.db, "demo_repo", "decisions.use_wal", "WAL")
	seedMemory(t, r.db, "demo_repo", "todo.ship", "ship it")

	code, out, errText := runCLIErr(t, "init")
	if code != 0 || !strings.Contains(out, "save demo_repo: 2 added") || !strings.Contains(out, ".gitignore") {
		t.Fatalf("init: exit %d\n%s\n%s", code, out, errText)
	}
	files := dirSnapshot(t, r.root)
	for _, rel := range []string{memDirMarker, memDirAttributes, "decisions/use_wal.md", "todo/ship.md"} {
		if files[rel] == "" {
			t.Fatalf("init did not make %s: %v", rel, files)
		}
	}
	if len(files) != 4 || !strings.Contains(files[memDirAttributes], "*.md -text") {
		t.Fatalf("files of init: %v", files)
	}
	// The repository decides if git tracks the directory. init must not.
	if _, err := os.Stat(filepath.Join(filepath.Dir(r.root), ".gitignore")); !os.IsNotExist(err) {
		t.Fatalf("init must not make a .gitignore: %v", err)
	}

	// A second init makes nothing and changes nothing.
	code, out = runCLI(t, "init")
	if code != 0 || !strings.Contains(out, "save demo_repo: 0 added, 0 updated, 0 deleted, 2 unchanged") {
		t.Fatalf("second init: exit %d\n%s", code, out)
	}
	if after := dirSnapshot(t, r.root); !reflect.DeepEqual(after, files) {
		t.Fatalf("a second init changed the directory:\n%v\n%v", files, after)
	}

	seedMemory(t, r.db, "demo_repo", "notes.a", "text")
	if code, out = runCLI(t, "save"); code != 0 || !strings.Contains(out, "save demo_repo: 1 added, 0 updated, 0 deleted, 2 unchanged") {
		t.Fatalf("save: exit %d\n%s", code, out)
	}
	if r.backfills != 0 {
		t.Fatalf("nothing came into the store, but the backfill ran %d times", r.backfills)
	}

	// A second machine has an empty store and the same directory.
	other := filepath.Join(t.TempDir(), "other.db")
	t.Setenv("MEMSTATE_DB", other)
	if code, out = runCLI(t, "load"); code != 0 || !strings.Contains(out, "load demo_repo: 3 restored") {
		t.Fatalf("load: exit %d\n%s", code, out)
	}
	if got := liveKeypaths(t, other, "demo_repo"); !reflect.DeepEqual(got, []string{"decisions.use_wal", "notes.a", "todo.ship"}) {
		t.Fatalf("the second store: %v", got)
	}
	// The files hold no vector: this machine makes its own, one time.
	if r.backfills != 1 {
		t.Fatalf("backfill after a load that restored memories: %d calls", r.backfills)
	}
	if code, out = runCLI(t, "load"); code != 0 || !strings.Contains(out, "load demo_repo: 0 restored") || r.backfills != 1 {
		t.Fatalf("second load: exit %d, %d backfills\n%s", code, r.backfills, out)
	}
	// --project names the project when the directory name gives another.
	if code, out = runCLI(t, "load", "--project", "renamed_clone"); code != 0 || !strings.Contains(out, "load renamed_clone: 3 restored") {
		t.Fatalf("load --project: exit %d\n%s", code, out)
	}
}

func TestInitByHost(t *testing.T) {
	r := useMemRepo(t, "host-repo")
	seedMemory(t, r.db, "host_repo", "decisions.use_wal", "WAL")
	code, out := runCLI(t, "init", "--by-host")
	if code != 0 || !strings.Contains(out, "alpha/") {
		t.Fatalf("init --by-host: exit %d\n%s", code, out)
	}
	files := dirSnapshot(t, r.root)
	if files["alpha/decisions/use_wal.md"] == "" || !strings.Contains(files[memDirMarker], `"by_host": true`) {
		t.Fatalf("the file must be below the host directory: %v", files)
	}
	// The marker holds the layout, so a later init needs no flag.
	if code, _ := runCLI(t, "init"); code != 0 {
		t.Fatalf("init on a by-host directory: exit %d", code)
	}
	if after := dirSnapshot(t, r.root); !reflect.DeepEqual(after, files) {
		t.Fatalf("a second init changed the directory:\n%v\n%v", files, after)
	}

	// Each machine must use one layout: the flag cannot change it later.
	flat := useMemRepo(t, "flat-repo")
	if code, _ := runCLI(t, "init"); code != 0 {
		t.Fatalf("init: exit %d", code)
	}
	code, _, errText := runCLIErr(t, "init", "--by-host")
	if code != 1 || !strings.Contains(errText, "--by-host") {
		t.Fatalf("--by-host on a directory without it: exit %d, %q", code, errText)
	}
	if cfg, err := readMemDirConfig(flat.root); err != nil || cfg.ByHost {
		t.Fatalf("the marker changed: %+v err=%v", cfg, err)
	}
}

func TestMemDirVerbsRefuse(t *testing.T) {
	r := useMemRepo(t, "refuse-repo")
	for _, verb := range []string{"save", "load"} {
		code, _, errText := runCLIErr(t, verb)
		if code != 1 || !strings.Contains(errText, "memstate init") {
			t.Errorf("%s with no memory directory: exit %d, %q", verb, code, errText)
		}
	}
	for name, c := range map[string]struct {
		args []string
		code int
		text string
	}{
		"shared scope":     {[]string{"init", "--shared"}, 1, "shared scope"},
		"reserved project": {[]string{"init", "--project", "_shared"}, 1, "reserved"},
		"positional":       {[]string{"init", "extra"}, 2, "usage"},
		"unknown flag":     {[]string{"save", "--stage"}, 2, "usage"},
	} {
		code, _, errText := runCLIErr(t, c.args...)
		if code != c.code || !strings.Contains(errText, c.text) {
			t.Errorf("%s: exit %d, %q", name, code, errText)
		}
	}
	if _, err := os.Stat(r.root); !os.IsNotExist(err) {
		t.Fatalf("a refused verb made the memory directory: %v", err)
	}

	// The memory directory belongs to a repository.
	outside := t.TempDir()
	t.Chdir(outside)
	code, _, errText := runCLIErr(t, "init")
	if code != 1 || !strings.Contains(errText, "git repository") {
		t.Fatalf("init outside a repository: exit %d, %q", code, errText)
	}
	if _, err := os.Stat(filepath.Join(outside, memDirName)); !os.IsNotExist(err) {
		t.Fatalf("init outside a repository made a directory: %v", err)
	}
}

func TestLoadVerbNamesABadFile(t *testing.T) {
	r := useMemRepo(t, "bad-file-repo")
	seedMemory(t, r.db, "bad_file_repo", "notes.a", "text")
	if code, _ := runCLI(t, "init"); code != 0 {
		t.Fatalf("init: exit %d", code)
	}
	path := filepath.Join(r.root, "notes", "a.md")
	if err := os.WriteFile(path, []byte("<<<<<<< HEAD\ntext\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, verb := range []string{"load", "save"} {
		code, _, errText := runCLIErr(t, verb)
		if code != 1 || !strings.Contains(errText, "notes/a.md") {
			t.Errorf("%s: exit %d, %q", verb, code, errText)
		}
	}
}
