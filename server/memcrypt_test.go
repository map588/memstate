package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

func genMemKey() *rapid.Generator[[]byte] {
	return rapid.SliceOfN(rapid.Byte(), memKeyBytes, memKeyBytes)
}

func mustCrypt(t fataler, key []byte) *memCrypt {
	c, err := newMemCrypt(key)
	if err != nil {
		t.Fatalf("crypt: %v", err)
	}
	return c
}

// open(seal(p)) = p for any text, and a change of any byte, another key or
// another path makes open fail.
func TestMemCryptRoundTripProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		c := mustCrypt(rt, genMemKey().Draw(rt, "key"))
		plain := rapid.SliceOf(rapid.Byte()).Draw(rt, "plain")
		rel := rapid.SampledFrom([]string{"alpha/0123.enc", "beta/0123.enc", "alpha/4567.enc"}).Draw(rt, "rel")
		sealed := c.seal(rel, plain)
		got, err := c.open(rel, sealed)
		if err != nil || !bytes.Equal(got, plain) {
			rt.Fatalf("open(seal(p)) = %q, %v; want %q", got, err, plain)
		}
		i := rapid.IntRange(0, len(sealed)-1).Draw(rt, "byte")
		changed := bytes.Clone(sealed)
		changed[i] ^= byte(rapid.IntRange(1, 255).Draw(rt, "flip"))
		if _, err := c.open(rel, changed); err == nil {
			rt.Fatalf("open accepted a change of byte %d", i)
		}
		other := mustCrypt(rt, genMemKey().Draw(rt, "other key"))
		if other.keyID() != c.keyID() {
			if _, err := other.open(rel, sealed); err == nil {
				rt.Fatal("another key opened the file")
			}
		}
		if _, err := c.open(rel+"x", sealed); err == nil {
			rt.Fatal("a moved file opened")
		}
		if bytes.Equal(c.seal(rel, plain), sealed) {
			rt.Fatal("two seals gave one ciphertext: the nonce is not random")
		}
	})
}

// parse(text(k)) = k, and the parser refuses any other shape without the
// text in its error.
func TestKeyTextRoundTripProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		key := genMemKey().Draw(rt, "key")
		text := memKeyText(key)
		if len(text) != 48 || !strings.HasPrefix(text, memKeyPrefix) {
			rt.Fatalf("key text %q", text)
		}
		got, err := parseMemKeyText("  " + text + "\n")
		if err != nil || !bytes.Equal(got, key) {
			rt.Fatalf("parse = %x, %v", got, err)
		}
		i := rapid.IntRange(0, len(text)-1).Draw(rt, "cut")
		for _, bad := range []string{text[:i], "msk2_" + text[5:], text[:len(text)-1] + "+", text + "A"} {
			_, err := parseMemKeyText(bad)
			if err == nil {
				rt.Fatalf("parse accepted %q", bad)
			}
			if len(bad) > 8 && strings.Contains(err.Error(), bad[5:]) {
				rt.Fatalf("the error holds the key text: %v", err)
			}
		}
	})
}

// After a save of an encrypted directory, no file name and no file holds a
// keypath or a content.
func TestEncryptedDirHidesTextProperty(t *testing.T) {
	useTestEncryption(t, true)
	base := t.TempDir()
	run := 0
	words := []string{"pricing_strategy", "acme_contract", "secret_launch"}
	rapid.Check(t, func(rt *rapid.T) {
		run++
		dir := filepath.Join(base, fmt.Sprint(run))
		s := openRunStore(rt, filepath.Join(dir, "a.db"))
		defer s.Close()
		root := filepath.Join(dir, memDirName)
		d := newTestMemDir(rt, root, "alpha")
		var secrets []string
		for i, n := 0, rapid.IntRange(1, 8).Draw(rt, "writes"); i < n; i++ {
			kp := "notes." + rapid.SampledFrom(words).Draw(rt, "keypath")
			content := rapid.SampledFrom(words).Draw(rt, "content") + " " + rapid.StringMatching("[a-z]{8,12}").Draw(rt, "text")
			if _, _, err := s.Write("p", kp, content, WriteMeta{Category: "decision", Topics: []string{"pricing_topic"}}, false); err != nil {
				rt.Fatal(err)
			}
			secrets = append(secrets, kp, content, "pricing_topic")
		}
		mustSave(rt, d, s)
		for rel, data := range dirSnapshot(rt, root) {
			if rel == memDirMarker {
				continue
			}
			if !strings.HasPrefix(rel, "alpha/") || filepath.Ext(rel) != memSealExt || len(filepath.Base(rel)) != memNameHex+len(memSealExt) {
				rt.Fatalf("file %s: not a sealed file of this host", rel)
			}
			for _, secret := range secrets {
				for _, part := range strings.Fields(secret) {
					if strings.Contains(rel, part) || strings.Contains(data, part) {
						rt.Fatalf("%s shows %q", rel, part)
					}
				}
			}
		}
	})
}

