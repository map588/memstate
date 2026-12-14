package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The install scripts put the daemon at <root>/server/memstated and the
// proxy at <root>/client/dist/index.js. Before 2026-12-12, memstated
// upgrade replaced only the daemon: an install by script then ran a new
// daemon with an old proxy until someone ran the install script again.

// bundleEntry is one entry of a test bundle. A typeflag of 0 is a file.
type bundleEntry struct {
	name     string
	body     string
	typeflag byte
	link     string
}

// makeBundle writes a gzip tar with the entries, in the form of the
// release target of the Makefile.
func makeBundle(t *testing.T, entries []bundleEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Mode: 0o644, Typeflag: e.typeflag, Linkname: e.link}
		switch {
		case e.typeflag == tar.TypeDir:
			h.Mode = 0o755
		case e.typeflag == 0:
			h.Typeflag = tar.TypeReg
			h.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// writeTree makes the files of a map below dir.
func writeTree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestInstallRoot(t *testing.T) {
	exe := "memstated"
	if os.PathSeparator == '\\' {
		exe += ".exe"
	}
	// The layout of install.sh and install.ps1.
	script := t.TempDir()
	writeTree(t, script, map[string]string{"server/" + exe: "", "client/dist/index.js": ""})
	if got := installRoot(filepath.Join(script, "server", exe)); got != script {
		t.Errorf("install by script: got %q, want %q", got, script)
	}
	// A source checkout has the same two paths and builds its proxy from
	// client/src: an upgrade must not write into it.
	checkout := t.TempDir()
	writeTree(t, checkout, map[string]string{"server/" + exe: "", "client/dist/index.js": "", "client/src/index.ts": ""})
	if got := installRoot(filepath.Join(checkout, "server", exe)); got != "" {
		t.Errorf("source checkout: got %q, want no install root", got)
	}
	// make install: the binary is in GOBIN, and the proxy is npm-linked.
	gobin := t.TempDir()
	writeTree(t, gobin, map[string]string{exe: ""})
	if got := installRoot(filepath.Join(gobin, exe)); got != "" {
		t.Errorf("GOBIN: got %q, want no install root", got)
	}
}

func TestUpgradeTargets(t *testing.T) {
	cases := []struct {
		name                  string
		latest, daemon, proxy string
		root                  bool
		wantDaemon, wantProxy bool
	}{
		{"both old", "0.14.0", "0.13.0", "0.13.0", true, true, true},
		// The case of 2026-12-09: an earlier upgrade replaced the daemon
		// only, and the proxy stayed on 0.10.1.
		{"daemon current, proxy old", "0.14.0", "0.14.0", "0.10.1", true, false, true},
		{"both current", "0.14.0", "0.14.0", "0.14.0", true, false, false},
		{"no install root", "0.14.0", "0.13.0", "", false, true, false},
		{"unreadable proxy version", "0.14.0", "0.14.0", "", true, false, true},
	}
	for _, c := range cases {
		d, p := upgradeTargets(c.latest, c.daemon, c.proxy, c.root)
		if d != c.wantDaemon || p != c.wantProxy {
			t.Errorf("%s: daemon=%v proxy=%v, want %v %v", c.name, d, p, c.wantDaemon, c.wantProxy)
		}
	}
}

func TestExtractBundleRefusesUnsafeEntries(t *testing.T) {
	for _, c := range []struct {
		name  string
		entry bundleEntry
	}{
		{"parent directory", bundleEntry{name: "../evil", body: "x"}},
		{"nested parent directory", bundleEntry{name: "client/../../evil", body: "x"}},
		{"absolute path", bundleEntry{name: "/tmp/evil", body: "x"}},
		{"symbolic link", bundleEntry{name: "client/link", typeflag: tar.TypeSymlink, link: "/etc/passwd"}},
		{"hard link", bundleEntry{name: "client/hard", typeflag: tar.TypeLink, link: "client/dist/index.js"}},
	} {
		src := filepath.Join(t.TempDir(), proxyBundleAsset)
		blob := makeBundle(t, []bundleEntry{{name: "client/dist/index.js", body: "proxy"}, c.entry})
		if err := os.WriteFile(src, blob, 0o644); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(t.TempDir(), "staged")
		if err := extractBundle(src, dir); err == nil {
			t.Errorf("%s: extractBundle accepted the entry %q", c.name, c.entry.name)
		}
		if _, err := os.Stat(dir); err == nil {
			t.Errorf("%s: a refused bundle left %s", c.name, dir)
		}
	}
}

// serveRelease serves a release with the bundle and a checksum list that
// describes sumsOf.
func serveRelease(t *testing.T, bundle, sumsOf []byte) *ghRelease {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/"+proxyBundleAsset, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(bundle) })
	mux.HandleFunc("/"+checksumAsset, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(sumsLine(sumsOf, proxyBundleAsset)))
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	blob, _ := json.Marshal(map[string]any{"tag_name": "v9.9.9", "assets": []map[string]string{
		{"name": proxyBundleAsset, "browser_download_url": ts.URL + "/" + proxyBundleAsset},
		{"name": checksumAsset, "browser_download_url": ts.URL + "/" + checksumAsset},
	}})
	var rel ghRelease
	if err := json.Unmarshal(blob, &rel); err != nil {
		t.Fatal(err)
	}
	return &rel
}

var oldInstall = map[string]string{
	"server/memstated":         "daemon",
	"client/package.json":      `{"name":"@memstate/mcp","version":"0.10.1"}`,
	"client/dist/index.js":     "old proxy",
	"client/dist/removed.js":   "a file that the new release does not have",
	"skill/SKILL.md":           "old skill",
	"configure-claude-hook.py": "old",
}

var newBundle = []bundleEntry{
	{name: "client/", typeflag: tar.TypeDir},
	{name: "client/package.json", body: `{"name":"@memstate/mcp","version":"9.9.9"}`},
	{name: "client/dist/index.js", body: "new proxy"},
	{name: "skill/SKILL.md", body: "new skill"},
	{name: "configure-claude-hook.py", body: "new"},
}

func TestUpgradeProxyReplacesTheBundle(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, oldInstall)
	bundle := makeBundle(t, newBundle)
	if err := upgradeProxy(serveRelease(t, bundle, bundle), root); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(root, "client", "dist", "index.js")); got != "new proxy" {
		t.Errorf("index.js = %q", got)
	}
	if got := proxyVersion(root); got != "9.9.9" {
		t.Errorf("proxyVersion = %q, want 9.9.9", got)
	}
	if got := readFile(t, filepath.Join(root, "skill", "SKILL.md")); got != "new skill" {
		t.Errorf("SKILL.md = %q", got)
	}
	if _, err := os.Stat(filepath.Join(root, "client", "dist", "removed.js")); err == nil {
		t.Error("a file of the old release is left in client/dist")
	}
	// The daemon binary is not in the bundle; upgrade replaces it apart.
	if got := readFile(t, filepath.Join(root, "server", "memstated")); got != "daemon" {
		t.Errorf("server/memstated = %q", got)
	}
	entries, _ := os.ReadDir(root)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if strings.Join(names, ",") != "client,configure-claude-hook.py,server,skill" {
		t.Errorf("root holds %v, want no staging or .old leftovers", names)
	}
}

