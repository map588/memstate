package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// The verbs init, save and load move the memories of one project between
// the store and the memory directory of the repository (memdir.go). They
// open SQLite directly, as export and import do, so they work with and
// without a daemon.

// maxListed is the number of names that a report line gives before it
// counts the rest.
const maxListed = 8

// memDirTarget gives the project and the path of the memory directory for
// the working directory. The shared scope holds facts of the user and of
// the machine, and never goes into a repository.
func memDirTarget(o cliOpts) (project, root string, err error) {
	if o.shared {
		return "", "", errors.New("the shared scope does not go into a repository")
	}
	if project, err = resolveCLIProject(o); err != nil {
		return "", "", err
	}
	if strings.HasPrefix(project, "_") {
		return "", "", fmt.Errorf("the project %q is reserved and does not go into a repository", project)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", "", err
	}
	repo, ok := repoRoot(cwd)
	if !ok {
		return "", "", errors.New("the working directory is not in a git repository")
	}
	return project, filepath.Join(repo, memDirName), nil
}

// openMemDirCLI opens the memory directory of the working directory and
// the store. The caller closes the store.
func openMemDirCLI(o cliOpts) (*memDir, *Store, string, error) {
	project, root, err := memDirTarget(o)
	if err != nil {
		return nil, nil, "", err
	}
	cfg, err := readMemDirConfig(root)
	if errors.Is(err, errNoMemDir) {
		return nil, nil, "", fmt.Errorf("%w at %s; run \"memstate init\"", errNoMemDir, root)
	}
	if err != nil {
		return nil, nil, "", err
	}
	store, dbPath, err := openStoreCLI(o.db)
	if err != nil {
		return nil, nil, "", err
	}
	d, err := func() (*memDir, error) {
		if err := checkNotJoined(store, project); err != nil {
			return nil, err
		}
		keyDir := memKeyDir(dbPath)
		if err := checkMemDirKey(keyDir, root, cfg); err != nil {
			return nil, err
		}
		d, err := openMemDir(root, keyDir)
		return d, noKeyHelp(err)
	}()
	if err != nil {
		store.Close()
		return nil, nil, "", err
	}
	return d, store, project, nil
}

// checkMemDirKey compares the marker of a memory directory with the key id
// that the clone records (cloneKeyID), before any write. memstate.json is plain text in git: a person without the key can
// remove the encryption block and add plain files, and memstate must then
// not read those files or write the memories in plain text. The first use
// of an encrypted directory records its key id.
func checkMemDirKey(keyDir, root string, cfg memDirConfig) error {
	repo := filepath.Dir(root)
	want, err := cloneKeyID(repo)
	if err != nil {
		return err
	}
	switch {
	case cfg.Encryption == nil && want == "":
		return nil
	case cfg.Encryption == nil:
		return fmt.Errorf("%s names no key, but this clone encrypts its memory directory with the key %s. "+
			"Someone changed %s: memstate does not read or write plain memory files in this clone. "+
			"Restore the file from git history",
			filepath.Join(root, memDirMarker), want, memDirMarker)
	case want != "" && want != cfg.Encryption.KeyID:
		return fmt.Errorf("%s names the key %s, but this clone encrypts its memory directory with the key %s. "+
			"Restore the file from git history",
			filepath.Join(root, memDirMarker), cfg.Encryption.KeyID, want)
	case want == "":
		if _, err := loadMemKey(keyDir, cfg.Encryption.KeyID); err != nil {
			return noKeyHelp(err)
		}
		return setCloneKeyID(repo, cfg.Encryption.KeyID)
	}
	return nil
}

// noMemDirHelp is the error for a clone that records a key and has no
// memory directory: a plain directory must not take the place of the
// encrypted one without a person who says so.
func noMemDirHelp(root, id string) string {
	return fmt.Sprintf("this clone encrypts its memory directory with the key %s, and %s has no memory directory. "+
		"Pull the directory from git. To start again with a new key, run \"memstate repo-key --forget\", then \"memstate repo-key --new\"",
		id, filepath.Dir(root))
}

// noKeyHelp adds the way to get the key to an errNoMemKey.
func noKeyHelp(err error) error {
	if !errors.Is(err, errNoMemKey) {
		return err
	}
	return fmt.Errorf("%w for the encrypted memory directory. On a machine that has the key, run \"memstate repo-key --get\" in this repository. "+
		"Then run \"memstate repo-key --set\" here and paste the key", err)
}

