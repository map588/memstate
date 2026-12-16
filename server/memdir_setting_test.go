package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestMain turns the memory directory verbs on for the tests of the
// package. The tests of the setting itself change it with t.Setenv.
func TestMain(m *testing.M) {
	_ = os.Setenv(memDirSetting, "on")
	os.Exit(m.Run())
}

// setMemDir sets MEMSTATE_MEMDIR for one test; "" removes it.
func setMemDir(t *testing.T, value string) {
	t.Helper()
	t.Setenv(memDirSetting, value)
	if value == "" {
		_ = os.Unsetenv(memDirSetting)
	}
}

// A machine where the setting is not on runs no memory directory verb, and
// the refusal names the command that turns the verbs on.
func TestMemDirVerbsRefuseWhenTheSettingIsNotOn(t *testing.T) {
	r := useMemRepo(t, "optout-repo")
	seedMemory(t, r.db, "optout_repo", "notes.a", "text")
	verbs := [][]string{{"init"}, {"init", "--hooks"}, {"save"}, {"load"}, {"merge"}, {"merge", "--json"}, {"repo-key"}, {"repo-key", "--new"}}
	for _, value := range []string{"", "off", "yes"} {
		setMemDir(t, value)
		for _, args := range verbs {
			code, out, errText := runCLIErr(t, args...)
			if code != 1 || out != "" || !strings.Contains(errText, memDirOnHelp) {
				t.Errorf("%s=%q %v: exit %d, out %q, err %q; want exit 1 and %q", memDirSetting, value, args, code, out, errText, memDirOnHelp)
			}
			if value == "yes" && !strings.Contains(errText, "\"yes\"") {
				t.Errorf("%v: the refusal does not name the value: %q", args, errText)
			}
		}
		if _, err := os.Stat(r.root); err == nil {
			t.Fatalf("%s=%q: a verb made %s", memDirSetting, value, r.root)
		}
		// git config exits 1 when no key matches.
		hooks, _ := exec.Command("git", "-C", filepath.Dir(r.root), "config", "--local", "--get-regexp", "^hook[.]memstate").Output()
		if len(hooks) != 0 {
			t.Fatalf("%s=%q: a verb wrote hooks:\n%s", memDirSetting, value, hooks)
		}
	}
	// The help text of a verb is there when the verbs are off.
	setMemDir(t, "off")
	if code, _, errText := runCLIErr(t, "save", "--help"); strings.Contains(errText, memDirOnHelp) || code == 1 {
		t.Errorf("save --help with the verbs off: exit %d, %q", code, errText)
	}
}

// A git hook of an earlier "init --hooks" never stops git. With the value
// off it says nothing. With no value it says one line when the repository
// has a memory directory, so that a sync does not stop with no message.
func TestMemDirHooksWhenTheSettingIsNotOn(t *testing.T) {
	r := useMemRepo(t, "optout-hook-repo")
	seedMemory(t, r.db, "optout_hook_repo", "notes.a", "first")
	if code, _ := runCLI(t, "init"); code != 0 {
		t.Fatalf("init: exit %d", code)
	}
	before := memDirListing(t, r.root)
	seedMemory(t, r.db, "optout_hook_repo", "notes.b", "second")
	for _, verb := range []string{"save", "load"} {
		setMemDir(t, "off")
		code, out, errText := runCLIErr(t, verb, "--git-hook", "abc", "def", "1")
		if code != 0 || out != "" || errText != "" {
			t.Errorf("%s --git-hook, off: exit %d, %q, %q; want exit 0 and no output", verb, code, out, errText)
		}
		setMemDir(t, "")
		code, out, errText = runCLIErr(t, verb, "--git-hook")
		if code != 0 || out != "" || strings.Count(errText, "\n") != 1 || !strings.Contains(errText, memDirOnHelp) ||
			!strings.Contains(errText, "MEMSTATE_MEMDIR off") {
			t.Errorf("%s --git-hook, no value: exit %d, %q, %q; want exit 0 and one line", verb, code, out, errText)
		}
		setMemDir(t, "yes")
		code, _, errText = runCLIErr(t, verb, "--git-hook")
		if code != 0 || !strings.Contains(errText, "\"yes\"") {
			t.Errorf("%s --git-hook, a bad value: exit %d, %q; want exit 0 and the value", verb, code, errText)
		}
	}
	if after := memDirListing(t, r.root); after != before {
		t.Fatalf("a hook with the verbs off changed the directory:\nbefore\n%s\nafter\n%s", before, after)
	}
	if staged := r.gitOut(t, "diff", "--cached", "--name-only"); staged != "" {
		t.Fatalf("a hook with the verbs off staged files:\n%s", staged)
	}
	// A repository with no memory directory gets no line.
	if err := os.RemoveAll(r.root); err != nil {
		t.Fatal(err)
	}
	setMemDir(t, "")
	if code, out, errText := runCLIErr(t, "save", "--git-hook"); code != 0 || out != "" || errText != "" {
		t.Errorf("save --git-hook, no value, no directory: exit %d, %q, %q", code, out, errText)
	}
}

