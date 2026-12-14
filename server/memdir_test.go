package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// genMemory gives a memory as a memory file can hold it: version 1, and a
// tombstone with no content and no labels.
func genMemory() *rapid.Generator[ExportMemory] {
	content := rapid.OneOf(
		rapid.String(),
		rapid.Map(rapid.SliceOf(rapid.Byte()), func(b []byte) string { return string(b) }),
		rapid.SampledFrom([]string{
			"", "\n", "text\n\n", "---", "---\nkeypath: \"x\"\n---\n", "a\r\nb\r\n",
			"<<<<<<< HEAD\na\n=======\nb\n>>>>>>> other", "# Title\n\ntext & <tag>",
		}),
	)
	return rapid.Custom(func(t *rapid.T) ExportMemory {
		m := ExportMemory{
			Keypath:   rapid.StringN(1, -1, -1).Draw(t, "keypath"),
			Version:   1,
			CreatedAt: rapid.Int64Range(0, 253402300799).Draw(t, "updated"),
		}
		if rapid.Bool().Draw(t, "deleted") {
			m.Tombstone = true
			return m
		}
		m.Content = content.Draw(t, "content")
		m.Category = rapid.String().Draw(t, "category")
		if topics := rapid.SliceOfN(rapid.String(), 0, 4).Draw(t, "topics"); len(topics) > 0 {
			m.Topics = topics
		}
		m.Source = rapid.String().Draw(t, "source")
		return m
	})
}

// genClock gives a valid clock of one to three hosts.
func genClock() *rapid.Generator[vclock] {
	return rapid.Custom(func(t *rapid.T) vclock {
		c := vclock{}
		for _, h := range rapid.SliceOfNDistinct(rapid.SampledFrom([]string{"alpha", "beta", "gamma"}), 1, 3, rapid.ID[string]).Draw(t, "hosts") {
			c[h] = rapid.Uint64Range(1, 9).Draw(t, "counter "+h)
		}
		return c
	})
}

// A memory file must give back the memory and the clock that made it, for
// each content: the reader must not take a "---" line or a line end of the
// content for a part of the file.
func TestMemoryFileRoundTripProperty(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		m := genMemory().Draw(t, "memory")
		clock := genClock().Draw(t, "clock")
		data, err := encodeMemoryFile(m, clock)
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		got, gotClock, err := decodeMemoryFile(data)
		if err != nil {
			t.Fatalf("decode: %v\n%s", err, data)
		}
		if !reflect.DeepEqual(got, m) || !reflect.DeepEqual(gotClock, clock) {
			t.Fatalf("round trip:\n got %#v %v\nwant %#v %v\n%s", got, gotClock, m, clock, data)
		}
		again, err := encodeMemoryFile(got, gotClock)
		if err != nil || string(again) != string(data) {
			t.Fatalf("the second encode differs (err=%v):\n%s\n%s", err, data, again)
		}
	})
}

func TestMemoryFileExample(t *testing.T) {
	data, err := encodeMemoryFile(ExportMemory{
		Keypath: "decisions.use_wal", Content: "WAL, because <readers> & writers", Version: 7,
		Category: "decision", Topics: []string{"storage", "sqlite"}, Source: "session 2026_12_08",
		CreatedAt: 1796738602,
	}, vclock{"beta": 1, "alpha": 2})
	if err != nil {
		t.Fatal(err)
	}
	want := "---\n" +
		"keypath: \"decisions.use_wal\"\n" +
		"updated: \"2026-12-08T14:03:22Z\"\n" +
		"clock: {\"alpha\":2,\"beta\":1}\n" +
		"category: \"decision\"\n" +
		"topics: [\"storage\",\"sqlite\"]\n" +
		"source: \"session 2026_12_08\"\n" +
		"---\n" +
		"WAL, because <readers> & writers\n"
	if string(data) != want {
		t.Fatalf("got:\n%s\nwant:\n%s", data, want)
	}
	tomb, err := encodeMemoryFile(ExportMemory{Keypath: "todo.a", Tombstone: true, CreatedAt: 1796738602}, vclock{"alpha": 1})
	if err != nil || string(tomb) != "---\nkeypath: \"todo.a\"\nupdated: \"2026-12-08T14:03:22Z\"\nclock: {\"alpha\":1}\ndeleted: true\n---\n" {
		t.Fatalf("tombstone (err=%v):\n%s", err, tomb)
	}
}

func TestMemoryFileRefusesBadText(t *testing.T) {
	const head = "---\nkeypath: \"a.b\"\nupdated: \"2026-12-08T14:03:22Z\"\n"
	bad := map[string]string{
		"no header":                  "text\n",
		"empty file":                 "",
		"header not closed":          head,
		"unknown key":                head + "host: \"x\"\n---\nbody\n",
		"key two times":              head + "keypath: \"a.c\"\n---\nbody\n",
		"no keypath":                 "---\nupdated: \"2026-12-08T14:03:22Z\"\n---\nbody\n",
		"empty keypath":              "---\nkeypath: \"\"\nupdated: \"2026-12-08T14:03:22Z\"\n---\nbody\n",
		"no time":                    "---\nkeypath: \"a.b\"\n---\nbody\n",
		"time is not RFC 3339":       "---\nkeypath: \"a.b\"\nupdated: \"yesterday\"\n---\nbody\n",
		"value is not JSON":          "---\nkeypath: a.b\nupdated: \"2026-12-08T14:03:22Z\"\n---\nbody\n",
		"value of another type":      head + "topics: \"storage\"\n---\nbody\n",
		"line with no value":         head + "category\n---\nbody\n",
		"deleted with a body":        head + "deleted: true\n---\nbody\n",
		"CRLF line ends":             strings.ReplaceAll(head+"---\nbody\n", "\n", "\r\n"),
		"conflict markers at line 1": "<<<<<<< HEAD\n" + head + "---\nbody\n",
		"conflict markers in the header": "---\nkeypath: \"a.b\"\n<<<<<<< HEAD\nupdated: \"2026-12-08T14:03:22Z\"\n=======\n" +
			"updated: \"2026-12-09T14:03:22Z\"\n>>>>>>> other\n---\nbody\n",
		"clock is not an object": head + "clock: [1]\n---\nbody\n",
		"clock with no host":     head + "clock: {}\n---\nbody\n",
		"clock with a zero":      head + "clock: {\"alpha\":0}\n---\nbody\n",
		"clock with a bad host":  head + "clock: {\"../x\":1}\n---\nbody\n",
		"clock with a negative":  head + "clock: {\"alpha\":-1}\n---\nbody\n",
		"clock is null":          head + "clock: null\n---\nbody\n",
	}
	for name, text := range bad {
		if m, _, err := decodeMemoryFile([]byte(text)); err == nil {
			t.Errorf("%s: no error, got %+v", name, m)
		}
	}
	for name, c := range map[string]struct {
		m     ExportMemory
		clock vclock
	}{
		"keypath is not UTF-8": {ExportMemory{Keypath: "a\xff", CreatedAt: 1}, vclock{"alpha": 1}},
		"topic is not UTF-8":   {ExportMemory{Keypath: "a", Topics: []string{"\xff"}, CreatedAt: 1}, vclock{"alpha": 1}},
		"time out of range":    {ExportMemory{Keypath: "a", CreatedAt: 1 << 60}, vclock{"alpha": 1}},
		"no clock":             {ExportMemory{Keypath: "a", CreatedAt: 1}, nil},
	} {
		if data, err := encodeMemoryFile(c.m, c.clock); err == nil {
			t.Errorf("%s: no error, got %q", name, data)
		}
	}
}

