package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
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
		return nil, nil, "", fmt.Errorf("%s is not a memory directory; run \"memstate init\"", root)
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
	pos, err := parseInterspersed(flags, args)
	if err != nil || len(pos) != 0 {
		return cliUsage("init [--by-host] [--project ID]")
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
	if code := runLoad(d, store, project, false); code != 0 {
		return code
	}
	if code := runSave(d, store, project, false); code != 0 {
		return code
	}
	layout := "one directory for all machines"
	if d.byHost {
		layout = "this machine writes below " + d.host + "/"
	}
	fmt.Fprintf(cliOut, "\nmemory directory: %s (%s)\n", root, layout)
	fmt.Fprintf(cliOut, "It holds the text of each memory of the project %s.\n", project)
	fmt.Fprintf(cliOut, "Commit %s/ to share the memories through git, or add it to .gitignore to keep them on this machine.\n", memDirName)
	return 0
}

// cliSave writes the store to the memory directory.
func cliSave(args []string) int {
	flags, o := newVerbFlags("save")
	force := flags.Bool("force", false, "write the state of the store over a file that is newer")
	pos, err := parseInterspersed(flags, args)
	if err != nil || len(pos) != 0 {
		return cliUsage("save [--force] [--project ID]")
	}
	d, store, project, err := openMemDirCLI(*o)
	if err != nil {
		return cliFail("%v", err)
	}
	defer store.Close()
	return runSave(d, store, project, *force)
}

// cliLoad merges the memory directory into the store.
func cliLoad(args []string) int {
	flags, o := newVerbFlags("load")
	force := flags.Bool("force", false, "take each file, also when the store is newer")
	pos, err := parseInterspersed(flags, args)
	if err != nil || len(pos) != 0 {
		return cliUsage("load [--force] [--project ID]")
	}
	d, store, project, err := openMemDirCLI(*o)
	if err != nil {
		return cliFail("%v", err)
	}
	defer store.Close()
	return runLoad(d, store, project, *force)
}

func runLoad(d *memDir, store *Store, project string, force bool) int {
	st, err := d.load(store, project, force)
	if st != nil {
		fmt.Fprint(cliOut, "load ")
		printMergeStats(cliOut, *st)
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

func runSave(d *memDir, store *Store, project string, force bool) int {
	st, err := d.save(store, project, force)
	if st != nil {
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