func TestUpgradeProxyKeepsTheInstallOnABadBundle(t *testing.T) {
	cases := []struct {
		name    string
		bundle  []byte
		sumsOf  []byte
		wantErr string
	}{
		{"checksum mismatch", makeBundle(t, newBundle), []byte("other bytes"), "checksum mismatch"},
		{"no proxy in the bundle", makeBundle(t, []bundleEntry{{name: "skill/SKILL.md", body: "x"}}), nil, "client/dist/index.js"},
	}
	for _, c := range cases {
		root := t.TempDir()
		writeTree(t, root, oldInstall)
		sumsOf := c.sumsOf
		if sumsOf == nil {
			sumsOf = c.bundle
		}
		err := upgradeProxy(serveRelease(t, c.bundle, sumsOf), root)
		if err == nil || !strings.Contains(err.Error(), c.wantErr) {
			t.Errorf("%s: err = %v, want one that says %q", c.name, err, c.wantErr)
		}
		if got := readFile(t, filepath.Join(root, "client", "dist", "index.js")); got != "old proxy" {
			t.Errorf("%s: index.js = %q, want the old proxy", c.name, got)
		}
		entries, _ := os.ReadDir(root)
		if len(entries) != 4 {
			t.Errorf("%s: root holds %d entries, want the 4 of the old install", c.name, len(entries))
		}
	}
}

// A move that fails in the middle (Windows refuses to move a directory
// with an open file) puts each old entry back.
func TestInstallBundleRollsBack(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, oldInstall)
	staged := filepath.Join(t.TempDir(), "staged")
	writeTree(t, staged, map[string]string{"client/dist/index.js": "new proxy", "skill/SKILL.md": "new skill"})
	prev := moveEntry
	calls := 0
	moveEntry = func(from, to string) error {
		calls++
		if calls == 3 { // the old client is aside, the new one moves in, the old skill fails
			return errors.New("the file is in use")
		}
		return prev(from, to)
	}
	t.Cleanup(func() { moveEntry = prev })
	if err := installBundle(staged, root); err == nil {
		t.Fatal("installBundle reported no error")
	}
	if got := readFile(t, filepath.Join(root, "client", "dist", "index.js")); got != "old proxy" {
		t.Errorf("index.js = %q, want the old proxy back", got)
	}
	if got := readFile(t, filepath.Join(root, "skill", "SKILL.md")); got != "old skill" {
		t.Errorf("SKILL.md = %q, want the old skill", got)
	}
	entries, _ := os.ReadDir(root)
	if len(entries) != 4 {
		t.Errorf("root holds %d entries, want the 4 of the old install", len(entries))
	}
}

// A rollback whose move fails too says so, and names the entry that stays
// aside. Before 2026-12-13 the error named only the first failure, and the
// user did not learn that the install had no client directory.
func TestInstallBundleReportsAFailedRollback(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, oldInstall)
	staged := filepath.Join(t.TempDir(), "staged")
	writeTree(t, staged, map[string]string{"client/dist/index.js": "new proxy", "skill/SKILL.md": "new skill"})
	prev := moveEntry
	calls := 0
	moveEntry = func(from, to string) error {
		calls++
		// 1: the old client goes aside, 2: the new client moves in,
		// 3: the old skill fails, 4: the old client fails to come back.
		if calls == 3 || calls == 4 {
			return errors.New("the file is in use")
		}
		return prev(from, to)
	}
	t.Cleanup(func() { moveEntry = prev })
	err := installBundle(staged, root)
	if err == nil {
		t.Fatal("installBundle reported no error")
	}
	aside := filepath.Join(root, "client.old")
	if msg := err.Error(); !strings.Contains(msg, "rollback failed") || !strings.Contains(msg, aside) || !strings.Contains(msg, "install script") {
		t.Errorf("error = %q, want the failed rollback and %s", msg, aside)
	}
	if got := readFile(t, filepath.Join(aside, "dist", "index.js")); got != "old proxy" {
		t.Errorf("the old client at %s: %q", aside, got)
	}
}