// genAnyKeypath gives keypaths that are near to each other: equal when case
// is ignored, with device names, path characters and long segments.
func genAnyKeypath() *rapid.Generator[string] {
	part := rapid.SampledFrom([]string{
		"a", "A", "b", "notes", "Notes", "NOTES", "con", "CON", "nul", "com1", "lpt9", "com10",
		"x-y", "x_y", "2026-04-21", "", " ", "/", "..", "@", "é", "É", "日本", "a/b", "a\\b",
		strings.Repeat("k", 100), strings.Repeat("k", 200),
	})
	built := rapid.Map(rapid.SliceOfN(part, 1, 5), func(parts []string) string {
		return strings.Join(parts, ".")
	})
	return rapid.OneOf(built, rapid.String())
}

var memoryPathRE = regexp.MustCompile(`^(@/[0-9a-f]{32}|[a-z0-9_-]+(/[a-z0-9_-]+)*)\.md$`)

// The path of a memory file must be safe for each keypath that a store can
// hold, and two keypaths must not get one file on a file system that
// ignores case.
func TestMemoryPathProperty(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		a := genAnyKeypath().Draw(t, "a")
		b := genAnyKeypath().Draw(t, "b")
		pa, pb := memoryPath(a), memoryPath(b)
		for _, p := range []string{pa, pb} {
			if !memoryPathRE.MatchString(p) {
				t.Fatalf("path %q has a part that is not portable", p)
			}
			if !filepath.IsLocal(filepath.FromSlash(p)) {
				t.Fatalf("path %q leaves the directory", p)
			}
			if len(p) > maxPortableKeypath+len(memFileExt) {
				t.Fatalf("path %q is too long", p)
			}
			for _, part := range strings.Split(strings.TrimSuffix(p, memFileExt), "/") {
				if isWindowsDevice(part) {
					t.Fatalf("path %q holds the device name %q", p, part)
				}
			}
		}
		if a != b && strings.EqualFold(pa, pb) {
			t.Fatalf("%q and %q get one file: %q, %q", a, b, pa, pb)
		}
		if memoryPath(a) != pa {
			t.Fatalf("the path of %q is not stable", a)
		}
	})
}

func TestMemoryPathExamples(t *testing.T) {
	for keypath, want := range map[string]string{
		"decisions.use_wal":                "decisions/use_wal.md",
		"decisions":                        "decisions.md",
		"session.2026-04-21.closing_state": "session/2026-04-21/closing_state.md",
	} {
		if got := memoryPath(keypath); got != want {
			t.Errorf("%s: got %q, want %q", keypath, got, want)
		}
	}
	for _, keypath := range []string{"Notes.todo", "aux.x", "a..b", "x/y", "日本.a", strings.Repeat("k", 181)} {
		if got := memoryPath(keypath); !strings.HasPrefix(got, memOtherDir+"/") {
			t.Errorf("%q must get a hash name, got %q", keypath, got)
		}
	}
}

// fataler is the part of testing.T and rapid.T that the helpers use.
type fataler interface {
	Fatalf(format string, args ...any)
}

// writeAt writes one version with a given time, as a machine whose clock
// shows that time.
func writeAt(t fataler, s *Store, project, keypath, content string, meta WriteMeta, tombstone bool, at int64) {
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := ensureProject(tx, project); err != nil {
		t.Fatalf("project: %v", err)
	}
	if _, _, err := writeExecAt(tx, project, keypath, content, meta, tombstone, at); err != nil {
		t.Fatalf("write %s: %v", keypath, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

// newTestMemDir makes a memory directory of format 2 at root and opens it
// as the machine with the host slug host.
func newTestMemDir(t fataler, root string, host string) *memDir {
	cfg := memDirConfig{Format: memDirFormat, FormatVersion: memDirFormatVersion}
	if err := writeMemDirConfig(root, cfg); err != nil {
		t.Fatalf("marker: %v", err)
	}
	return &memDir{root: root, host: host, crypt: testMemCrypt}
}

// testMemCrypt is the cipher of the directories of newTestMemDir: nil for
// plain directories. useTestEncryption sets it, so that a test runs on
// plain and on encrypted directories.
var testMemCrypt *memCrypt

// useTestEncryption makes newTestMemDir make encrypted directories, or
// plain ones. The test sets it back to plain at its end.
func useTestEncryption(t *testing.T, encrypted bool) {
	t.Helper()
	t.Cleanup(func() { testMemCrypt = nil })
	testMemCrypt = nil
	if encrypted {
		key := make([]byte, memKeyBytes)
		for i := range key {
			key[i] = byte(i)
		}
		c, err := newMemCrypt(key)
		if err != nil {
			t.Fatal(err)
		}
		testMemCrypt = c
	}
}

// bothModes runs a test on plain and on encrypted directories.
func bothModes(t *testing.T, test func(t *testing.T)) {
	for _, encrypted := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain", true: "encrypted"}[encrypted], func(t *testing.T) {
			useTestEncryption(t, encrypted)
			test(t)
		})
	}
}

// liveState gives the live memories of a project as text, one entry for
// one keypath: all that a memory file carries.
func liveState(t fataler, s *Store, project string) map[string]string {
	live, err := s.List(project, "")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	state := map[string]string{}
	for _, m := range live {
		state[m.Keypath] = fmt.Sprintf("%q %q %q %q %d", m.Content, m.Category, m.Topics, m.Source, m.CreatedAt)
	}
	return state
}

