package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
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
	// The git commands of the test and of the verbs must not read the
	// config of the developer: a global core.hooksPath or an ignore file
	// changes them.
	// The default global ignore file (~/.config/git/ignore) is read without
	// a config entry, so the config names an empty one.
	empty := filepath.Join(t.TempDir(), "gitconfig")
	noIgnore := filepath.Join(t.TempDir(), "ignore")
	if err := os.WriteFile(noIgnore, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(empty, []byte("[core]\n\texcludesFile = "+filepath.ToSlash(noIgnore)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", empty)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	// A test that runs below a git hook gets the variables of that hook,
	// and git would then work on the repository of the developer.
	for _, name := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_PREFIX", "GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY"} {
		t.Setenv(name, "") // the test then restores the value
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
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

// gitOut runs git in the repository of r and gives its output.
func (r *memRepo) gitOut(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", filepath.Dir(r.root)}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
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
	for _, rel := range []string{memDirMarker, memDirAttributes, "alpha/decisions/use_wal.md", "alpha/todo/ship.md"} {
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
	if code != 0 || !strings.Contains(out, "load demo_repo: 0 new, 0 updated, 0 deleted, 2 unchanged") || strings.Contains(out, "save demo_repo") {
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
	if code, out = runCLI(t, "load"); code != 0 || !strings.Contains(out, "load demo_repo: 3 new") || strings.Contains(out, "not in the store") {
		t.Fatalf("load: exit %d\n%s", code, out)
	}
	if got := liveKeypaths(t, other, "demo_repo"); !reflect.DeepEqual(got, []string{"decisions.use_wal", "notes.a", "todo.ship"}) {
		t.Fatalf("the second store: %v", got)
	}
	// The files hold no vector: this machine makes its own, one time.
	if r.backfills != 1 {
		t.Fatalf("backfill after a load that restored memories: %d calls", r.backfills)
	}
	// A memory that is equal in the file and in the store is "unchanged".
	// It is not "kept (local newer)", which is for a store that wins.
	if code, out = runCLI(t, "load"); code != 0 || !strings.Contains(out, "load demo_repo: 0 new, 0 updated, 0 deleted, 3 unchanged") || r.backfills != 1 {
		t.Fatalf("second load: exit %d, %d backfills\n%s", code, r.backfills, out)
	}
	// --project names the project when the directory name gives another.
	if code, out = runCLI(t, "load", "--project", "renamed_clone"); code != 0 || !strings.Contains(out, "load renamed_clone: 3 new") {
		t.Fatalf("load --project: exit %d\n%s", code, out)
	}
}

// A directory of format 1 refuses save and load and names init, and init
// converts it: the old rule (the newest file wins) one last time, then the
// files of format 2 below the host directory of this machine.
func TestInitConvertsFormat1(t *testing.T) {
	r := useMemRepo(t, "old-repo")
	seedMemory(t, r.db, "old_repo", "notes.local", "only here")
	if err := writeMemDirConfig(r.root, memDirConfig{Format: memDirFormat, FormatVersion: memDirFormatOld}); err != nil {
		t.Fatal(err)
	}
	old := "---\nkeypath: \"decisions.use_wal\"\nupdated: \"2026-12-08T14:03:22Z\"\n---\nWAL\n"
	if err := os.MkdirAll(filepath.Join(r.root, "decisions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.root, "decisions", "use_wal.md"), []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, verb := range []string{"save", "load"} {
		if code, _, errText := runCLIErr(t, verb); code != 1 || !strings.Contains(errText, "memstate init") {
			t.Fatalf("%s on format 1: exit %d, %q", verb, code, errText)
		}
	}
	code, out, errText := runCLIErr(t, "init")
	if code != 0 || !strings.Contains(out, "convert to format 2") || !strings.Contains(out, "save old_repo: 2 added") {
		t.Fatalf("init: exit %d\n%s\n%s", code, out, errText)
	}
	files := dirSnapshot(t, r.root)
	if _, ok := files["decisions/use_wal.md"]; ok || files["alpha/decisions/use_wal.md"] == "" || files["alpha/notes/local.md"] == "" {
		t.Fatalf("files after the conversion: %v", files)
	}
	if cfg, err := readMemDirConfig(r.root); err != nil || cfg.FormatVersion != memDirFormatVersion {
		t.Fatalf("marker: %+v err=%v", cfg, err)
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
	path := filepath.Join(r.root, "alpha", "notes", "a.md")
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

func TestInitHooksWritesTheGitConfig(t *testing.T) {
	r := useMemRepo(t, "hooks-repo")
	seedMemory(t, r.db, "hooks_repo", "notes.a", "text")
	prev := hookExecutable
	hookExecutable = func() (string, error) { return "/opt/it's here/memstated", nil }
	t.Cleanup(func() { hookExecutable = prev })
	hookFiles := func() []string {
		entries, err := os.ReadDir(filepath.Join(filepath.Dir(r.root), ".git", "hooks"))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		return names
	}
	before := hookFiles()

	code, out, errText := runCLIErr(t, "init", "--hooks")
	if code == 1 && strings.Contains(errText, "does not run hooks from its config") {
		t.Skip("this git has no config hooks")
	}
	if code != 0 || !strings.Contains(out, "pre-commit") {
		t.Fatalf("init --hooks: exit %d\n%s\n%s", code, out, errText)
	}
	check := func(project string) {
		t.Helper()
		suffix := ""
		if project != "" {
			suffix = " --project '" + project + "'"
		}
		const exe = `'/opt/it'\''s here/memstated'`
		for key, want := range map[string]string{
			"hook.memstate-save.event":    "pre-commit",
			"hook.memstate-save.command":  exe + " save --git-hook" + suffix,
			"hook.memstate-load.event":    "post-merge\npost-checkout\npost-rewrite",
			"hook.memstate-load.command":  exe + " load --git-hook" + suffix,
			"hook.memstate-index.event":   "post-commit",
			"hook.memstate-index.command": "git reset -q -- .memstate",
		} {
			if got := r.gitOut(t, "config", "--local", "--get-all", key); got != want {
				t.Errorf("%s:\n got %q\nwant %q", key, got, want)
			}
		}
	}
	check("")
	// git runs the hooks for their events.
	if got := r.gitOut(t, "hook", "list", "post-checkout"); !strings.Contains(got, hookLoadName) {
		t.Fatalf("git hook list post-checkout: %q", got)
	}
	// A second init leaves one entry for each event, and a project that
	// the user names goes into the commands.
	if code, _ := runCLI(t, "init", "--hooks", "--project", "other_name"); code != 0 {
		t.Fatalf("second init --hooks: exit %d", code)
	}
	check("other_name")
	// No hook file: a hook of another tool, or a hook manager, stays as it is.
	if after := hookFiles(); !reflect.DeepEqual(after, before) {
		t.Fatalf("init --hooks changed the hook files: %v, was %v", after, before)
	}
}

func TestInitHooksOnAGitWithoutConfigHooks(t *testing.T) {
	r := useMemRepo(t, "old-git-repo")
	prev := gitHookNames
	gitHookNames = func(string, string) ([]string, error) { return nil, os.ErrNotExist }
	t.Cleanup(func() { gitHookNames = prev })
	code, _, errText := runCLIErr(t, "init", "--hooks")
	if code != 1 || !strings.Contains(errText, "save --git-hook") || !strings.Contains(errText, "load --git-hook") || !strings.Contains(errText, "git reset -q -- .memstate") {
		t.Fatalf("init --hooks: exit %d, %q", code, errText)
	}
	out, err := exec.Command("git", "-C", filepath.Dir(r.root), "config", "--local", "--get-regexp", `^hook\.`).CombinedOutput()
	if err == nil || len(out) != 0 {
		t.Fatalf("the config must hold no hook entry: %s", out)
	}
	// The directory itself is made: only the hooks are missing.
	if _, err := readMemDirConfig(r.root); err != nil {
		t.Fatalf("the memory directory: %v", err)
	}
}

func TestSaveGitHookStagesTheDirectory(t *testing.T) {
	r := useMemRepo(t, "stage-repo")
	seedMemory(t, r.db, "stage_repo", "notes.a", "text")
	if code, _ := runCLI(t, "init"); code != 0 {
		t.Fatalf("init: exit %d", code)
	}
	if staged := r.gitOut(t, "diff", "--cached", "--name-only"); staged != "" {
		t.Fatalf("init and save must not stage: %q", staged)
	}
	code, out, errText := runCLIErr(t, "save", "--git-hook")
	if code != 0 || out != "" || errText != "" {
		t.Fatalf("save --git-hook with no change must print nothing: exit %d, %q, %q", code, out, errText)
	}
	want := ".memstate/.gitattributes\n.memstate/alpha/notes/a.md\n.memstate/memstate.json"
	if staged := r.gitOut(t, "diff", "--cached", "--name-only"); staged != want {
		t.Fatalf("staged:\n%s\nwant:\n%s", staged, want)
	}
	seedMemory(t, r.db, "stage_repo", "notes.b", "more")
	code, out, _ = runCLIErr(t, "save", "--git-hook")
	if code != 0 || !strings.Contains(out, "memstate save stage_repo: 1 added") {
		t.Fatalf("save --git-hook with a change: exit %d, %q", code, out)
	}
	if staged := r.gitOut(t, "diff", "--cached", "--name-only"); !strings.Contains(staged, ".memstate/alpha/notes/b.md") {
		t.Fatalf("the new file is not staged: %q", staged)
	}

	// A directory that git ignores stays on this machine.
	ignored := useMemRepo(t, "ignore-repo")
	if err := os.WriteFile(filepath.Join(filepath.Dir(ignored.root), ".gitignore"), []byte(".memstate/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	seedMemory(t, ignored.db, "ignore_repo", "notes.a", "text")
	if code, _ := runCLI(t, "init"); code != 0 {
		t.Fatalf("init: exit %d", code)
	}
	code, _, errText = runCLIErr(t, "save", "--git-hook")
	if code != 0 || errText != "" {
		t.Fatalf("save --git-hook in an ignored directory: exit %d, %q", code, errText)
	}
	if staged := ignored.gitOut(t, "diff", "--cached", "--name-only"); staged != "" {
		t.Fatalf("an ignored directory was staged: %q", staged)
	}
}

// TestPathCommitLeavesTheIndexClean runs the hooks of init in a real git.
// git commit <path> gives the pre-commit hook a temporary index, so the
// memory file that the hook stages goes into the commit and not into the
// index of the clone. The post-commit hook must correct the index.
func TestPathCommitLeavesTheIndexClean(t *testing.T) {
	bin := buildDaemon(t)
	r := useMemRepo(t, "path-commit-repo")
	// The hooks run the binary, which must not read the settings of the
	// developer.
	t.Setenv("MEMSTATE_CONFIG", "off")
	for _, name := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(name, "test")
	}
	for _, name := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(name, "test@example.invalid")
	}
	prev := hookExecutable
	hookExecutable = func() (string, error) { return bin, nil }
	t.Cleanup(func() { hookExecutable = prev })

	seedMemory(t, r.db, "path_commit_repo", "notes.a", "first")
	code, out, errText := runCLIErr(t, "init", "--hooks")
	if code == 1 && strings.Contains(errText, "does not run hooks from its config") {
		t.Skip("this git has no config hooks")
	}
	if code != 0 {
		t.Fatalf("init --hooks: exit %d\n%s\n%s", code, out, errText)
	}
	readme := filepath.Join(filepath.Dir(r.root), "README.md")
	if err := os.WriteFile(readme, []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.gitOut(t, "add", "README.md")
	r.gitOut(t, "commit", "-q", "-m", "first")

	seedMemory(t, r.db, "path_commit_repo", "notes.b", "second")
	if err := os.WriteFile(readme, []byte("a\nb\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.gitOut(t, "commit", "-q", "README.md", "-m", "path commit")
	if files := r.gitOut(t, "show", "--name-only", "--format=", "HEAD"); !strings.Contains(files, "/notes/b.md") {
		t.Fatalf("the commit does not hold the new memory file:\n%s", files)
	}
	if status := r.gitOut(t, "status", "--porcelain"); status != "" {
		t.Fatalf("git status after a path commit:\n%s", status)
	}
}

// A hook must not stop a commit, a merge or a checkout, and it must not
// make a project.
func TestGitHookModeNeverStopsGit(t *testing.T) {
	r := useMemRepo(t, "quiet-repo")
	// A branch from before "memstate init" has no memory directory.
	for _, verb := range []string{"save", "load"} {
		code, out, errText := runCLIErr(t, verb, "--git-hook", "abc", "def", "1")
		if code != 0 || out != "" || errText != "" {
			t.Errorf("%s --git-hook with no memory directory: exit %d, %q, %q", verb, code, out, errText)
		}
	}
	seedMemory(t, r.db, "quiet_repo", "notes.a", "text")
	if code, _ := runCLI(t, "init"); code != 0 {
		t.Fatalf("init: exit %d", code)
	}
	// git gives the arguments of the event to the command.
	code, out, errText := runCLIErr(t, "load", "--git-hook", "abc", "def", "1")
	if code != 0 || out != "" || errText != "" {
		t.Fatalf("load --git-hook with no change: exit %d, %q, %q", code, out, errText)
	}

	// A store that does not hold the project: "git worktree add" in a
	// directory with another name.
	other := filepath.Join(t.TempDir(), "other.db")
	t.Setenv("MEMSTATE_DB", other)
	code, _, errText = runCLIErr(t, "load", "--git-hook")
	if code != 0 || !strings.Contains(errText, "has no project quiet_repo") {
		t.Fatalf("load --git-hook into a store with no project: exit %d, %q", code, errText)
	}
	s, err := OpenStore(other)
	if err != nil {
		t.Fatal(err)
	}
	projects, err := s.ListProjects()
	s.Close()
	if err != nil || len(projects) != 0 {
		t.Fatalf("the hook made a project: %+v err=%v", projects, err)
	}
	if r.backfills != 0 {
		t.Fatalf("the hook ran the backfill %d times", r.backfills)
	}
	t.Setenv("MEMSTATE_DB", r.db)

	// A new repository: no memory in the store and no memory file. The load
	// has nothing to say, and the save stages the marker files.
	fresh := useMemRepo(t, "fresh-repo")
	if code, _ := runCLI(t, "init"); code != 0 {
		t.Fatalf("init: exit %d", code)
	}
	for _, verb := range []string{"load", "save"} {
		code, out, errText := runCLIErr(t, verb, "--git-hook")
		if code != 0 || out != "" || errText != "" {
			t.Errorf("%s --git-hook in a new repository: exit %d, %q, %q", verb, code, out, errText)
		}
	}
	if got := liveKeypaths(t, fresh.db, "fresh_repo"); len(got) != 0 {
		t.Fatalf("the hooks of a new repository made memories: %v", got)
	}
	if staged := fresh.gitOut(t, "diff", "--cached", "--name-only"); staged != ".memstate/.gitattributes\n.memstate/memstate.json" {
		t.Fatalf("staged in a new repository: %q", staged)
	}
	t.Chdir(filepath.Dir(r.root))
	t.Setenv("MEMSTATE_DB", r.db)

	// A file that the verbs cannot read: the error is printed, git goes on,
	// and the save stages nothing.
	if err := os.WriteFile(filepath.Join(r.root, "alpha", "notes", "a.md"), []byte("<<<<<<< HEAD\ntext\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, verb := range []string{"save", "load"} {
		code, _, errText := runCLIErr(t, verb, "--git-hook")
		if code != 0 || !strings.Contains(errText, "notes/a.md") {
			t.Errorf("%s --git-hook with a bad file: exit %d, %q", verb, code, errText)
		}
	}
	if staged := r.gitOut(t, "diff", "--cached", "--name-only"); staged != "" {
		t.Fatalf("a failed save staged files: %q", staged)
	}
}

// useGitHome gives git a new home directory with no config and no ignore
// file, and gives its path.
func useGitHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "") // the test then restores the value
	if err := os.Unsetenv("XDG_CONFIG_HOME"); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(home, ".gitconfig")
	if err := os.WriteFile(config, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	return home
}

func readText(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const ignoreLines = "# memstate: a repository shares .memstate/ only when its .gitignore has !.memstate/\n.memstate/\n"

func TestGitignoreVerb(t *testing.T) {
	home := useGitHome(t)
	prev := promptTerminal
	t.Cleanup(func() { promptTerminal = prev })
	promptTerminal = func() bool { return false }
	def := filepath.Join(home, ".config", "git", "ignore")

	// Without a terminal, --ask changes nothing and says how to make the change.
	code, out := runCLI(t, "gitignore", "--ask")
	if code != 0 || !strings.Contains(out, "run: memstate gitignore") {
		t.Fatalf("--ask without a terminal: exit %d, %q", code, out)
	}
	if _, err := os.Stat(def); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("--ask without a terminal made %s: %v", def, err)
	}

	// The default file of git gets the line, and git then ignores the directory.
	code, out = runCLI(t, "gitignore")
	if code != 0 || !strings.Contains(out, "Added .memstate/ to "+def) {
		t.Fatalf("gitignore: exit %d, %q", code, out)
	}
	if got := readText(t, def); got != ignoreLines {
		t.Fatalf("%s:\n%q\nwant\n%q", def, got, ignoreLines)
	}
	// A second run, with or without --ask, changes nothing.
	for _, args := range [][]string{{"gitignore"}, {"gitignore", "--ask"}} {
		code, out = runCLI(t, args...)
		if code != 0 || !strings.Contains(out, "already") {
			t.Fatalf("%v again: exit %d, %q", args, code, out)
		}
	}
	if got := readText(t, def); got != ignoreLines {
		t.Fatalf("a second run changed %s:\n%q", def, got)
	}

	// A repository opts in with a rule of its own, which overrides the
	// global rule.
	repo := filepath.Join(t.TempDir(), "repo")
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	if err := os.Mkdir(filepath.Join(repo, ".memstate"), 0o755); err != nil {
		t.Fatal(err)
	}
	if rule, err := memDirIgnoreRule(repo); err != nil || rule != def+":2:.memstate/" {
		t.Fatalf("rule before the opt-in: %q, %v", rule, err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("!.memstate/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if rule, err := memDirIgnoreRule(repo); err != nil || rule != "" {
		t.Fatalf("rule after the opt-in: %q, %v", rule, err)
	}
	if ignored, err := memDirIgnored(repo); err != nil || ignored {
		t.Fatalf("the hook must stage after the opt-in: ignored %v, %v", ignored, err)
	}
}

func TestGitignoreAsks(t *testing.T) {
	prev, prevIn := promptTerminal, cliIn
	t.Cleanup(func() { promptTerminal, cliIn = prev, prevIn })
	promptTerminal = func() bool { return true }
	for _, c := range []struct {
		answer string
		write  bool
	}{{"\n", true}, {"y\n", true}, {"Yes\n", true}, {"n\n", false}, {"no\n", false}, {"", false}} {
		home := useGitHome(t)
		def := filepath.Join(home, ".config", "git", "ignore")
		cliIn = strings.NewReader(c.answer)
		code, out := runCLI(t, "gitignore", "--ask")
		if code != 0 || !strings.Contains(out, "Add .memstate/ to the global git ignore file "+def+"?") {
			t.Fatalf("answer %q: exit %d, %q", c.answer, code, out)
		}
		_, err := os.Stat(def)
		if wrote := err == nil; wrote != c.write {
			t.Fatalf("answer %q: wrote %v, want %v\n%s", c.answer, wrote, c.write, out)
		}
	}
}

// When git does not read the file that the verb wrote, the verb says so.
func TestGitignoreChecksWithGit(t *testing.T) {
	useGitHome(t)
	other := filepath.Join(t.TempDir(), "not-read-by-git")
	prev := ignoreFileOfGit
	ignoreFileOfGit = func() (string, error) { return other, nil }
	t.Cleanup(func() { ignoreFileOfGit = prev })
	code, out, errText := runCLIErr(t, "gitignore")
	if code != 1 || !strings.Contains(errText, "git still does not ignore it") {
		t.Fatalf("exit %d, %q, %q", code, out, errText)
	}
}

func TestGitignoreUsesTheFileOfGit(t *testing.T) {
	// core.excludesFile names the file, with a "~" that git expands. The
	// file has no line end at its end.
	home := useGitHome(t)
	if out, err := exec.Command("git", "config", "--global", "core.excludesFile", "~/my-ignore").CombinedOutput(); err != nil {
		t.Fatalf("git config: %v\n%s", err, out)
	}
	custom := filepath.Join(home, "my-ignore")
	if err := os.WriteFile(custom, []byte("*.log"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := runCLI(t, "gitignore"); code != 0 {
		t.Fatalf("gitignore with core.excludesFile: exit %d, %q", code, out)
	}
	if got := readText(t, custom); got != "*.log\n"+ignoreLines {
		t.Fatalf("%s:\n%q", custom, got)
	}
	if _, err := os.Stat(filepath.Join(home, ".config", "git", "ignore")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the default file must stay absent: %v", err)
	}

	// XDG_CONFIG_HOME names the directory of the default file.
	useGitHome(t)
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	if code, out := runCLI(t, "gitignore"); code != 0 {
		t.Fatalf("gitignore with XDG_CONFIG_HOME: exit %d, %q", code, out)
	}
	if got := readText(t, filepath.Join(xdg, "git", "ignore")); got != ignoreLines {
		t.Fatalf("XDG file: %q", got)
	}

	// A rule in another form counts: the file does not change.
	home = useGitHome(t)
	def := filepath.Join(home, ".config", "git", "ignore")
	if err := os.MkdirAll(filepath.Dir(def), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(def, []byte(".memstate\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := runCLI(t, "gitignore"); code != 0 || !strings.Contains(out, "already") {
		t.Fatalf("an existing rule: exit %d, %q", code, out)
	}
	if got := readText(t, def); got != ".memstate\n" {
		t.Fatalf("an existing rule changed the file: %q", got)
	}

	// A file that is a link stays a link (a dotfile manager makes such links).
	if runtime.GOOS == "windows" {
		return
	}
	home = useGitHome(t)
	target := filepath.Join(t.TempDir(), "dotfiles-ignore")
	if err := os.WriteFile(target, []byte("*.tmp\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, ".config", "git", "ignore")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if code, out := runCLI(t, "gitignore"); code != 0 {
		t.Fatalf("gitignore through a link: exit %d, %q", code, out)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the link was replaced: %v, %v", fi, err)
	}
	if got := readText(t, target); got != "*.tmp\n"+ignoreLines {
		t.Fatalf("the target of the link: %q", got)
	}
}

func TestInitSaysHowToShare(t *testing.T) {
	useMemRepo(t, "share-repo")
	code, out := runCLI(t, "init")
	if code != 0 || !strings.Contains(out, "Commit .memstate/ to share") || !strings.Contains(out, "run: memstate gitignore") {
		t.Fatalf("init in a repository that does not ignore .memstate/: exit %d\n%s", code, out)
	}
	r := useMemRepo(t, "private-repo")
	gitignore := filepath.Join(filepath.Dir(r.root), ".gitignore")
	if err := os.WriteFile(gitignore, []byte(".memstate/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out = runCLI(t, "init")
	if code != 0 || !strings.Contains(out, "git ignores .memstate/ (.gitignore:1:.memstate/)") || !strings.Contains(out, "add the line !.memstate/") {
		t.Fatalf("init in a repository that ignores .memstate/: exit %d\n%s", code, out)
	}
	// The opt-in line makes the directory shared again.
	if err := os.WriteFile(gitignore, []byte(".memstate/\n!.memstate/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out = runCLI(t, "init"); code != 0 || !strings.Contains(out, "Commit .memstate/ to share") {
		t.Fatalf("init after the opt-in: exit %d\n%s", code, out)
	}
}

// After "memstate join SRC DST" the store holds a deletion of each keypath
// of SRC. A save of the memory directory of SRC would write those
// deletions to files, and each other machine would delete the memories on
// its next load, also when it does not have the moved copies in DST. So
// the memory directory verbs refuse a joined project on this machine, in
// each mode and also after a write revives SRC.
func TestMemDirVerbsRefuseAJoinedProject(t *testing.T) {
	r := useMemRepo(t, "src-repo")
	seedMemory(t, r.db, "src_repo", "notes.a", "moved")
	seedMemory(t, r.db, "src_repo", "notes.b", "moved too")
	seedMemory(t, r.db, "dst", "notes.c", "already here")
	if code, out := runCLI(t, "init"); code != 0 {
		t.Fatalf("init: exit %d\n%s", code, out)
	}
	files := dirSnapshot(t, r.root)
	if code, out := runCLI(t, "join", "src_repo", "dst", "--yes"); code != 0 {
		t.Fatalf("join: exit %d\n%s", code, out)
	}
	check := func(when string) {
		t.Helper()
		for _, args := range [][]string{{"save"}, {"load"}, {"init"}, {"merge"}, {"merge", "--json"}} {
			code, _, errText := runCLIErr(t, args...)
			if code != 1 || !strings.Contains(errText, "joined into dst") {
				t.Errorf("%s, %s: exit %d, %q", when, args[0], code, errText)
			}
		}
		for _, verb := range []string{"save", "load"} {
			code, out, errText := runCLIErr(t, verb, "--git-hook")
			if code != 0 || out != "" || !strings.Contains(errText, "joined into dst") {
				t.Errorf("%s, %s --git-hook: exit %d, %q, %q", when, verb, code, out, errText)
			}
		}
		if after := dirSnapshot(t, r.root); !reflect.DeepEqual(after, files) {
			t.Fatalf("%s: the directory changed:\n%v\n%v", when, files, after)
		}
		if got := liveKeypaths(t, r.db, "src_repo"); len(got) > 1 {
			t.Fatalf("%s: a verb brought the joined memories back: %v", when, got)
		}
	}
	if _, _, errText := runCLIErr(t, "save"); !strings.Contains(errText, "memstate init --hooks --project dst") {
		t.Errorf("the refusal does not name the way to sync dst: %q", errText)
	}
	check("after the join")
	// A session in the directory of SRC writes, and the write revives SRC.
	seedMemory(t, r.db, "src_repo", "notes.later", "new")
	check("after a write revived the project")
	if got := liveKeypaths(t, r.db, "dst"); !reflect.DeepEqual(got, []string{"notes.a", "notes.b", "notes.c"}) {
		t.Fatalf("dst: %v", got)
	}
}

// The refusal of a joined project names "memstate init --hooks --project
// DST" for a clone that holds the memories of DST. That clone has the files
// of SRC, and a conflict of the join kept the version of DST: after the
// init the store keeps that version and the files hold it.
func TestAJoinedCloneSyncsTheProjectOfTheJoin(t *testing.T) {
	r := useMemRepo(t, "src-repo")
	seedMemory(t, r.db, "src_repo", "notes.a", "src version")
	seedMemory(t, r.db, "src_repo", "notes.b", "moved")
	if code, out := runCLI(t, "init"); code != 0 {
		t.Fatalf("init: exit %d\n%s", code, out)
	}
	time.Sleep(1100 * time.Millisecond) // format 1 compares times in seconds
	seedMemory(t, r.db, "dst", "notes.a", "dst version")
	if code, out := runCLI(t, "join", "src_repo", "dst", "--yes", "--newest"); code != 0 {
		t.Fatalf("join: exit %d\n%s", code, out)
	}
	code, out, errText := runCLIErr(t, "init", "--hooks", "--project", "dst")
	if code == 1 && strings.Contains(errText, "does not run hooks from its config") {
		t.Skip("this git has no config hooks")
	}
	if code != 0 {
		t.Fatalf("init --hooks --project dst: exit %d\n%s\n%s", code, out, errText)
	}
	if got := r.gitOut(t, "config", "--local", "--get-all", "hook.memstate-save.command"); !strings.HasSuffix(got, " save --git-hook --project 'dst'") {
		t.Fatalf("save hook: %q", got)
	}
	for _, args := range [][]string{{"save", "--project", "dst"}, {"load", "--project", "dst"}, {"load", "--git-hook", "--project", "dst"}} {
		if code, _, errText := runCLIErr(t, args...); code != 0 || strings.Contains(errText, "joined") {
			t.Fatalf("%v: exit %d, %q", args, code, errText)
		}
	}
	s, err := OpenStore(r.db)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if m, err := s.GetLatest("dst", "notes.a"); err != nil || m == nil || m.Content != "dst version" {
		t.Fatalf("dst notes.a: %+v, %v", m, err)
	}
	if got := liveKeypaths(t, r.db, "dst"); !reflect.DeepEqual(got, []string{"notes.a", "notes.b"}) {
		t.Fatalf("dst: %v", got)
	}
	var dstFile bool
	err = filepath.WalkDir(r.root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".md") {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if strings.Contains(string(b), "src version") {
			t.Errorf("%s holds the version of SRC", p)
		}
		dstFile = dstFile || strings.Contains(string(b), "dst version")
		return nil
	})
	if err != nil || !dstFile {
		t.Fatalf("no file holds the version of dst: %v", err)
	}
}