// cliInit makes the memory directory of the repository, then loads (which
// saves first). On a clone that holds the directory already it makes
// nothing and brings the memories into the store. A directory of format 1
// is converted to format 2.
func cliInit(args []string) int {
	flags, o := newVerbFlags("init")
	hooks := flags.Bool("hooks", false, "add git hooks to this clone: save before a commit, load after a merge, a checkout and a rebase")
	pos, err := parseInterspersed(flags, args)
	if err != nil || len(pos) != 0 {
		return cliUsage("init [--hooks] [--project ID]")
	}
	project, root, err := memDirTarget(*o)
	if err != nil {
		return cliFail("%v", err)
	}
	store, dbPath, err := openStoreCLI(o.db)
	if err != nil {
		return cliFail("%v", err)
	}
	defer store.Close()
	if err := checkNotJoined(store, project); err != nil {
		return cliFail("%v", err)
	}
	keyDir := memKeyDir(dbPath)
	cfg, err := readMemDirConfig(root)
	if err == nil {
		if err := checkMemDirKey(keyDir, root, cfg); err != nil {
			return cliFail("%v", err)
		}
	} else if id, kerr := cloneKeyID(filepath.Dir(root)); kerr != nil {
		return cliFail("%v", kerr)
	} else if id != "" && errors.Is(err, errNoMemDir) {
		return cliFail("%s", noMemDirHelp(root, id))
	}
	switch {
	case errors.Is(err, errNoMemDir):
		cfg = memDirConfig{Format: memDirFormat, FormatVersion: memDirFormatVersion}
		if err := writeMemDirConfig(root, cfg); err != nil {
			return cliFail("%v", err)
		}
	case err != nil:
		return cliFail("%v", err)
	case cfg.FormatVersion == memDirFormatOld:
		st, err := convertOldMemDir(root, memDirHost(), store, project)
		if st != nil {
			fmt.Fprint(cliOut, "convert to format 2, load of the old files: ")
			printMergeStats(cliOut, *st)
		}
		if err != nil {
			return cliFail("convert: %v", err)
		}
	}
	// Git with autocrlf changes the line ends of a text file on checkout.
	// A memory would then differ from the store on that machine.
	attributes := filepath.Join(root, memDirAttributes)
	if _, err := os.Stat(attributes); errors.Is(err, os.ErrNotExist) {
		text := "# Git must not change the line ends in a memory.\n*" + memFileExt + " -text\n"
		if cfg.Encryption != nil {
			text = "# An encrypted memory is binary.\n*" + memSealExt + " binary\n"
		}
		if err := writeFileAtomic(attributes, []byte(text)); err != nil {
			return cliFail("%v", err)
		}
	}
	d, err := openMemDir(root, keyDir)
	if err != nil {
		return cliFail("%v", noKeyHelp(err))
	}
	if code := runLoad(d, store, project, memRun{}); code != 0 {
		return code
	}
	fmt.Fprintf(cliOut, "\nmemory directory: %s (this machine writes below %s/)\n", root, d.host)
	fmt.Fprintf(cliOut, "It holds the text of each memory of the project %s.\n", project)
	switch rule, err := memDirIgnoreRule(filepath.Dir(root)); {
	case err != nil:
		fmt.Fprintf(cliErr, "memstate: %v\n", err)
	case rule != "":
		fmt.Fprintf(cliOut, "git ignores %s/ (%s), so the memories stay on this machine.\n"+
			"To share them through git, add the line !%s/ to the .gitignore of this repository and commit it.\n",
			memDirName, rule, memDirName)
	default:
		fmt.Fprintf(cliOut, "Commit %s/ to share the memories through git, or add it to .gitignore to keep them on this machine.\n"+
			"To keep the memory directory of each repository on this machine until the repository opts in, run: memstate gitignore\n",
			memDirName)
	}
	if *hooks {
		return initGitHooks(filepath.Dir(root), *o)
	}
	return 0
}