// dirSnapshot gives the text of each file below root.
func dirSnapshot(t fataler, root string) map[string]string {
	snapshot := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		snapshot[filepath.ToSlash(rel)] = string(data)
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	return snapshot
}

func mustSave(t fataler, d *memDir, s *Store) *SaveStats {
	st, err := d.save(s, "p")
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	return st
}

func mustLoad(t fataler, d *memDir, s *Store) *LoadStats {
	st, err := d.load(s, "p")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	return st
}

func openRunStore(t fataler, path string) *Store {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("directory: %v", err)
	}
	s, err := OpenStore(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return s
}

// contentOf gives the live content of a keypath, or "<none>".
func contentOf(t fataler, s *Store, kp string) string {
	m, err := s.GetLatest("p", kp)
	if err != nil {
		t.Fatalf("latest: %v", err)
	}
	if m == nil || m.Tombstone {
		return "<none>"
	}
	return m.Content
}

// A save and a load into an empty store must give that store the live
// memories of the first one, for each keypath and content that a store can
// hold. A second save and a second load must change nothing.
func TestSaveLoadRoundTripProperty(t *testing.T) { bothModes(t, saveLoadRoundTripProperty) }

func saveLoadRoundTripProperty(t *testing.T) {
	base := t.TempDir()
	run := 0
	keys := []string{"a", "a.b", "notes.x", "Notes.x", "todo.con", "x-y.z", "日本.a"}
	contents := []string{"one", "two\nlines\n", "---\nkeypath: \"x\"\n---\n", "a\r\nb", "", "# Title\n\ntext & <tag>"}
	rapid.Check(t, func(rt *rapid.T) {
		run++
		dir := filepath.Join(base, fmt.Sprint(run))
		a := openRunStore(rt, filepath.Join(dir, "a.db"))
		defer a.Close()
		b := openRunStore(rt, filepath.Join(dir, "b.db"))
		defer b.Close()
		root := filepath.Join(dir, memDirName)
		da, db := newTestMemDir(rt, root, "alpha"), newTestMemDir(rt, root, "beta")
		for i, n := 0, rapid.IntRange(0, 20).Draw(rt, "writes"); i < n; i++ {
			kp := rapid.SampledFrom(keys).Draw(rt, "keypath")
			if rapid.IntRange(0, 4).Draw(rt, "delete") == 0 {
				_, _, _ = a.Write("p", kp, "", WriteMeta{}, true)
				continue
			}
			meta := WriteMeta{
				Source:   rapid.SampledFrom([]string{"", "session 1"}).Draw(rt, "source"),
				Category: rapid.SampledFrom([]string{"", "decision"}).Draw(rt, "category"),
				Topics:   rapid.SampledFrom([][]string{nil, {"a"}, {"b_c", "a"}}).Draw(rt, "topics"),
			}
			if _, _, err := a.Write("p", kp, rapid.SampledFrom(contents).Draw(rt, "content"), meta, false); err != nil {
				rt.Fatalf("write: %v", err)
			}
		}
		want := liveState(rt, a, "p")

		st := mustSave(rt, da, a)
		if st.Added != len(want) || st.changes() != len(want) {
			rt.Fatalf("first save: %+v, want %d added", st, len(want))
		}
		mustLoad(rt, db, b)
		if got := liveState(rt, b, "p"); !reflect.DeepEqual(got, want) {
			rt.Fatalf("the second store differs:\n got %v\nwant %v", got, want)
		}

		files := dirSnapshot(rt, root)
		for i, s := range []*Store{a, b} {
			d := []*memDir{da, db}[i]
			if st := mustSave(rt, d, s); st.changes() != 0 || st.Unchanged != len(want) {
				rt.Fatalf("a second save wrote: %+v", st)
			}
			if st := mustLoad(rt, d, s); st.Restored+st.Updated+st.Deleted != 0 || st.Unchanged != len(want) || len(st.Conflicts) != 0 {
				rt.Fatalf("a second load changed the store, or did not see each memory as unchanged: %+v", st)
			}
		}
		if after := dirSnapshot(rt, root); !reflect.DeepEqual(after, files) {
			rt.Fatalf("a second save changed the directory:\n%v\n%v", files, after)
		}
		if got := liveState(rt, b, "p"); !reflect.DeepEqual(got, want) {
			rt.Fatalf("a second load changed the second store:\n got %v\nwant %v", got, want)
		}
	})
}

// syncWorld is machines, each with its own store and its own clone of the
// memory directory, and a remote that holds the last pushed directory of
// each host. Each host writes only its own directory, so a git merge is
// the union of the host directories: a push copies the host directory of
// a machine to the remote, and a pull copies each other host directory
// from the remote. That is what git does with these files.
type syncWorld struct {
	t       fataler
	hosts   []string
	stores  []*Store
	dirs    []*memDir
	remote  map[string]map[string]string // host -> file below its directory -> text
	commits [][]map[string]string        // machine -> each directory that it pushed
}

func newSyncWorld(t fataler, base string, hosts []string) *syncWorld {
	w := &syncWorld{t: t, hosts: hosts, remote: map[string]map[string]string{}, commits: make([][]map[string]string, len(hosts))}
	for _, h := range hosts {
		s := openRunStore(t, filepath.Join(base, h+".db"))
		w.stores = append(w.stores, s)
		w.dirs = append(w.dirs, newTestMemDir(t, filepath.Join(base, h, memDirName), h))
	}
	return w
}

func (w *syncWorld) close() {
	for _, s := range w.stores {
		s.Close()
	}
}

// hostFiles gives the files below one host directory of a clone.
func (w *syncWorld) hostFiles(machine int, host string) map[string]string {
	out := map[string]string{}
	for rel, text := range dirSnapshot(w.t, w.dirs[machine].root) {
		if rest, ok := strings.CutPrefix(rel, host+"/"); ok {
			out[rest] = text
		}
	}
	return out
}

// foreign gives the files of a clone that its machine must not change.
func (w *syncWorld) foreign(machine int) map[string]string {
	files := dirSnapshot(w.t, w.dirs[machine].root)
	for rel := range files {
		if strings.HasPrefix(rel, w.hosts[machine]+"/") {
			delete(files, rel)
		}
	}
	return files
}

func (w *syncWorld) push(machine int) {
	w.remote[w.hosts[machine]] = w.hostFiles(machine, w.hosts[machine])
	w.commits[machine] = append(w.commits[machine], dirSnapshot(w.t, w.dirs[machine].root))
}

