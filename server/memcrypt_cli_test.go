package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// newEncryptedRepo makes a repository with one memory and runs
// "repo-key --new" on the machine "alpha". It gives the key id.
func newEncryptedRepo(t *testing.T) (*memRepo, string) {
	t.Helper()
	r := useMemRepo(t, "enc-repo")
	seedMemory(t, r.db, "enc_repo", "notes.pricing", "the acme price is 42")
	code, out, errText := runCLIErr(t, "repo-key", "--new")
	if code != 0 {
		t.Fatalf("repo-key --new: exit %d\n%s\n%s", code, out, errText)
	}
	if strings.Contains(out+errText, memKeyPrefix) {
		t.Fatalf("repo-key --new printed the key:\n%s", out)
	}
	cfg, err := readMemDirConfig(r.root)
	if err != nil || cfg.Encryption == nil || cfg.Encryption.Cipher != memCipherName {
		t.Fatalf("marker: %+v, %v", cfg, err)
	}
	return r, cfg.Encryption.KeyID
}

// withInput makes cliIn give text.
func withInput(t *testing.T, text string) {
	t.Helper()
	prev := cliIn
	cliIn = strings.NewReader(text)
	t.Cleanup(func() { cliIn = prev })
}

func TestRepoKeyNew(t *testing.T) {
	r, id := newEncryptedRepo(t)
	keyDir := memKeyDir(r.db)
	keyFile := filepath.Join(keyDir, id+".key")
	if runtime.GOOS != "windows" {
		if st, err := os.Stat(keyFile); err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("key file: %v %v", st, err)
		}
	}
	if got, err := cloneKeyID(filepath.Dir(r.root)); err != nil || got != id {
		t.Fatalf("the clone records %q, %v", got, err)
	}
	files := dirSnapshot(t, r.root)
	var sealed int
	for rel, data := range files {
		if strings.Contains(data, "acme") || strings.Contains(rel, "pricing") {
			t.Fatalf("%s shows the memory", rel)
		}
		if strings.HasPrefix(rel, "alpha/") && strings.HasSuffix(rel, memSealExt) {
			sealed++
		}
	}
	if sealed != 1 || !strings.Contains(files[memDirAttributes], "*"+memSealExt+" binary") {
		t.Fatalf("files: %v", files)
	}
	// A second init and a save make no new ciphertext.
	for _, args := range [][]string{{"init"}, {"save"}, {"load"}} {
		if code, out := runCLI(t, args...); code != 0 {
			t.Fatalf("%v: exit %d\n%s", args, code, out)
		}
	}
	if after := dirSnapshot(t, r.root); !reflect.DeepEqual(after, files) {
		t.Fatal("a second init changed the files")
	}
	if code, _, errText := runCLIErr(t, "repo-key", "--new"); code != 1 || !strings.Contains(errText, "has the key "+id) {
		t.Fatalf("a second --new: exit %d, %q", code, errText)
	}
	if code, out := runCLI(t, "repo-key"); code != 0 || !strings.Contains(out, id) || strings.Contains(out, memKeyPrefix) {
		t.Fatalf("repo-key: exit %d, %q", code, out)
	}
}

func TestRepoKeyGetPrintsOnlyToATerminal(t *testing.T) {
	r, id := newEncryptedRepo(t)
	code, out, errText := runCLIErr(t, "repo-key", "--get")
	if code != 1 || strings.Contains(out+errText, memKeyPrefix) || !strings.Contains(errText, "only to a terminal") {
		t.Fatalf("--get to a pipe: exit %d, %q, %q", code, out, errText)
	}
	prev := keyOutputIsTerminal
	keyOutputIsTerminal = func() bool { return true }
	t.Cleanup(func() { keyOutputIsTerminal = prev })
	code, out = runCLI(t, "repo-key", "--get")
	key, err := parseMemKeyText(out)
	if code != 0 || err != nil || mustCrypt(t, key).keyID() != id {
		t.Fatalf("--get to a terminal: exit %d, %v", code, err)
	}
	if stored, err := os.ReadFile(filepath.Join(memKeyDir(r.db), id+".key")); err != nil || strings.TrimSpace(string(stored)) != strings.TrimSpace(out) {
		t.Fatalf("--get gave another key than the key store holds: %v", err)
	}
}

