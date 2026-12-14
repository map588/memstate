package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	// ReadPassword reads the key with no echo. The module is in go.mod
	// already (Bubble Tea uses it); the standard library has no such read.
	"github.com/charmbracelet/x/term"
	"github.com/mattn/go-isatty"
)

// keyOutputIsTerminal reports whether cliOut is a terminal. "repo-key
// --get" prints the key only there: an agent runs a command with a pipe,
// so the key does not go into a transcript, and from there into a summary
// that the compact hook stores (user decision 2026-12-13). Tests replace
// it.
var keyOutputIsTerminal = func() bool {
	f, ok := cliOut.(*os.File)
	return ok && (isatty.IsTerminal(f.Fd()) || isatty.IsCygwinTerminal(f.Fd()))
}

// readKeyText reads one key text: from a terminal with no echo, else the
// first line of cliIn. Never from an argument, which shell history and ps
// show.
func readKeyText() (string, error) {
	if f, ok := cliIn.(*os.File); ok && f == os.Stdin && stdinIsTerminal() {
		fmt.Fprint(cliErr, "key (it does not show): ")
		b, err := term.ReadPassword(f.Fd())
		fmt.Fprintln(cliErr)
		return string(b), err
	}
	line, err := bufio.NewReader(io.LimitReader(cliIn, 4096)).ReadString('\n')
	if errors.Is(err, io.EOF) {
		if line == "" {
			return "", errors.New("no key on stdin: paste it in a terminal, or give it on stdin")
		}
		err = nil
	}
	return line, err
}