// checkout puts the directory of a machine back to one that it pushed
// before, as a git checkout or a reset of an older commit does.
func (w *syncWorld) checkout(machine, commit int) {
	root := w.dirs[machine].root
	entries, err := os.ReadDir(root)
	if err != nil {
		w.t.Fatalf("checkout: %v", err)
	}
	for _, e := range entries {
		if e.IsDir() {
			if err := os.RemoveAll(filepath.Join(root, e.Name())); err != nil {
				w.t.Fatalf("checkout: %v", err)
			}
		}
	}
	for rel, text := range w.commits[machine][commit] {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			w.t.Fatalf("checkout: %v", err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			w.t.Fatalf("checkout: %v", err)
		}
	}
}

// agrees checks that, after a load, the directory gives the state of the
// store for each keypath that is not a conflict: a live memory of the
// store has a file, and the truth of each keypath is the store state.
func (w *syncWorld) agrees(machine int, conflicts []string) {
	files, err := w.dirs[machine].read()
	if err != nil {
		w.t.Fatalf("read: %v", err)
	}
	current, err := latestVersions(w.stores[machine], "p")
	if err != nil {
		w.t.Fatalf("latest: %v", err)
	}
	for kp, m := range current {
		if _, ok := files[kp]; !ok && !m.Tombstone {
			w.t.Fatalf("%s: the store holds %s and the directory has no file", w.hosts[machine], kp)
		}
	}
	for kp, group := range files {
		if slices.Contains(conflicts, kp) {
			continue
		}
		head, _, conflict := truthOf(group)
		if conflict {
			w.t.Fatalf("%s: %s is a conflict that the load did not list", w.hosts[machine], kp)
		}
		m, held := current[kp]
		if !held && head.mem.Tombstone {
			continue
		}
		if !held || stateHash(&m) != stateHash(&head.mem) {
			w.t.Fatalf("%s: the directory gives %q for %s, the store %q", w.hosts[machine], head.mem.Content, kp, m.Content)
		}
	}
}

func (w *syncWorld) pull(machine int) {
	root := w.dirs[machine].root
	for _, h := range w.hosts {
		if h == w.hosts[machine] {
			continue
		}
		if err := os.RemoveAll(filepath.Join(root, h)); err != nil {
			w.t.Fatalf("pull: %v", err)
		}
		for rel, text := range w.remote[h] {
			path := filepath.Join(root, h, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				w.t.Fatalf("pull: %v", err)
			}
			if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
				w.t.Fatalf("pull: %v", err)
			}
		}
	}
}

// save and load check that the machine changes no file of another host.
func (w *syncWorld) save(machine int) *SaveStats {
	before := w.foreign(machine)
	st := mustSave(w.t, w.dirs[machine], w.stores[machine])
	if after := w.foreign(machine); !reflect.DeepEqual(after, before) {
		w.t.Fatalf("%s changed a file of another host", w.hosts[machine])
	}
	return st
}

func (w *syncWorld) load(machine int) *LoadStats {
	before := w.foreign(machine)
	st := mustLoad(w.t, w.dirs[machine], w.stores[machine])
	if after := w.foreign(machine); !reflect.DeepEqual(after, before) {
		w.t.Fatalf("%s changed a file of another host", w.hosts[machine])
	}
	return st
}

// state gives the live content of each keypath of one store.
func (w *syncWorld) state(machine int) map[string]string {
	live, err := w.stores[machine].List("p", "")
	if err != nil {
		w.t.Fatalf("list: %v", err)
	}
	out := map[string]string{}
	for _, m := range live {
		out[m.Keypath] = m.Content + " / " + m.Category
	}
	return out
}

// Three machines write, delete, save, load, push and pull in any order. At
// the end, after rounds of pull, load and push:
//   - no machine changed a file of another host;
//   - every machine sees the same conflicts;
//   - every machine holds the same state of each keypath with no conflict,
//     and that state is one that a machine wrote (nothing is invented);
//   - the last round changes nothing.
func TestMachinesConvergeProperty(t *testing.T) { bothModes(t, machinesConvergeProperty) }