// cliSave writes the local changes of the store to the memory directory.
func cliSave(args []string) int {
	flags, o := newVerbFlags("save")
	gitHook := flags.Bool("git-hook", false, "run as a git hook: stage the directory, print only changes, never fail")
	pos, err := parseInterspersed(flags, args)
	// git gives a hook command the arguments of the event after its own.
	if err != nil || (len(pos) != 0 && !*gitHook) {
		return cliUsage("save [--project ID]")
	}
	d, store, project, err := openMemDirCLI(*o)
	if err != nil {
		if *gitHook {
			return hookError(err)
		}
		return cliFail("%v", err)
	}
	defer store.Close()
	code := runSave(d, store, project, memRun{hook: *gitHook})
	if !*gitHook {
		return code
	}
	if code == 0 {
		if err := stageMemDir(d.root); err != nil {
			return hookError(err)
		}
	}
	return 0
}

// cliLoad saves, then brings the merged state of the memory directory into
// the store.
func cliLoad(args []string) int {
	flags, o := newVerbFlags("load")
	gitHook := flags.Bool("git-hook", false, "run as a git hook: make no project, print only changes, never fail")
	pos, err := parseInterspersed(flags, args)
	// git gives a hook command the arguments of the event after its own.
	if err != nil || (len(pos) != 0 && !*gitHook) {
		return cliUsage("load [--project ID]")
	}
	d, store, project, err := openMemDirCLI(*o)
	if err != nil {
		if *gitHook {
			return hookError(err)
		}
		return cliFail("%v", err)
	}
	defer store.Close()
	if !*gitHook {
		return runLoad(d, store, project, memRun{})
	}
	// A hook must not make a project: a load in a clone that no project
	// matches yet would make one with a copy of each memory. Before
	// 2026-12-12 this was also the case for "git worktree add", which runs
	// the post-checkout hook in a directory with another name; repoName now
	// gives a worktree the project of its main repository.
	projects, err := store.ListProjects()
	if err != nil {
		return hookError(err)
	}
	if !slices.ContainsFunc(projects, func(p *Project) bool { return p.ID == project }) {
		files, err := d.read()
		if err != nil {
			return hookError(err)
		}
		// A new repository has no memory on each side: nothing to say.
		if len(files) == 0 {
			return 0
		}
		return hookError(fmt.Errorf("the store has no project %s, so the git hook loaded nothing. "+
			"To make the project from %s/, run \"memstate load\". "+
			"When the memories belong to a project with another name, run \"memstate init --hooks --project ID\"",
			project, memDirName))
	}
	runLoad(d, store, project, memRun{hook: true})
	return 0
}

// memRun holds how a save or a load runs.
type memRun struct {
	// hook is the run of a git hook. It prints only when something changed
	// or needs a decision, and each line starts with the program name,
	// because the lines are in the output of a git command.
	hook bool
}

func (r memRun) prefix() string {
	if r.hook {
		return "memstate "
	}
	return ""
}

// hookError ends a verb that runs as a git hook. A hook must not stop a
// commit, a merge or a checkout, so the exit code is 0 and the error goes
// to stderr. A branch from before "memstate init" has no memory directory:
// that is not an error.
func hookError(err error) int {
	if !errors.Is(err, errNoMemDir) {
		fmt.Fprintf(cliErr, "memstate: %v\n", err)
	}
	return 0
}

func runLoad(d *memDir, store *Store, project string, run memRun) int {
	st, err := d.load(store, project)
	// The save of a load reports only what it wrote: a file that is not
	// in the store is what the load is about to bring in.
	if st != nil && st.Saved != nil && saveNeedsReport(st.Saved) {
		saved := *st.Saved
		saved.NotInStore = nil
		fmt.Fprint(cliOut, run.prefix())
		printSaveStats(cliOut, project, &saved)
	}
	if st != nil && (!run.hook || st.Restored+st.Updated+st.Deleted+len(st.Renamed)+len(st.Relabeled)+len(st.SkippedPurged)+len(st.Conflicts)+len(st.Changed) > 0) {
		fmt.Fprintf(cliOut, "%sload %s: %d new, %d updated, %d deleted, %d unchanged\n", run.prefix(),
			project, st.Restored, st.Updated, st.Deleted, st.Unchanged)
		for _, r := range st.Renamed {
			fmt.Fprintf(cliOut, "  renamed %q to %q (unsafe characters in the keypath)\n", r.From, r.To)
		}
		for _, kp := range st.Relabeled {
			fmt.Fprintf(cliOut, "  converted the unsafe characters in a category or topic of %q\n", kp)
		}
		printNames(cliOut, "not loaded, purged here", st.SkippedPurged)
		printNames(cliOut, "conflict (changes that did not see each other), the store keeps its version (run \"memstate merge\")", st.Conflicts)
		printNames(cliOut, "not loaded, the store changed during the load (run \"memstate load\" again)", st.Changed)
	}
	if err != nil {
		return cliFail("load: %v", err)
	}
	// A memory file holds no vector. Each machine makes its own, with its
	// own model, for the memories that came in.
	if st.Restored+st.Updated > 0 {
		backfillAfterMerge(store)
	}
	return 0
}