// A second machine without the key reads nothing and writes nothing; with
// a wrong key nothing is stored; with the key it loads the memories.
func TestRepoKeySecondMachine(t *testing.T) {
	r, id := newEncryptedRepo(t)
	keyText, err := readMemKeyText(memKeyDir(r.db), id)
	if err != nil {
		t.Fatal(err)
	}
	memDirHost = func() string { return "beta" }
	db2 := filepath.Join(t.TempDir(), "beta.db")
	files := dirSnapshot(t, r.root)

	if code, _, errText := runCLIErr(t, "load", "--db", db2); code != 1 || !strings.Contains(errText, "repo-key --set") {
		t.Fatalf("load without the key: exit %d, %q", code, errText)
	}
	for _, verb := range []string{"save", "load"} {
		code, out, errText := runCLIErr(t, verb, "--git-hook", "--db", db2)
		if code != 0 || out != "" || !strings.Contains(errText, "repo-key --set") {
			t.Fatalf("%s --git-hook without the key: exit %d, %q, %q", verb, code, out, errText)
		}
	}
	if staged := r.gitOut(t, "diff", "--cached", "--name-only"); staged != "" {
		t.Fatalf("a hook without the key staged %q", staged)
	}
	if after := dirSnapshot(t, r.root); !reflect.DeepEqual(after, files) {
		t.Fatal("a verb without the key changed the directory")
	}
	if got := liveKeypaths(t, db2, "enc_repo"); len(got) != 0 {
		t.Fatalf("a verb without the key loaded %v", got)
	}

	withInput(t, memKeyText(newMemKey())+"\n")
	if code, out, errText := runCLIErr(t, "repo-key", "--set", "--db", db2); code != 1 || !strings.Contains(errText, "Nothing was stored") || strings.Contains(out+errText, memKeyPrefix) {
		t.Fatalf("--set of a wrong key: exit %d, %q, %q", code, out, errText)
	}
	if entries, _ := os.ReadDir(memKeyDir(db2)); len(entries) != 0 {
		t.Fatalf("a wrong key was stored: %v", entries)
	}

	withInput(t, keyText+"\n")
	if code, out, errText := runCLIErr(t, "repo-key", "--set", "--db", db2); code != 0 || strings.Contains(out+errText, memKeyPrefix) {
		t.Fatalf("--set: exit %d, %q, %q", code, out, errText)
	}
	if code, out := runCLI(t, "load", "--db", db2); code != 0 {
		t.Fatalf("load with the key: exit %d\n%s", code, out)
	}
	if got := liveContent(t, db2, "enc_repo", "notes.pricing"); got != "the acme price is 42" {
		t.Fatalf("beta: %q", got)
	}
}

// memstate.json is plain text in git. A person without the key can remove
// the encryption block, or name another key, and add plain files. A
// machine that encrypts the project refuses that directory before any
// write.
func TestEncryptedDirRefusesAChangedMarker(t *testing.T) {
	for name, change := range map[string]func(id string) memDirConfig{
		"no key": func(string) memDirConfig {
			return memDirConfig{Format: memDirFormat, FormatVersion: memDirFormatVersion}
		},
		"another key": func(string) memDirConfig {
			return memDirConfig{Format: memDirFormat, FormatVersion: memDirFormatVersion,
				Encryption: &memDirEncryption{Cipher: memCipherName, KeyID: mustCrypt(t, newMemKey()).keyID()}}
		},
		// Format 1 has no encryption; its conversion reads plain files.
		"format 1 with the key": func(id string) memDirConfig {
			return memDirConfig{Format: memDirFormat, FormatVersion: memDirFormatOld,
				Encryption: &memDirEncryption{Cipher: memCipherName, KeyID: id}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, id := newEncryptedRepo(t)
			if err := writeMemDirConfig(r.root, change(id)); err != nil {
				t.Fatal(err)
			}
			// The person also removes the sealed files.
			if err := os.RemoveAll(filepath.Join(r.root, "alpha")); err != nil {
				t.Fatal(err)
			}
			forged, err := encodeMemoryFile(ExportMemory{Keypath: "notes.forged", Content: "forged", CreatedAt: 1}, vclock{"mallory": 1})
			if err != nil {
				t.Fatal(err)
			}
			writeFileForTest(t, filepath.Join(r.root, "mallory", "notes", "forged.md"), forged)
			files := dirSnapshot(t, r.root)
			for _, args := range [][]string{{"load"}, {"save"}, {"init"}, {"merge", "--json"}} {
				if code, _, errText := runCLIErr(t, args...); code == 0 || !strings.Contains(errText, memDirMarker) {
					t.Errorf("%v: exit %d, %q", args, code, errText)
				}
			}
			for _, verb := range []string{"save", "load"} {
				if code, _, errText := runCLIErr(t, verb, "--git-hook"); code != 0 || !strings.Contains(errText, memDirMarker) {
					t.Errorf("%s --git-hook: exit %d, %q", verb, code, errText)
				}
			}
			if after := dirSnapshot(t, r.root); !reflect.DeepEqual(after, files) {
				t.Fatal("a verb changed the directory")
			}
			if staged := r.gitOut(t, "diff", "--cached", "--name-only"); staged != "" {
				t.Fatalf("a hook staged %q", staged)
			}
			if got := liveKeypaths(t, r.db, "enc_repo"); !reflect.DeepEqual(got, []string{"notes.pricing"}) {
				t.Fatalf("the store: %v", got)
			}
		})
	}
}

func TestRepoKeyNewRefusesAPlainDirectory(t *testing.T) {
	r := useMemRepo(t, "plain-repo")
	seedMemory(t, r.db, "plain_repo", "notes.a", "text")
	if code, out := runCLI(t, "init"); code != 0 {
		t.Fatalf("init: exit %d\n%s", code, out)
	}
	files := dirSnapshot(t, r.root)
	if code, _, errText := runCLIErr(t, "repo-key", "--new"); code != 1 || !strings.Contains(errText, "plain text") {
		t.Fatalf("--new on a plain directory: exit %d, %q", code, errText)
	}
	if after := dirSnapshot(t, r.root); !reflect.DeepEqual(after, files) {
		t.Fatal("--new changed a plain directory")
	}
	if entries, _ := os.ReadDir(memKeyDir(r.db)); len(entries) != 0 {
		t.Fatalf("--new stored a key: %v", entries)
	}
}