func machinesConvergeProperty(t *testing.T) {
	base := t.TempDir()
	run := 0
	keys := []string{"a", "a.b", "n.x", "N.x", "todo.k"}
	rapid.Check(t, func(rt *rapid.T) {
		run++
		w := newSyncWorld(rt, filepath.Join(base, fmt.Sprint(run)), []string{"alpha", "beta", "gamma"})
		defer w.close()
		written := map[string]bool{} // keypath + " = " + state
		for i, n := 0, rapid.IntRange(1, 50).Draw(rt, "steps"); i < n; i++ {
			machine := rapid.IntRange(0, 2).Draw(rt, "machine")
			s := w.stores[machine]
			kp := rapid.SampledFrom(keys).Draw(rt, "keypath")
			switch rapid.IntRange(0, 9).Draw(rt, "step") {
			case 0, 1:
				content := rapid.SampledFrom([]string{"one", "two", "three"}).Draw(rt, "content")
				category := rapid.SampledFrom([]string{"", "decision"}).Draw(rt, "category")
				// A random time: the clocks of computers do not agree, and
				// the version vector, not the time, must decide.
				writeAt(rt, s, "p", kp, content, WriteMeta{Category: category}, false, int64(rapid.IntRange(1, 1000).Draw(rt, "time")))
				written[kp+" = "+content+" / "+category] = true
			case 2:
				if m, _ := s.GetLatest("p", kp); m != nil && !m.Tombstone {
					if _, _, err := s.Delete("p", kp); err != nil {
						rt.Fatalf("delete: %v", err)
					}
				}
			case 3:
				w.save(machine)
			case 4:
				st := w.load(machine)
				w.agrees(machine, st.Conflicts)
			case 5:
				w.push(machine)
			case 6, 7:
				w.pull(machine)
			case 8:
				if n := len(w.commits[machine]); n > 0 {
					w.checkout(machine, rapid.IntRange(0, n-1).Draw(rt, "commit"))
				}
			case 9:
				// A person resolves each conflict of this machine with one
				// of its options.
				var answers []mergeAnswer
				for _, c := range w.plan(machine).Conflicts {
					o := rapid.SampledFrom(c.Options).Draw(rt, "option")
					answers = append(answers, mergeAnswer{Keypath: c.Keypath, Guard: c.Guard, Take: o.ID})
				}
				if res := w.apply(machine, answers); len(res.Resolved) != len(answers) {
					rt.Fatalf("%s: answers of a fresh plan did not apply: %+v", w.hosts[machine], res)
				}
			}
		}
		round := func() []*LoadStats {
			var out []*LoadStats
			for m := range w.hosts {
				w.pull(m)
				st := w.load(m)
				w.agrees(m, st.Conflicts)
				out = append(out, st)
				w.push(m)
			}
			return out
		}
		for range 3 {
			round()
		}
		final := round()
		conflicts := final[0].Conflicts
		for m := range w.hosts {
			if !slices.Equal(final[m].Conflicts, conflicts) {
				rt.Fatalf("%s sees the conflicts %v, %s sees %v", w.hosts[m], final[m].Conflicts, w.hosts[0], conflicts)
			}
			if st := final[m]; st.Restored+st.Updated+st.Deleted != 0 || st.Saved.changes() != 0 {
				rt.Fatalf("%s: the last round changed something: %+v %+v", w.hosts[m], st, st.Saved)
			}
		}
		// Each machine removed its own file of each keypath where a file of
		// another host supersedes it.
		for m, d := range w.dirs {
			files, err := d.read()
			if err != nil {
				rt.Fatalf("read: %v", err)
			}
			for kp, group := range files {
				own := d.ownFile(group)
				if own != nil && slices.ContainsFunc(group, func(g dirFile) bool { return own.clock.less(g.clock) }) {
					rt.Fatalf("%s keeps its superseded file of %s", w.hosts[m], kp)
				}
			}
		}
		// "newest" on each machine, from the same files, selects the same
		// version: after it no conflict is left and the machines agree.
		if len(conflicts) > 0 {
			for m := range w.hosts {
				w.resolve(m, "newest")
			}
			for m, left := range w.exchange() {
				if len(left) != 0 {
					rt.Fatalf("%s: conflicts %v after newest on each machine", w.hosts[m], left)
				}
			}
			for m := range w.hosts {
				if !reflect.DeepEqual(w.state(m), w.state(0)) {
					rt.Fatalf("%s and %s differ after newest:\n%v\n%v", w.hosts[m], w.hosts[0], w.state(m), w.state(0))
				}
			}
		}
		want := w.state(0)
		for kp := range want {
			if slices.Contains(conflicts, kp) {
				delete(want, kp)
			}
		}
		for kp, state := range want {
			if !written[kp+" = "+state] {
				rt.Fatalf("%s holds %q, which no machine wrote", kp, state)
			}
		}
		for m := range w.hosts {
			got := w.state(m)
			for kp := range got {
				if slices.Contains(conflicts, kp) {
					delete(got, kp)
				}
			}
			if !reflect.DeepEqual(got, want) {
				rt.Fatalf("%s and %s differ outside the conflicts %v:\n%v\n%v", w.hosts[m], w.hosts[0], conflicts, got, want)
			}
		}
	})
}

// When each machine pulls and loads before it changes a memory, and loads
// and pushes after, no two changes are concurrent. Then no load may report
// a conflict, also when a machine checks out an older directory or loses
// its directory between the turns, and each machine ends with the state of
// the last change.
func TestSequentialChangesNeverConflictProperty(t *testing.T) {
	bothModes(t, sequentialChangesNeverConflictProperty)
}

func sequentialChangesNeverConflictProperty(t *testing.T) {
	base := t.TempDir()
	run := 0
	keys := []string{"a", "n.x", "todo.k"}
	rapid.Check(t, func(rt *rapid.T) {
		run++
		w := newSyncWorld(rt, filepath.Join(base, fmt.Sprint(run)), []string{"alpha", "beta", "gamma"})
		defer w.close()
		turn := func(m int) {
			w.pull(m)
			if st := w.load(m); len(st.Conflicts) != 0 {
				rt.Fatalf("%s: conflicts %v with no concurrent change", w.hosts[m], st.Conflicts)
			}
		}
		for i, n := 0, rapid.IntRange(1, 30).Draw(rt, "turns"); i < n; i++ {
			m := rapid.IntRange(0, 2).Draw(rt, "machine")
			switch rapid.IntRange(0, 5).Draw(rt, "disturb") {
			case 0:
				if c := len(w.commits[m]); c > 0 {
					w.checkout(m, rapid.IntRange(0, c-1).Draw(rt, "commit"))
				}
			case 1:
				if err := os.RemoveAll(w.dirs[m].root); err != nil {
					rt.Fatal(err)
				}
				newTestMemDir(rt, w.dirs[m].root, w.hosts[m])
			}
			turn(m)
			kp := rapid.SampledFrom(keys).Draw(rt, "keypath")
			s := w.stores[m]
			if rapid.IntRange(0, 3).Draw(rt, "delete") == 0 {
				if cur, _ := s.GetLatest("p", kp); cur != nil && !cur.Tombstone {
					if _, _, err := s.Delete("p", kp); err != nil {
						rt.Fatal(err)
					}
				}
			} else {
				content := rapid.SampledFrom([]string{"one", "two", "three"}).Draw(rt, "content")
				if _, _, err := s.Write("p", kp, content, WriteMeta{}, false); err != nil {
					rt.Fatal(err)
				}
			}
			turn(m)
			w.push(m)
		}
		for range 2 {
			for m := range w.hosts {
				turn(m)
				w.push(m)
			}
		}
		want := w.state(0)
		for m := range w.hosts {
			if got := w.state(m); !reflect.DeepEqual(got, want) {
				rt.Fatalf("%s and %s differ:\n%v\n%v", w.hosts[m], w.hosts[0], got, want)
			}
		}
	})
}