// The reader refuses a plain file in an encrypted directory, a sealed file
// in a plain directory, and a sealed file that someone moved, before any
// change of the store.
func TestEncryptedDirRefusesForeignFiles(t *testing.T) {
	useTestEncryption(t, true)
	setup := func(t *testing.T) (string, *memDir) {
		root := filepath.Join(t.TempDir(), memDirName)
		d := newTestMemDir(t, root, "alpha")
		s := newTestStore(t)
		writeAt(t, s, "p", "notes.a", "text", WriteMeta{}, false, 100)
		mustSave(t, d, s)
		return root, d
	}
	sealed := func(t *testing.T, root string) string {
		for rel := range dirSnapshot(t, root) {
			if filepath.Ext(rel) == memSealExt {
				return rel
			}
		}
		t.Fatal("no sealed file")
		return ""
	}
	cases := map[string]struct {
		change func(t *testing.T, root string, d *memDir)
		want   string
	}{
		"a plain file": {func(t *testing.T, root string, d *memDir) {
			data, err := encodeMemoryFile(ExportMemory{Keypath: "notes.b", Content: "forged", CreatedAt: 1}, vclock{"beta": 1})
			if err != nil {
				t.Fatal(err)
			}
			writeFileForTest(t, filepath.Join(root, "beta", "notes", "b.md"), data)
		}, "a plain memory file in an encrypted directory"},
		"a moved file": {func(t *testing.T, root string, d *memDir) {
			rel := sealed(t, root)
			if err := os.Rename(filepath.Join(root, rel), filepath.Join(root, "alpha", strings.Repeat("0", memNameHex)+memSealExt)); err != nil {
				t.Fatal(err)
			}
		}, "does not open"},
		"a file copied to another host": {func(t *testing.T, root string, d *memDir) {
			rel := sealed(t, root)
			data, err := os.ReadFile(filepath.Join(root, rel))
			if err != nil {
				t.Fatal(err)
			}
			writeFileForTest(t, filepath.Join(root, "beta", filepath.Base(rel)), data)
		}, "does not open"},
		"a sealed file under the name of another keypath": {func(t *testing.T, root string, d *memDir) {
			rel := "beta/" + d.crypt.fileName("notes.other")
			data, err := d.fileData(rel, ExportMemory{Keypath: "notes.a", Content: "x", CreatedAt: 1}, vclock{"beta": 1})
			if err != nil {
				t.Fatal(err)
			}
			writeFileForTest(t, filepath.Join(root, filepath.FromSlash(rel)), data)
		}, "does not agree with the keypath"},
		"a sealed file in a plain directory": {func(t *testing.T, root string, d *memDir) {
			d.crypt = nil
		}, "an encrypted memory file in a plain directory"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			root, d := setup(t)
			tc.change(t, root, d)
			if _, err := d.read(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("read: %v, want %q", err, tc.want)
			}
		})
	}
}

func writeFileForTest(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// A key in the key store has mode 0600 in a directory of mode 0700, and
// loadMemKey refuses a file that holds another key.
func TestMemKeyStore(t *testing.T) {
	dir := filepath.Join(t.TempDir(), memKeyDirName)
	key := newMemKey()
	path, err := saveMemKey(dir, key)
	if err != nil {
		t.Fatal(err)
	}
	c := mustCrypt(t, key)
	if filepath.Base(path) != c.keyID()+".key" {
		t.Fatalf("path %s", path)
	}
	if runtime.GOOS != "windows" {
		for p, want := range map[string]os.FileMode{path: 0o600, dir: 0o700} {
			if st, err := os.Stat(p); err != nil || st.Mode().Perm() != want {
				t.Fatalf("%s: mode %v, %v; want %v", p, st.Mode().Perm(), err, want)
			}
		}
	}
	if got, err := loadMemKey(dir, c.keyID()); err != nil || got.keyID() != c.keyID() {
		t.Fatalf("load: %v", err)
	}
	other := mustCrypt(t, newMemKey())
	if _, err := loadMemKey(dir, other.keyID()); err == nil || !strings.Contains(err.Error(), "has no key") {
		t.Fatalf("load of a missing key: %v", err)
	}
	if err := os.Rename(path, filepath.Join(dir, other.keyID()+".key")); err != nil {
		t.Fatal(err)
	}
	if _, err := loadMemKey(dir, other.keyID()); err == nil || !strings.Contains(err.Error(), "holds the key") {
		t.Fatalf("load of a file with another key: %v", err)
	}
}

// A person who can push but has no key can put an old file of another host
// back from git history. A machine that has loaded the newer file keeps the
// newer version: the clock of the old file is below its base.
func TestAnOldFileFromHistoryDoesNotRollBack(t *testing.T) {
	bothModes(t, anOldFileFromHistoryDoesNotRollBack)
}

func anOldFileFromHistoryDoesNotRollBack(t *testing.T) {
	w := newSyncWorld(t, t.TempDir(), []string{"alpha", "beta"})
	defer w.close()
	writeAt(t, w.stores[0], "p", "todo.k", "first", WriteMeta{}, false, 100)
	w.save(0)
	w.push(0)
	old := w.hostFiles(0, "alpha")
	writeAt(t, w.stores[0], "p", "todo.k", "second", WriteMeta{}, false, 200)
	w.save(0)
	w.push(0)
	w.pull(1)
	w.load(1)
	if got := contentOf(t, w.stores[1], "todo.k"); got != "second" {
		t.Fatalf("beta: %q", got)
	}
	w.remote["alpha"] = old
	w.pull(1)
	st := w.load(1)
	if got := contentOf(t, w.stores[1], "todo.k"); got != "second" {
		t.Fatalf("an old file rolled beta back to %q (%+v)", got, st)
	}
}