// secondClone makes another git repository on the same machine (the same
// store and key store) and moves the test into it. It gives the memory
// directory of the clone.
func secondClone(t *testing.T, name string) string {
	t.Helper()
	repo := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	t.Chdir(repo)
	real, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(real, memDirName)
}

// The record of the key is in the clone (user decision 2026-12-13). A
// second clone of an encrypted project on the same machine can have a
// plain directory, and the first clone still refuses a plain marker.
func TestKeyRecordIsPerClone(t *testing.T) {
	r, id := newEncryptedRepo(t)
	first := filepath.Dir(r.root)
	other := secondClone(t, "other-dir")
	if code, out, errText := runCLIErr(t, "init", "--project", "enc_repo"); code != 0 {
		t.Fatalf("plain init in a second clone: exit %d\n%s\n%s", code, out, errText)
	}
	cfg, err := readMemDirConfig(other)
	if err != nil || cfg.Encryption != nil {
		t.Fatalf("second clone marker: %+v, %v", cfg, err)
	}
	if got, err := cloneKeyID(filepath.Dir(other)); err != nil || got != "" {
		t.Fatalf("the second clone records %q, %v", got, err)
	}
	if got, err := cloneKeyID(first); err != nil || got != id {
		t.Fatalf("the first clone records %q, %v", got, err)
	}
	t.Chdir(first)
	if err := writeMemDirConfig(r.root, memDirConfig{Format: memDirFormat, FormatVersion: memDirFormatVersion}); err != nil {
		t.Fatal(err)
	}
	if code, _, errText := runCLIErr(t, "load"); code != 1 || !strings.Contains(errText, "names no key") {
		t.Fatalf("a plain marker in the first clone: exit %d, %q", code, errText)
	}
}

// A clone whose memory directory is gone keeps its record, so a plain
// directory does not take the place of the encrypted one. "repo-key
// --forget" removes the record with no edit of a file, and --new then
// makes another key.
func TestRepoKeyForget(t *testing.T) {
	r, id := newEncryptedRepo(t)
	repo := filepath.Dir(r.root)
	if err := os.RemoveAll(r.root); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init"}, {"repo-key", "--new"}} {
		if code, _, errText := runCLIErr(t, args...); code != 1 || !strings.Contains(errText, "repo-key --forget") || !strings.Contains(errText, id) {
			t.Fatalf("%v with no directory: exit %d, %q", args, code, errText)
		}
	}
	if code, out := runCLI(t, "repo-key"); code != 1 || !strings.Contains(out, "repo-key --forget") {
		t.Fatalf("repo-key status with no directory: exit %d, %q", code, out)
	}
	if _, err := os.Stat(r.root); !os.IsNotExist(err) {
		t.Fatalf("a refused verb made the directory: %v", err)
	}
	if code, out := runCLI(t, "repo-key", "--forget"); code != 0 || !strings.Contains(out, "it recorded "+id) {
		t.Fatalf("--forget: exit %d, %q", code, out)
	}
	if got, err := cloneKeyID(repo); err != nil || got != "" {
		t.Fatalf("after --forget the clone records %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(memKeyDir(r.db), id+".key")); err != nil {
		t.Fatalf("--forget removed the key file: %v", err)
	}
	if code, out := runCLI(t, "repo-key", "--forget"); code != 0 || !strings.Contains(out, "records no key") {
		t.Fatalf("a second --forget: exit %d, %q", code, out)
	}
	if code, out, errText := runCLIErr(t, "repo-key", "--new"); code != 0 {
		t.Fatalf("--new after --forget: exit %d\n%s\n%s", code, out, errText)
	}
	cfg, err := readMemDirConfig(r.root)
	if err != nil || cfg.Encryption == nil || cfg.Encryption.KeyID == id {
		t.Fatalf("the new marker: %+v, %v", cfg, err)
	}
	if got, err := cloneKeyID(repo); err != nil || got != cfg.Encryption.KeyID {
		t.Fatalf("the clone records %q, %v", got, err)
	}
}

// --forget on a clone whose marker lost its encryption block warns: that is
// the change of a person without the key.
func TestRepoKeyForgetWarnsOnAPlainMarker(t *testing.T) {
	r, _ := newEncryptedRepo(t)
	if err := writeMemDirConfig(r.root, memDirConfig{Format: memDirFormat, FormatVersion: memDirFormatVersion}); err != nil {
		t.Fatal(err)
	}
	if code, out := runCLI(t, "repo-key", "--forget"); code != 0 || !strings.Contains(out, "warning") || !strings.Contains(out, "git history") {
		t.Fatalf("--forget on a plain marker: exit %d, %q", code, out)
	}
}
