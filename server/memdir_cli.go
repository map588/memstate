package main

import (
	"bytes"
	"errors"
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
	d, err := openMemDir(root)
	if errors.Is(err, errNoMemDir) {
		return nil, nil, "", fmt.Errorf("%w at %s; run \"memstate init\"", errNoMemDir, root)
	}
	if err != nil {
		return nil, nil, "", err
	}
	store, _, err := openStoreCLI(o.db)
	if err != nil {
		return nil, nil, "", err
	}
	return d, store, project, nil
}

// cliInit makes the memory directory of the repository, then loads and
// saves. On a clone that holds the directory already it makes nothing and
// brings the memories into the store.
func cliInit(args []string) int {
	flags, o := newVerbFlags("init")
	byHost := flags.Bool("by-host", false, "put the files of each machine below a directory with its host name")
	hooks := flags.Bool("hooks", false, "add git hooks to this clone: save before a commit, load after a merge, a checkout and a rebase")
	pos, err := parseInterspersed(flags, args)
	if err != nil || len(pos) != 0 {
		return cliUsage("init [--by-host] [--hooks] [--project ID]")
	}
	project, root, err := memDirTarget(*o)
	if err != nil {
		return cliFail("%v", err)
	}
	cfg, err := readMemDirConfig(root)
	switch {
	case errors.Is(err, errNoMemDir):
		cfg = memDirConfig{Format: memDirFormat, FormatVersion: memDirFormatVersion, ByHost: *byHost}
		if err := writeMemDirConfig(root, cfg); err != nil {
			return cliFail("%v", err)
		}
	case err != nil:
		return cliFail("%v", err)
	case *byHost && !cfg.ByHost:
		return cliFail("%s was made without --by-host, and each machine must use one layout", root)
	}
	// Git with autocrlf changes the line ends of a text file on checkout.
	// A memory would then differ from the store on that machine.
	attributes := filepath.Join(root, memDirAttributes)
	if _, err := os.Stat(attributes); errors.Is(err, os.ErrNotExist) {
		text := "# Git must not change the line ends in a memory.\n*" + memFileExt + " -text\n"
		if err := writeFileAtomic(attributes, []byte(text)); err != nil {
			return cliFail("%v", err)
		}
	}
	d, err := openMemDir(root)
	if err != nil {
		return cliFail("%v", err)
	}
	store, _, err := openStoreCLI(o.db)
	if err != nil {
		return cliFail("%v", err)
	}
	defer store.Close()
	// Load first: a file that is newer than the store must win before the
	// save compares the two.
	if code := runLoad(d, store, project, memRun{}); code != 0 {
		return code
	}
	if code := runSave(d, store, project, memRun{}); code != 0 {
		return code
	}
	layout := "one directory for all machines"
	if d.byHost {
		layout = "this machine writes below " + d.host + "/"
	}
	fmt.Fprintf(cliOut, "\nmemory directory: %s (%s)\n", root, layout)
	fmt.Fprintf(cliOut, "It holds the text of each memory of the project %s.\n", project)
	fmt.Fprintf(cliOut, "Commit %s/ to share the memories through git, or add it to .gitignore to keep them on this machine.\n", memDirName)
	if *hooks {
		return initGitHooks(filepath.Dir(root), *o)
	}
	return 0
}

// cliSave writes the store to the memory directory.
func cliSave(args []string) int {
	flags, o := newVerbFlags("save")
	force := flags.Bool("force", false, "write the state of the store over a file that is newer")
	gitHook := flags.Bool("git-hook", false, "run as a git hook: stage the directory, print only changes, never fail")
	pos, err := parseInterspersed(flags, args)
	// git gives a hook command the arguments of the event after its own.
	if err != nil || (len(pos) != 0 && !*gitHook) {
		return cliUsage("save [--force] [--project ID]")
	}
	d, store, project, err := openMemDirCLI(*o)
	if err != nil {
		if *gitHook {
			return hookError(err)
		}
		return cliFail("%v", err)
	}
	defer store.Close()
	code := runSave(d, store, project, memRun{force: *force, hook: *gitHook})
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

// cliLoad merges the memory directory into the store.
func cliLoad(args []string) int {
	flags, o := newVerbFlags("load")
	force := flags.Bool("force", false, "take each file, also when the store is newer")
	gitHook := flags.Bool("git-hook", false, "run as a git hook: make no project, print only changes, never fail")
	pos, err := parseInterspersed(flags, args)
	// git gives a hook command the arguments of the event after its own.
	if err != nil || (len(pos) != 0 && !*gitHook) {
		return cliUsage("load [--force] [--project ID]")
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
		return runLoad(d, store, project, memRun{force: *force})
	}
	// A hook must not make a project. "git worktree add" runs the
	// post-checkout hook in a directory with another name, and a load there
	// would make a project of that name with a copy of each memory.
	projects, err := store.ListProjects()
	if err != nil {
		return hookError(err)
	}
	if !slices.ContainsFunc(projects, func(p *Project) bool { return p.ID == project }) {
		files, err := readMemDir(d.root)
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
	runLoad(d, store, project, memRun{force: *force, hook: true})
	return 0
}

// memRun holds how a save or a load runs.
type memRun struct {
	force bool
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
	st, err := d.load(store, project, run.force)
	if st != nil && (!run.hook || st.Restored+st.Updated+st.Deleted+len(st.Renamed)+len(st.Relabeled)+len(st.SkippedPurged)+len(st.SameTime) > 0) {
		fmt.Fprint(cliOut, run.prefix()+"load ")
		printMergeStats(cliOut, st.MergeStats)
		printNames(cliOut, `not loaded, the store is newer (the next "memstate save" writes it)`, st.StoreNewer)
		printNames(cliOut, "not loaded, the file has the same time and another content (--force on save or on load decides)", st.SameTime)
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

func runSave(d *memDir, store *Store, project string, run memRun) int {
	st, err := d.save(store, project, run.force)
	if st != nil && (!run.hook || st.changes()+len(st.FileNewer)+len(st.SameTime)+len(st.NotInStore)+len(st.PurgedKept) > 0) {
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
	printNames(w, `not saved, the file is newer (run "memstate load")`, st.FileNewer)
	printNames(w, "not saved, the file has the same time and another content (--force on save or on load decides)", st.SameTime)
	printNames(w, `not in the store (run "memstate load")`, st.NotInStore)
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
	err := exec.Command("git", "-C", repo, "check-ignore", "-q", memDirName).Run()
	if err == nil {
		return nil
	}
	// Exit code 1 says "not ignored". Each other result is a failure.
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		return fmt.Errorf("git check-ignore: %w", err)
	}
	if out, err := exec.Command("git", "-C", repo, "add", "-A", "--", memDirName).CombinedOutput(); err != nil {
		return fmt.Errorf("git add %s: %v: %s", memDirName, err, bytes.TrimSpace(out))
	}
	return nil
}