func saveNeedsReport(st *SaveStats) bool {
	return st.changes()+len(st.PurgedKept) > 0
}

func runSave(d *memDir, store *Store, project string, run memRun) int {
	st, err := d.save(store, project)
	if st != nil && (!run.hook || saveNeedsReport(st) || len(st.NotInStore) > 0) {
		fmt.Fprint(cliOut, run.prefix())
		printSaveStats(cliOut, project, st)
	}
	if err != nil {
		return cliFail("save: %v", err)
	}
	return 0
}

func printSaveStats(w io.Writer, project string, st *SaveStats) {
	fmt.Fprintf(w, "save %s: %d added, %d updated, %d deleted, %d unchanged\n",
		project, st.Added, st.Updated, st.Deleted, st.Unchanged)
	printNames(w, "removed the file", st.Removed)
	printNames(w, "not in the store (run \"memstate load\")", st.NotInStore)
	printNames(w, "purged here, the file of another host stays", st.PurgedKept)
}

// printNames prints one report line with at most maxListed names. A name
// can come from a file of the repository, so it is printed quoted: it
// cannot put a control character on the terminal.
func printNames(w io.Writer, label string, names []string) {
	if len(names) == 0 {
		return
	}
	shown := names
	if len(shown) > maxListed {
		shown = shown[:maxListed]
	}
	quoted := make([]string, len(shown))
	for i, name := range shown {
		quoted[i] = fmt.Sprintf("%q", name)
	}
	line := strings.Join(quoted, ", ")
	if rest := len(names) - len(shown); rest > 0 {
		line += fmt.Sprintf(", and %d more", rest)
	}
	fmt.Fprintf(w, "  %s: %s\n", label, line)
}

// ---------- git hooks ----------

// The hooks are entries in the local git config of the clone
// (hook.<name>.command and hook.<name>.event). No hook file is written, so
// a hook manager and a global core.hooksPath stay as they are, and the
// hooks of another tool still run.
const (
	hookSaveName  = "memstate-save"
	hookLoadName  = "memstate-load"
	hookIndexName = "memstate-index"
)

// hookIndexCommand runs after each commit. git commit <path> gives the
// pre-commit hook a temporary index, so the memory files that the save hook
// stages go into the commit and not into the index of the clone. git status
// then shows them as deleted and as untracked. The reset sets the index
// entries of the memory directory to those of the commit. After each other
// commit the two are equal, and the reset changes nothing.
const hookIndexCommand = "git reset -q -- " + memDirName

// hookLoadEvents are the events after which the files of the work tree can
// differ from the store: a merge, a branch change, and a rebase (which ends
// with post-rewrite).
var hookLoadEvents = []string{"post-merge", "post-checkout", "post-rewrite"}

// hookExecutable gives the path of this program for the hook commands.
// Tests replace it.
var hookExecutable = os.Executable

// gitHookNames gives the names of the hooks that git runs for an event. An
// error means that this git has no config hooks. Tests replace it.
var gitHookNames = func(repo, event string) ([]string, error) {
	out, err := exec.Command("git", "-C", repo, "hook", "list", event).Output()
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(out)), nil
}

func gitConfigLocal(repo string, args ...string) error {
	args = append([]string{"-C", repo, "config", "--local"}, args...)
	if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("git config %s: %v: %s", strings.Join(args[4:], " "), err, bytes.TrimSpace(out))
	}
	return nil
}

