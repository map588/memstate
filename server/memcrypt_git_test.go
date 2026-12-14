package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Two clones of one remote, on the machines alpha and beta, share an
// encrypted memory directory through real git: the key goes from one
// machine to the other by "repo-key --set", each machine commits only its
// own sealed files, git merges the two host directories with no conflict,
// and a conflict of one memory is resolved by merge on one machine and
// reaches the other.
func TestEncryptedSyncThroughGit(t *testing.T) {
	r := useMemRepo(t, "proj")
	for k, v := range map[string]string{"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@example.invalid", "GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@example.invalid"} {
		t.Setenv(k, v)
	}
	repoA := filepath.Dir(r.root)
	bare := filepath.Join(t.TempDir(), "remote.git")
	repoB := filepath.Join(t.TempDir(), "proj")
	dbA, dbB := r.db, filepath.Join(t.TempDir(), "beta.db")
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	on := func(host, dir, db string, args ...string) string {
		t.Helper()
		memDirHost = func() string { return host }
		t.Chdir(dir)
		code, out, errText := runCLIErr(t, append(args, "--db", db)...)
		if code != 0 {
			t.Fatalf("%s: %v: exit %d\n%s\n%s", host, args, code, out, errText)
		}
		return out
	}
	commit := func(dir, msg string) {
		git(dir, "add", "-A")
		git(dir, "commit", "-q", "-m", msg)
	}

	seedMemory(t, dbA, "proj", "notes.plan", "alpha plan")
	on("alpha", repoA, dbA, "repo-key", "--new")
	commit(repoA, "memories")
	git(repoA, "init", "-q", "--bare", bare)
	git(repoA, "remote", "add", "origin", bare)
	git(repoA, "push", "-q", "origin", "HEAD:main")
	if out, err := exec.Command("git", "clone", "-q", "-b", "main", bare, repoB).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v\n%s", err, out)
	}
	// The remote holds no keypath and no text.
	if show := git(bare, "log", "-p", "--all", "--text"); strings.Contains(show, "notes.plan") || strings.Contains(show, "alpha plan") {
		t.Fatal("the remote shows a memory")
	}

	key, err := readMemKeyText(memKeyDir(dbA), mustReadKeyID(t, r.root))
	if err != nil {
		t.Fatal(err)
	}
	withInput(t, key+"\n")
	on("beta", repoB, dbB, "repo-key", "--set")
	on("beta", repoB, dbB, "init")
	if got := liveContent(t, dbB, "proj", "notes.plan"); got != "alpha plan" {
		t.Fatalf("beta after init: %q", got)
	}

	// Both machines change one memory: a conflict.
	seedMemory(t, dbA, "proj", "notes.plan", "plan of alpha, v2")
	seedMemory(t, dbB, "proj", "notes.plan", "plan of beta")
	seedMemory(t, dbB, "proj", "notes.beta_only", "beta fact")
	on("alpha", repoA, dbA, "save")
	commit(repoA, "alpha")
	git(repoA, "push", "-q", "origin", "HEAD:main")
	on("beta", repoB, dbB, "save")
	commit(repoB, "beta")
	git(repoB, "pull", "-q", "--no-rebase", "origin", "main") // a merge of two host directories
	if conflicted := git(repoB, "diff", "--name-only", "--diff-filter=U"); conflicted != "" {
		t.Fatalf("git conflict: %s", conflicted)
	}
	out := on("beta", repoB, dbB, "load")
	if !strings.Contains(out, "notes.plan") {
		t.Fatalf("beta load does not report the conflict:\n%s", out)
	}
	on("beta", repoB, dbB, "merge", "--theirs")
	commit(repoB, "resolve")
	git(repoB, "push", "-q", "origin", "HEAD:main")

	git(repoA, "pull", "-q", "--no-rebase", "origin", "main")
	on("alpha", repoA, dbA, "load")
	for _, db := range []string{dbA, dbB} {
		if got := liveContent(t, db, "proj", "notes.plan"); got != "plan of alpha, v2" {
			t.Fatalf("%s: notes.plan = %q", db, got)
		}
		if got := liveContent(t, db, "proj", "notes.beta_only"); got != "beta fact" {
			t.Fatalf("%s: notes.beta_only = %q", db, got)
		}
	}
	if show := git(bare, "log", "-p", "--all", "--text"); strings.Contains(show, "plan of") || strings.Contains(show, "beta fact") {
		t.Fatal("the remote shows a memory")
	}
}

func mustReadKeyID(t *testing.T, root string) string {
	t.Helper()
	cfg, err := readMemDirConfig(root)
	if err != nil || cfg.Encryption == nil {
		t.Fatalf("marker: %+v %v", cfg, err)
	}
	return cfg.Encryption.KeyID
}