// memDirListing gives each file below root with its content.
func memDirListing(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		b.WriteString(p + "\n" + string(data) + "\n")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// config set refuses a value of MEMSTATE_MEMDIR other than on and off, so a
// typo does not reach the file.
func TestConfigSetChecksTheMemDirValue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.env")
	t.Setenv("MEMSTATE_CONFIG", path)
	if code := cmdConfig([]string{"set", memDirSetting, "yes"}); code != 2 {
		t.Fatalf("config set %s yes: exit %d, want 2", memDirSetting, code)
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("config set wrote a bad value")
	}
	for _, v := range []string{"on", "off"} {
		if code := cmdConfig([]string{"set", memDirSetting, v}); code != 0 {
			t.Fatalf("config set %s %s: exit %d", memDirSetting, v, code)
		}
		values, err := parseConfigFile(path, os.Stderr)
		if err != nil || values[memDirSetting] != v {
			t.Fatalf("config set %s %s: the file holds %v (%v)", memDirSetting, v, values, err)
		}
	}
}

// The hooks that "init --hooks" wrote run the built binary. With the
// setting off, a commit gets no memory file and no output of memstate; with
// no value, git shows one line of the hook.
func TestGitHooksOfABuiltBinaryWithTheSettingOff(t *testing.T) {
	bin := buildDaemon(t)
	r := useMemRepo(t, "optout-git-repo")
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

	seedMemory(t, r.db, "optout_git_repo", "notes.a", "first")
	code, out, errText := runCLIErr(t, "init", "--hooks")
	if code == 1 && strings.Contains(errText, "does not run hooks from its config") {
		t.Skip("this git has no config hooks")
	}
	if code != 0 {
		t.Fatalf("init --hooks: exit %d\n%s\n%s", code, out, errText)
	}
	readme := filepath.Join(filepath.Dir(r.root), "README.md")
	commit := func(text, msg string) string {
		t.Helper()
		if err := os.WriteFile(readme, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		r.gitOut(t, "add", "README.md")
		return r.gitOut(t, "commit", "-q", "-m", msg)
	}
	commit("a\n", "first")

	seedMemory(t, r.db, "optout_git_repo", "notes.b", "second")
	setMemDir(t, "off")
	if out := commit("a\nb\n", "off"); out != "" {
		t.Errorf("a commit with the setting off printed:\n%s", out)
	}
	setMemDir(t, "")
	out = commit("a\nb\nc\n", "no value")
	if strings.Count(out, "\n") != 0 || !strings.Contains(out, memDirOnHelp) {
		t.Errorf("a commit with no value printed %q; want one line that names %q", out, memDirOnHelp)
	}
	for _, rev := range []string{"HEAD", "HEAD~1"} {
		if files := r.gitOut(t, "show", "--name-only", "--format=", rev); strings.Contains(files, "/notes/b.md") {
			t.Fatalf("commit %s holds the memory file of a save that is off:\n%s", rev, files)
		}
	}
	if status := r.gitOut(t, "status", "--porcelain"); status != "" {
		t.Fatalf("git status after the commits:\n%s", status)
	}
}