// shellQuote quotes s as one word for the shell that git starts a hook
// command with.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// hookCommand gives the command of a hook: this program, the verb in hook
// mode, and the project and the store that the user named for init, so
// that the hooks work on what init worked on.
func hookCommand(exe, verb string, o cliOpts) (string, error) {
	parts := []string{shellQuote(exe), verb, "--git-hook"}
	if o.project != "" {
		parts = append(parts, "--project", shellQuote(o.project))
	}
	if o.db != "" {
		db, err := filepath.Abs(expandHome(o.db))
		if err != nil {
			return "", err
		}
		parts = append(parts, "--db", shellQuote(db))
	}
	return strings.Join(parts, " "), nil
}

// initGitHooks adds the three hooks to the local config of the clone and
// reports them. On a git that does not run config hooks it removes the
// entries again and prints the commands, so that the user can call them
// from a hook of their own.
func initGitHooks(repo string, o cliOpts) int {
	exe, err := hookExecutable()
	if err != nil {
		return cliFail("%v", err)
	}
	saveCmd, err := hookCommand(exe, "save", o)
	if err != nil {
		return cliFail("%v", err)
	}
	loadCmd, err := hookCommand(exe, "load", o)
	if err != nil {
		return cliFail("%v", err)
	}
	set := func(name, command string, events []string) error {
		if err := gitConfigLocal(repo, "hook."+name+".command", command); err != nil {
			return err
		}
		for i, event := range events {
			// The first event replaces the list, so that a second init
			// leaves one entry for each event.
			mode := "--add"
			if i == 0 {
				mode = "--replace-all"
			}
			if err := gitConfigLocal(repo, mode, "hook."+name+".event", event); err != nil {
				return err
			}
		}
		return nil
	}
	if err := set(hookSaveName, saveCmd, []string{"pre-commit"}); err != nil {
		return cliFail("%v", err)
	}
	if err := set(hookLoadName, loadCmd, hookLoadEvents); err != nil {
		return cliFail("%v", err)
	}
	if err := set(hookIndexName, hookIndexCommand, []string{"post-commit"}); err != nil {
		return cliFail("%v", err)
	}
	loadEvents := strings.Join(hookLoadEvents, ", ")
	if names, err := gitHookNames(repo, "pre-commit"); err != nil || !slices.Contains(names, hookSaveName) {
		for _, name := range []string{hookSaveName, hookLoadName, hookIndexName} {
			_ = gitConfigLocal(repo, "--remove-section", "hook."+name)
		}
		fmt.Fprintf(cliErr, "memstate: this git does not run hooks from its config, so no hook was added.\n"+
			"To get the same result, call these commands from hooks of your own:\n"+
			"  %-41s %s\n  %-41s %s\n  %-41s %s\n",
			"pre-commit:", saveCmd, loadEvents+":", loadCmd, "post-commit:", hookIndexCommand)
		return 1
	}
	fmt.Fprintf(cliOut, "\ngit hooks of this clone (local git config, no hook file):\n"+
		"  %-41s memstate save, then git add %s/ (not when git ignores it)\n"+
		"  %-41s memstate load\n"+
		"  %-41s %s (the index of git commit <path> then holds the memory files of the commit)\n"+
		"To remove them: git config --local --remove-section hook.%s (and hook.%s, hook.%s)\n",
		"pre-commit:", memDirName, loadEvents+":", "post-commit:", hookIndexCommand,
		hookSaveName, hookLoadName, hookIndexName)
	return 0
}

// stageMemDir adds the memory directory to the index of the commit that
// runs the hook. It does nothing when git ignores the directory: the user
// then keeps the memories on this machine.
func stageMemDir(root string) error {
	repo := filepath.Dir(root)
	ignored, err := memDirIgnored(repo)
	if err != nil || ignored {
		return err
	}
	if out, err := exec.Command("git", "-C", repo, "add", "-A", "--", memDirName).CombinedOutput(); err != nil {
		return fmt.Errorf("git add %s: %v: %s", memDirName, err, bytes.TrimSpace(out))
	}
	return nil
}

// memDirIgnored reports whether git ignores the memory directory of the
// repository at repo.
func memDirIgnored(repo string) (bool, error) {
	err := exec.Command("git", "-C", repo, "check-ignore", "-q", memDirName).Run()
	if err == nil {
		return true, nil
	}
	// Exit code 1 says "not ignored". Each other result is a failure.
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		return false, fmt.Errorf("git check-ignore: %w", err)
	}
	return false, nil
}