// cliRepoKey makes, stores, shows and reports the key of the encrypted
// memory directory of this repository. The key stays in the key store
// next to the store file (memKeyDir), never in the repository.
func cliRepoKey(args []string) int {
	flags, o := newVerbFlags("repo-key")
	newKey := flags.Bool("new", false, "make a key and an encrypted memory directory with it, then load")
	set := flags.Bool("set", false, "read the key from stdin and store it on this machine")
	get := flags.Bool("get", false, "print the key, only to a terminal")
	forget := flags.Bool("forget", false, "remove the record of the key from this clone, so that --new can make another key")
	hooks := flags.Bool("hooks", false, "with --new: add the git hooks, as init --hooks does")
	pos, err := parseInterspersed(flags, args)
	modes := 0
	for _, m := range []bool{*newKey, *set, *get, *forget} {
		if m {
			modes++
		}
	}
	if err != nil || len(pos) != 0 || modes > 1 || (*hooks && !*newKey) {
		return cliUsage("repo-key [--new [--hooks] | --set | --get | --forget] [--project ID]")
	}
	project, root, err := memDirTarget(*o)
	if err != nil {
		return cliFail("%v", err)
	}
	store, dbPath, err := openStoreCLI(o.db)
	if err != nil {
		return cliFail("%v", err)
	}
	err = checkNotJoined(store, project)
	store.Close() // cliInit opens the store again
	if err != nil {
		return cliFail("%v", err)
	}
	keyDir := memKeyDir(dbPath)
	repo := filepath.Dir(root)
	recorded, err := cloneKeyID(repo)
	if err != nil {
		return cliFail("%v", err)
	}
	cfg, cerr := readMemDirConfig(root)
	if cerr != nil && !errors.Is(cerr, errNoMemDir) {
		return cliFail("%v", cerr)
	}
	encrypted := cerr == nil && cfg.Encryption != nil

	switch {
	case *newKey:
		switch {
		case encrypted:
			return cliFail("the memory directory %s has the key %s already. "+
				"Run \"memstate repo-key --get\" on a machine that has it, and \"memstate repo-key --set\" here", root, cfg.Encryption.KeyID)
		case cerr == nil:
			return cliFail("the memory directory %s is plain text, and memstate does not encrypt it: git history keeps the plain text. "+
				"If the directory was never committed, remove it and run \"memstate repo-key --new\" again", root)
		case recorded != "":
			return cliFail("%s", noMemDirHelp(root, recorded))
		}
		key := newMemKey()
		c, err := newMemCrypt(key)
		if err != nil {
			return cliFail("%v", err)
		}
		path, err := saveMemKey(keyDir, key)
		if err != nil {
			return cliFail("%v", err)
		}
		if err := setCloneKeyID(repo, c.keyID()); err != nil {
			return cliFail("%v", err)
		}
		cfg := memDirConfig{Format: memDirFormat, FormatVersion: memDirFormatVersion,
			Encryption: &memDirEncryption{Cipher: memCipherName, KeyID: c.keyID()}}
		if err := writeMemDirConfig(root, cfg); err != nil {
			return cliFail("%v", err)
		}
		fmt.Fprintf(cliOut, "made the key %s: %s\n", c.keyID(), path)
		fmt.Fprintf(cliOut, "Each other machine needs it: run \"memstate repo-key --get\" here in a terminal, and \"memstate repo-key --set\" there.\n\n")
		initArgs := []string{}
		if o.project != "" {
			initArgs = append(initArgs, "--project", o.project)
		}
		if o.db != "" {
			initArgs = append(initArgs, "--db", o.db)
		}
		if *hooks {
			initArgs = append(initArgs, "--hooks")
		}
		return cliInit(initArgs)

	case *set:
		if !encrypted {
			return cliFail("the repository has no encrypted memory directory at %s. Pull it from git first", root)
		}
		text, err := readKeyText()
		if err != nil {
			return cliFail("read the key: %v", err)
		}
		key, err := parseMemKeyText(text)
		if err != nil {
			return cliFail("%v", err)
		}
		c, err := newMemCrypt(key)
		if err != nil {
			return cliFail("%v", err)
		}
		if c.keyID() != cfg.Encryption.KeyID {
			return cliFail("this key has the id %s, and the memory directory needs the key %s. Nothing was stored", c.keyID(), cfg.Encryption.KeyID)
		}
		if recorded != "" && recorded != c.keyID() {
			return cliFail("this clone encrypts its memory directory with the key %s. Nothing was stored", recorded)
		}
		path, err := saveMemKey(keyDir, key)
		if err != nil {
			return cliFail("%v", err)
		}
		if err := setCloneKeyID(repo, c.keyID()); err != nil {
			return cliFail("%v", err)
		}
		fmt.Fprintf(cliOut, "stored the key %s: %s\nRun \"memstate init --hooks\" to load the memories and add the git hooks.\n", c.keyID(), path)
		return 0

	case *get:
		if !encrypted {
			return cliFail("the repository has no encrypted memory directory at %s", root)
		}
		if !keyOutputIsTerminal() {
			return cliFail("memstate repo-key --get prints the key only to a terminal, so that the key does not go into a pipe, " +
				"a file or the transcript of an agent. Run it yourself in a terminal")
		}
		text, err := readMemKeyText(keyDir, cfg.Encryption.KeyID)
		if err != nil {
			return cliFail("%v", noKeyHelp(err))
		}
		fmt.Fprintln(cliOut, text)
		return 0

	case *forget:
		// The record is in the git config of the clone, so this works
		// when the memory directory is gone. The key file stays: another
		// clone can use it.
		if err := forgetCloneKeyID(repo); err != nil {
			return cliFail("%v", err)
		}
		if recorded == "" {
			fmt.Fprintln(cliOut, "this clone records no key")
			return 0
		}
		fmt.Fprintf(cliOut, "this clone records no key now (it recorded %s). The key file stays in %s\n", recorded, keyDir)
		if cerr == nil && !encrypted {
			fmt.Fprintf(cliOut, "warning: %s names no key. If nobody removed the encryption on purpose, restore the file from git history before the next save\n",
				filepath.Join(root, memDirMarker))
		}
		return 0
	}

	// No mode: what this machine has. Never the key.
	switch {
	case cerr != nil && recorded != "":
		fmt.Fprintln(cliOut, noMemDirHelp(root, recorded))
		return 1
	case cerr != nil:
		fmt.Fprintf(cliOut, "no memory directory at %s. \"memstate repo-key --new\" makes an encrypted one\n", root)
	case !encrypted:
		fmt.Fprintf(cliOut, "the memory directory %s is plain text\n", root)
	default:
		id := cfg.Encryption.KeyID
		if _, err := loadMemKey(keyDir, id); err != nil {
			fmt.Fprintf(cliOut, "key %s: %v\n", id, noKeyHelp(err))
			return 1
		}
		fmt.Fprintf(cliOut, "key %s: %s\n", id, filepath.Join(keyDir, id+".key"))
	}
	return 0
}