// Two machines change one memory and neither saw the change of the other:
// a conflict. Each store keeps its version, and nothing is lost. An equal
// change on both machines is not a conflict.
func TestChangesThatDidNotSeeEachOtherAreAConflict(t *testing.T) {
	w := newSyncWorld(t, t.TempDir(), []string{"alpha", "beta"})
	defer w.close()
	writeAt(t, w.stores[0], "p", "todo.k", "start", WriteMeta{}, false, 100)
	writeAt(t, w.stores[0], "p", "todo.same", "start", WriteMeta{}, false, 100)
	w.save(0)
	w.push(0)
	w.pull(1)
	w.load(1)
	writeAt(t, w.stores[0], "p", "todo.k", "from alpha", WriteMeta{}, false, 200)
	writeAt(t, w.stores[1], "p", "todo.k", "from beta", WriteMeta{}, false, 300)
	writeAt(t, w.stores[0], "p", "todo.same", "both", WriteMeta{}, false, 200)
	writeAt(t, w.stores[1], "p", "todo.same", "both", WriteMeta{}, false, 300)
	for m := range 2 {
		w.save(m)
		w.push(m)
	}
	for m, want := range []string{"from alpha", "from beta"} {
		w.pull(m)
		st := w.load(m)
		if !slices.Equal(st.Conflicts, []string{"todo.k"}) {
			t.Fatalf("%s: conflicts %v, want [todo.k]", w.hosts[m], st.Conflicts)
		}
		if got := contentOf(t, w.stores[m], "todo.k"); got != want {
			t.Fatalf("%s: the store must keep its version in a conflict: %q", w.hosts[m], got)
		}
		if got := contentOf(t, w.stores[m], "todo.same"); got != "both" {
			t.Fatalf("%s: todo.same %q", w.hosts[m], got)
		}
	}
	// beta takes the version of alpha: it writes that text and saves. The
	// heads then hold one state, and the conflict ends on each machine.
	writeAt(t, w.stores[1], "p", "todo.k", "from alpha", WriteMeta{}, false, 400)
	w.save(1)
	w.push(1)
	for m := range 2 {
		w.pull(m)
		if st := w.load(m); len(st.Conflicts) != 0 {
			t.Fatalf("%s: conflicts %v after beta took the version of alpha", w.hosts[m], st.Conflicts)
		}
		if got := contentOf(t, w.stores[m], "todo.k"); got != "from alpha" {
			t.Fatalf("%s: todo.k %q", w.hosts[m], got)
		}
	}
}

// A change made after the machine loaded the change of the other wins,
// also when its time is older: the clock decides, not the time.
func TestAChangeThatSawTheOtherWinsWithAnOlderTime(t *testing.T) {
	w := newSyncWorld(t, t.TempDir(), []string{"alpha", "beta"})
	defer w.close()
	writeAt(t, w.stores[0], "p", "todo.k", "from alpha", WriteMeta{}, false, 500)
	w.save(0)
	w.push(0)
	w.pull(1)
	w.load(1)
	writeAt(t, w.stores[1], "p", "todo.k", "from beta, later but with a slow clock", WriteMeta{}, false, 400)
	w.save(1)
	w.push(1)
	w.pull(0)
	st := w.load(0)
	if len(st.Conflicts) != 0 || st.Updated != 1 {
		t.Fatalf("load: %+v", st)
	}
	if got := contentOf(t, w.stores[0], "todo.k"); got != "from beta, later but with a slow clock" {
		t.Fatalf("alpha holds %q", got)
	}
	// The save at the start of the load removes the file of alpha: the
	// file of beta supersedes it.
	if !slices.Equal(st.Saved.Removed, []string{"alpha/todo/k.md"}) {
		t.Fatalf("the save of the load: %+v", st.Saved)
	}
}