// memDirIgnoreRule gives the rule that makes git ignore the memory
// directory of the repository at repo, as "<file>:<line>:<pattern>", or ""
// when git does not ignore it. The verdict comes from memDirIgnored,
// because "check-ignore -v" also names a "!" rule that un-ignores the path.
func memDirIgnoreRule(repo string) (string, error) {
	ignored, err := memDirIgnored(repo)
	if err != nil || !ignored {
		return "", err
	}
	out, err := exec.Command("git", "-C", repo, "check-ignore", "-v", memDirName).Output()
	if err != nil {
		return "", fmt.Errorf("git check-ignore -v: %w", err)
	}
	rule, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\t")
	return rule, nil
}

// ---------- global ignore ----------

// memDirIgnoreLine is the line that "memstate gitignore" adds to the global
// ignore file of git. A repository then shares its memory directory only
// when its own .gitignore has the line "!.memstate/", because a rule of the
// repository overrides a global rule.
const memDirIgnoreLine = memDirName + "/"

// promptTerminal reports whether the user can answer a prompt. Tests
// replace it.
var promptTerminal = stdinIsTerminal

// ignoreFileOfGit gives the global ignore file of git. Tests replace it.
var ignoreFileOfGit = globalIgnoreFile

// gitConfigPath gives the value of key in one config scope (--global or
// --system) as a path that git expanded, or "" when that scope does not set
// the key.
func gitConfigPath(scope, key string) (string, error) {
	out, err := exec.Command("git", "config", scope, "--type=path", "--get", key).Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("git config %s --get %s: %w", scope, key, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// globalIgnoreFile gives the file that git reads as its global ignore file:
// core.excludesFile of the global or the system config, else the default
// of git, $XDG_CONFIG_HOME/git/ignore or ~/.config/git/ignore. The scopes
// are read one by one, because the value of one repository is not global.
// Git expands the "~" of the default itself, so the path uses the home
// directory of git, which on Windows can differ from the one of Go.
func globalIgnoreFile() (string, error) {
	for _, scope := range []string{"--global", "--system"} {
		if path, err := gitConfigPath(scope, "core.excludesFile"); err != nil || path != "" {
			return path, err
		}
	}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "git", "ignore"), nil
	}
	out, err := exec.Command("git", "-c", "memstate.ignorefile=~/.config/git/ignore",
		"config", "--type=path", "--get", "memstate.ignorefile").Output()
	if err != nil {
		return "", fmt.Errorf("git config: cannot expand ~/.config/git/ignore: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// globalMemDirIgnoreRule gives the rule that makes git ignore the memory
// directory in a repository that has no rule of its own, or "". It asks
// git in a new repository in a temporary directory, so the answer holds
// each global rule in each form, and no guess about the file of git.
func globalMemDirIgnoreRule() (string, error) {
	dir, err := os.MkdirTemp("", "memstate-ignore-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		return "", fmt.Errorf("git init: %v: %s", err, bytes.TrimSpace(out))
	}
	if err := os.Mkdir(filepath.Join(dir, memDirName), 0o755); err != nil {
		return "", err
	}
	return memDirIgnoreRule(dir)
}

// appendIgnoreLine adds memDirIgnoreLine to the ignore file at path. It
// appends, so that a file that is a link stays a link and the other lines
// stay as they are. It adds a line end first when the file has none at its
// end.
func appendIgnoreLine(path string) error {
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	text := "# memstate: a repository shares " + memDirIgnoreLine + " only when its .gitignore has !" + memDirIgnoreLine + "\n" +
		memDirIgnoreLine + "\n"
	if len(old) > 0 && old[len(old)-1] != '\n' {
		text = "\n" + text
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(text); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// cliGitignore adds .memstate/ to the global ignore file of git. Each
// repository then keeps its memory directory on this machine until the
// repository opts in. --ask asks first, and only in a terminal; without one
// it only says how to make the change. The install scripts call it so.
func cliGitignore(args []string) int {
	flags := flag.NewFlagSet("gitignore", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	ask := flags.Bool("ask", false, "ask before the change; without a terminal, only say how to make it")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return cliUsage("gitignore [--ask]")
	}
	if _, err := exec.LookPath("git"); err != nil {
		if *ask {
			fmt.Fprintln(cliOut, "memstate gitignore: git is not installed, so there is nothing to ignore.")
			return 0
		}
		return cliFail("git is not installed")
	}
	rule, err := globalMemDirIgnoreRule()
	if err != nil {
		return cliFail("%v", err)
	}
	if rule != "" {
		fmt.Fprintf(cliOut, "git ignores %s in each repository already (%s).\n", memDirIgnoreLine, rule)
		return 0
	}
	path, err := ignoreFileOfGit()
	if err != nil {
		return cliFail("%v", err)
	}
	if *ask {
		if !promptTerminal() {
			fmt.Fprintf(cliOut, "git does not ignore %s, so a repository with memstate hooks commits its memories.\n"+
				"To keep each memory directory on this machine until a repository opts in, run: memstate gitignore\n", memDirIgnoreLine)
			return 0
		}
		fmt.Fprintf(cliOut, "Add %s to the global git ignore file %s?\n"+
			"Each repository then keeps its memories on this machine until its .gitignore has the line !%s [Y/n] ",
			memDirIgnoreLine, path, memDirIgnoreLine)
		answer, err := bufio.NewReader(cliIn).ReadString('\n')
		a := strings.ToLower(strings.TrimSpace(answer))
		// End of input with no answer is no answer: no change.
		if (err != nil && answer == "") || (a != "" && a != "y" && a != "yes") {
			fmt.Fprintln(cliOut, "No change. To make it later, run: memstate gitignore")
			return 0
		}
	}
	if err := appendIgnoreLine(path); err != nil {
		return cliFail("%v", err)
	}
	// Ask git again: the file that git reads must now hold the rule.
	if rule, err = globalMemDirIgnoreRule(); err != nil {
		return cliFail("%v", err)
	}
	if rule == "" {
		return cliFail("added %s to %s, but git still does not ignore it. Add the line to the global ignore file of git (git config --global core.excludesFile)", memDirIgnoreLine, path)
	}
	fmt.Fprintf(cliOut, "Added %s to %s.\n"+
		"A repository now shares its memories through git only when its .gitignore has the line !%s\n",
		memDirIgnoreLine, path, memDirIgnoreLine)
	return 0
}

// memDirSetting turns the memory directory verbs on: init, save, load,
// merge and repo-key. The value is "on" or "off", and a machine with no
// value has the verbs off (user decision 2026-12-15: a user opts in). A
// person who runs a verb that is off gets the command that turns it on.
// A git hook of an earlier "init --hooks" ends with exit 0: silent when
// the value is "off", and with one line when there is no value and the
// repository has a memory directory, so that an upgrade does not stop a
// sync with no message.
const memDirSetting = "MEMSTATE_MEMDIR"

// memDirOnHelp is the command that turns the memory directory verbs on.
const memDirOnHelp = "memstated config set " + memDirSetting + " on"

// memDirGate runs before a memory directory verb. It gives the exit code
// and true when the verb must not run.
func memDirGate(verb string, args []string) (int, bool) {
	value := os.Getenv(memDirSetting)
	if value == "on" {
		return 0, false
	}
	hook := false
	for _, a := range args {
		switch strings.TrimLeft(a, "-") {
		case "h", "help":
			if strings.HasPrefix(a, "-") {
				return 0, false // the help text of the verb
			}
		case "git-hook", "git-hook=true":
			if strings.HasPrefix(a, "-") {
				hook = true
			}
		}
	}
	if value != "" && value != "off" {
		fmt.Fprintf(cliErr, "memstate %s: %s is %q; the value is on or off: %s\n", verb, memDirSetting, value, memDirOnHelp)
		if hook {
			return 0, true
		}
		return 1, true
	}
	if !hook {
		fmt.Fprintf(cliErr, "memstate %s: memory directories are off on this machine. To turn them on: %s\n", verb, memDirOnHelp)
		return 1, true
	}
	if value == "" {
		if root, ok := repoRoot(cwdOrEmpty()); ok {
			if _, err := os.Stat(filepath.Join(root, memDirName)); err == nil {
				fmt.Fprintf(cliErr, "memstate %s: skipped %s/, because memory directories are off on this machine. "+
					"To turn them on: %s. To keep them off with no message: memstated config set %s off\n",
					verb, memDirName, memDirOnHelp, memDirSetting)
			}
		}
	}
	return 0, true
}

// cwdOrEmpty gives the working directory, or "" when it is not known.
func cwdOrEmpty() string {
	wd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return wd
}