// A git checkout or reset can put an older file of this machine back. The
// store must keep its version, and the next save must write that version
// again, so that the directory and the store agree.
func TestAnOlderOwnFileIsWrittenAgain(t *testing.T) {
	s := newTestStore(t)
	root := filepath.Join(t.TempDir(), memDirName)
	d := newTestMemDir(t, root, "alpha")
	writeAt(t, s, "p", "todo.k", "v1", WriteMeta{}, false, 100)
	mustSave(t, d, s)
	old := dirSnapshot(t, root)["alpha/todo/k.md"]
	writeAt(t, s, "p", "todo.k", "v2", WriteMeta{}, false, 200)
	mustSave(t, d, s)
	current := dirSnapshot(t, root)["alpha/todo/k.md"]
	if err := os.WriteFile(filepath.Join(root, "alpha", "todo", "k.md"), []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	st := mustLoad(t, d, s)
	if got := contentOf(t, s, "todo.k"); got != "v2" {
		t.Fatalf("an older file rolled the store back: %q (%+v)", got, st)
	}
	if got := dirSnapshot(t, root)["alpha/todo/k.md"]; got != current {
		t.Fatalf("the file must be the version of the store again, with the same clock:\n%s\nwant:\n%s", got, current)
	}
}

// A new worktree, a second clone, or a removed directory has no file of a
// keypath that the base holds. A save must write the files again.
func TestARemovedDirectoryIsWrittenAgain(t *testing.T) {
	s := newTestStore(t)
	root := filepath.Join(t.TempDir(), memDirName)
	d := newTestMemDir(t, root, "alpha")
	writeAt(t, s, "p", "todo.k", "text", WriteMeta{}, false, 100)
	writeAt(t, s, "p", "todo.gone", "x", WriteMeta{}, false, 100)
	mustSave(t, d, s)
	writeAt(t, s, "p", "todo.gone", "", WriteMeta{}, true, 200)
	mustSave(t, d, s)
	want := dirSnapshot(t, root)
	if err := os.RemoveAll(filepath.Join(root, "alpha")); err != nil {
		t.Fatal(err)
	}
	if st := mustSave(t, d, s); st.changes() != 2 {
		t.Fatalf("save after the directory was removed: %+v", st)
	}
	if got := dirSnapshot(t, root); !reflect.DeepEqual(got, want) {
		t.Fatalf("the files must come back as they were:\n%v\nwant:\n%v", got, want)
	}
}

// A base clock that has no counter of this machine (the version came from
// another machine) gets one when this machine writes the file again: the
// reader requires the counter of the owner.
func TestAFileWrittenAgainHasACounterOfItsOwner(t *testing.T) {
	w := newSyncWorld(t, t.TempDir(), []string{"alpha", "beta"})
	defer w.close()
	writeAt(t, w.stores[0], "p", "todo.k", "from alpha", WriteMeta{}, false, 100)
	w.save(0)
	w.push(0)
	w.pull(1)
	w.load(1)
	// beta has the base {"alpha":1} and no file of its own. A clone of
	// beta that lost the files of alpha must still give the memory.
	if err := os.RemoveAll(filepath.Join(w.dirs[1].root, "alpha")); err != nil {
		t.Fatal(err)
	}
	w.save(1)
	files := w.hostFiles(1, "beta")
	if !strings.Contains(files["todo/k.md"], "clock: {\"alpha\":1,\"beta\":1}") {
		t.Fatalf("files of beta: %v", files)
	}
	if _, err := w.dirs[1].read(); err != nil {
		t.Fatal(err)
	}
}

// A store with no base whose memory a file holds takes the clock of that
// file and writes nothing: a new clone of a machine that has the project.
func TestANewCloneTakesTheClockWithoutAWrite(t *testing.T) {
	w := newSyncWorld(t, t.TempDir(), []string{"alpha", "beta"})
	defer w.close()
	writeAt(t, w.stores[0], "p", "todo.k", "same text", WriteMeta{}, false, 100)
	writeAt(t, w.stores[1], "p", "todo.k", "same text", WriteMeta{}, false, 200)
	w.save(0)
	w.push(0)
	w.pull(1)
	if st := w.save(1); st.changes() != 0 || st.Unchanged != 1 {
		t.Fatalf("save of beta: %+v", st)
	}
	if files := w.hostFiles(1, "beta"); len(files) != 0 {
		t.Fatalf("beta wrote %v", files)
	}
}

func TestSaveAndLoadCarryADelete(t *testing.T) {
	a, b := newTestStore(t), newTestStore(t)
	root := filepath.Join(t.TempDir(), memDirName)
	da, db := newTestMemDir(t, root, "alpha"), &memDir{root: root, host: "beta"}
	writeAt(t, a, "p", "todo.k", "ship it", WriteMeta{}, false, 100)
	writeAt(t, a, "p", "todo.never_saved", "x", WriteMeta{}, false, 100)
	writeAt(t, a, "p", "todo.never_saved", "", WriteMeta{}, true, 101)
	if st := mustSave(t, da, a); st.Added != 1 {
		t.Fatalf("a deleted keypath with no file must get no file: %+v", st)
	}
	mustLoad(t, db, b)
	writeAt(t, a, "p", "todo.k", "", WriteMeta{}, true, 200)
	if st := mustSave(t, da, a); st.Deleted != 1 {
		t.Fatalf("save of a delete: %+v", st)
	}
	text := dirSnapshot(t, root)["alpha/todo/k.md"]
	if !strings.Contains(text, "deleted: true") || strings.Contains(text, "ship it") || !strings.Contains(text, "clock: {\"alpha\":2}") {
		t.Fatalf("the file must be a tombstone with no content and the next clock:\n%s", text)
	}
	if st := mustLoad(t, db, b); st.Deleted != 1 {
		t.Fatalf("load of a delete: %+v", st)
	}
	if m, _ := b.GetLatest("p", "todo.k"); m == nil || !m.Tombstone || m.CreatedAt != 200 {
		t.Fatalf("the second store must hold the delete with its time: %+v", m)
	}
}

func TestSaveRemovesTheFileOfAPurgedKeypath(t *testing.T) {
	root := filepath.Join(t.TempDir(), memDirName)
	a, b := newTestStore(t), newTestStore(t)
	alpha := newTestMemDir(t, root, "alpha")
	beta := &memDir{root: root, host: "beta"}
	writeAt(t, a, "p", "notes.secret", "do not keep", WriteMeta{}, false, 100)
	writeAt(t, a, "p", "notes.keep", "keep", WriteMeta{}, false, 100)
	writeAt(t, b, "p", "notes.other", "from beta", WriteMeta{}, false, 100)
	mustSave(t, alpha, a)
	mustSave(t, beta, b)
	mustLoad(t, alpha, a)
	if _, err := a.Purge("p", "notes.secret", false); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Purge("p", "notes.other", false); err != nil {
		t.Fatal(err)
	}
	st := mustSave(t, alpha, a)
	if !slices.Equal(st.Removed, []string{"alpha/notes/secret.md"}) {
		t.Fatalf("the file of the purged keypath must go: %+v", st)
	}
	// The file of the other machine is not a file of this machine.
	if !slices.Equal(st.PurgedKept, []string{"notes.other"}) || len(st.NotInStore) != 0 {
		t.Fatalf("the purged keypath of another host: %+v", st)
	}
	files := dirSnapshot(t, root)
	if _, ok := files["alpha/notes/secret.md"]; ok || files["beta/notes/other.md"] == "" || files["alpha/notes/keep.md"] == "" {
		t.Fatalf("files after the purge: %v", files)
	}
	if st := mustLoad(t, alpha, a); !slices.Equal(st.SkippedPurged, []string{"notes.other"}) {
		t.Fatalf("a load must not bring a purged keypath back: %+v", st)
	}
}

func TestLoadRefusesABadFileBeforeAnyChange(t *testing.T) {
	a, b := newTestStore(t), newTestStore(t)
	root := filepath.Join(t.TempDir(), memDirName)
	d := newTestMemDir(t, root, "alpha")
	writeAt(t, a, "p", "notes.good", "good", WriteMeta{}, false, 100)
	writeAt(t, a, "p", "notes.conflict", "ours", WriteMeta{}, false, 100)
	mustSave(t, d, a)
	conflict := "---\nkeypath: \"notes.conflict\"\n<<<<<<< HEAD\nupdated: \"2026-12-08T14:03:22Z\"\n=======\n" +
		"updated: \"2026-12-09T14:03:22Z\"\n>>>>>>> other\n---\nours\n"
	if err := os.WriteFile(filepath.Join(root, "alpha", "notes", "conflict.md"), []byte(conflict), 0o644); err != nil {
		t.Fatal(err)
	}
	other := &memDir{root: root, host: "beta"}
	if _, err := other.load(b, "p"); err == nil || !strings.Contains(err.Error(), "alpha/notes/conflict.md") {
		t.Fatalf("the load must name the bad file: %v", err)
	}
	if projects, _ := b.ListProjects(); len(projects) != 0 {
		t.Fatalf("a refused load changed the store: %+v", projects)
	}
	if _, err := d.save(a, "p"); err == nil {
		t.Fatal("a save must not write into a directory with a bad file")
	}
}

func TestReadMemDirRefusesAMovedFile(t *testing.T) {
	a := newTestStore(t)
	root := filepath.Join(t.TempDir(), memDirName)
	d := newTestMemDir(t, root, "alpha")
	writeAt(t, a, "p", "notes.a", "text", WriteMeta{}, false, 100)
	mustSave(t, d, a)
	text := dirSnapshot(t, root)["alpha/notes/a.md"]
	for rel, want := range map[string]string{
		"alpha/notes/b.md":      "does not agree",
		"alpha/beta/notes/a.md": "does not agree",
		"notes/a.md":            "below a host directory",
		"beta/notes/a.md":       "no counter for the host",
	} {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := d.read(); err == nil || !strings.Contains(err.Error(), rel) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: the error must name the file and say %q: %v", rel, want, err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSaveListsKeypathsThatItDidNotLoad(t *testing.T) {
	a, b := newTestStore(t), newTestStore(t)
	root := filepath.Join(t.TempDir(), memDirName)
	da, db := newTestMemDir(t, root, "alpha"), &memDir{root: root, host: "beta"}
	writeAt(t, b, "p", "todo.only_b", "b", WriteMeta{}, false, 200)
	mustSave(t, db, b)
	files := dirSnapshot(t, root)
	st := mustSave(t, da, a)
	if !slices.Equal(st.NotInStore, []string{"todo.only_b"}) || st.changes() != 0 {
		t.Fatalf("save: %+v", st)
	}
	if after := dirSnapshot(t, root); !reflect.DeepEqual(after, files) {
		t.Fatal("a save of an empty store changed the directory")
	}
}

func TestLoadOfAnEmptyDirectoryMakesNoProject(t *testing.T) {
	s := newTestStore(t)
	d := newTestMemDir(t, filepath.Join(t.TempDir(), memDirName), "alpha")
	if st := mustLoad(t, d, s); st.ProjectID != "p" || st.Restored != 0 {
		t.Fatalf("load: %+v", st)
	}
	if projects, _ := s.ListProjects(); len(projects) != 0 {
		t.Fatalf("an empty directory made a project: %+v", projects)
	}
}

// A memory file holds text only. Each machine makes its own vectors, so a
// load must work with no embedder, and the memory must then be in the list
// of the backfill.
func TestLoadStoresNoVectorFromTheFile(t *testing.T) {
	a, b := newTestStore(t), newTestStore(t)
	root := filepath.Join(t.TempDir(), memDirName)
	d := newTestMemDir(t, root, "alpha")
	writeAt(t, a, "p", "decisions.use_wal", "WAL for readers", WriteMeta{Category: "decision"}, false, 100)
	if err := a.UpsertKeypathEmbedding("p", "decisions.use_wal", "model-of-a", 2, []byte{0, 0, 128, 63, 0, 0, 0, 64}); err != nil {
		t.Fatal(err)
	}
	mustSave(t, d, a)
	latest, _ := a.GetLatest("p", "decisions.use_wal")
	want, err := encodeMemoryFile(ExportMemory{
		Keypath: latest.Keypath, Content: latest.Content, Category: latest.Category, CreatedAt: latest.CreatedAt,
	}, vclock{"alpha": 1})
	if err != nil {
		t.Fatal(err)
	}
	files := dirSnapshot(t, root)
	delete(files, memDirMarker)
	if len(files) != 1 || files["alpha/decisions/use_wal.md"] != string(want) {
		t.Fatalf("the directory must hold the text of the memory and nothing more: %v", files)
	}
	mustLoad(t, &memDir{root: root, host: "beta"}, b)
	if hits, err := b.Search("p", "readers", SearchFilter{}, 10); err != nil || len(hits) != 1 {
		t.Fatalf("a search by words must find the loaded memory: %+v err=%v", hits, err)
	}
	missing, err := b.ListMissingEmbeddings("model-of-b")
	if err != nil || len(missing) != 1 || missing[0].Keypath != "decisions.use_wal" {
		t.Fatalf("the loaded memory must wait for a vector of this machine: %+v err=%v", missing, err)
	}
}

func TestMemDirConfig(t *testing.T) {
	root := filepath.Join(t.TempDir(), memDirName)
	if _, err := openMemDir(root, ""); err != errNoMemDir {
		t.Fatalf("no marker: %v", err)
	}
	newTestMemDir(t, root, "alpha")
	if cfg, err := readMemDirConfig(root); err != nil || cfg.FormatVersion != 2 {
		t.Fatalf("read: %+v err=%v", cfg, err)
	}
	if err := os.WriteFile(filepath.Join(root, memDirMarker), []byte("{\"format\":\"memstate-dir\",\"format_version\":1,\"by_host\":true}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := openMemDir(root, ""); err != errOldMemDir {
		t.Fatalf("format 1: %v", err)
	}
	for name, text := range map[string]string{
		"later format":  "{\"format\":\"memstate-dir\",\"format_version\":3}",
		"other format":  "{\"format\":\"memstate-export\",\"format_version\":2}",
		"unknown field": "{\"format\":\"memstate-dir\",\"format_version\":2,\"project_id\":\"x\"}",
		"not JSON":      "by_host: true",
	} {
		if err := os.WriteFile(filepath.Join(root, memDirMarker), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := readMemDirConfig(root); err == nil || err == errNoMemDir {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

// writeOldFile writes a memory file of format 1: no clock.
func writeOldFile(t *testing.T, root, rel, keypath, content string, at int64) {
	t.Helper()
	text := fmt.Sprintf("---\nkeypath: %q\nupdated: %q\n---\n%s\n", keypath, time.Unix(at, 0).UTC().Format(time.RFC3339), content)
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The conversion takes the newest file of each keypath one last time (the
// rule of format 1), removes each file of format 1 and leaves a directory
// of format 2 that this machine can save to.
func TestConvertOldMemDir(t *testing.T) {
	root := filepath.Join(t.TempDir(), memDirName)
	if err := writeMemDirConfig(root, memDirConfig{Format: memDirFormat, FormatVersion: memDirFormatOld, ByHost: true}); err != nil {
		t.Fatal(err)
	}
	writeOldFile(t, root, "alpha/todo/k.md", "todo.k", "older", 100)
	writeOldFile(t, root, "beta/todo/k.md", "todo.k", "newer", 200)
	writeOldFile(t, root, "beta/notes/b.md", "notes.b", "from beta", 100)
	s := newTestStore(t)
	writeAt(t, s, "p", "notes.local", "only here", WriteMeta{}, false, 100)
	if _, err := convertOldMemDir(root, "alpha", s, "p"); err != nil {
		t.Fatal(err)
	}
	if got := contentOf(t, s, "todo.k"); got != "newer" {
		t.Fatalf("todo.k: %q", got)
	}
	files := dirSnapshot(t, root)
	if len(files) != 1 || files[memDirMarker] == "" {
		t.Fatalf("the files of format 1 must go: %v", files)
	}
	d, err := openMemDir(root, "")
	if err != nil {
		t.Fatal(err)
	}
	d.host = "alpha"
	if st := mustSave(t, d, s); st.Added != 3 {
		t.Fatalf("save after the conversion: %+v", st)
	}
}
