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

// A memory file must give back the memory that made it, for each content:
// the reader must not take a "---" line or a line end of the content for a
// part of the file.
func TestMemoryFileRoundTripProperty(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		m := genMemory().Draw(t, "memory")
		data, err := encodeMemoryFile(m)
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		got, err := decodeMemoryFile(data)
		if err != nil {
			t.Fatalf("decode: %v\n%s", err, data)
		}
		if !reflect.DeepEqual(got, m) {
			t.Fatalf("round trip:\n got %#v\nwant %#v\n%s", got, m, data)
		}
		again, err := encodeMemoryFile(got)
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
	})
	if err != nil {
		t.Fatal(err)
	}
	want := "---\n" +
		"keypath: \"decisions.use_wal\"\n" +
		"updated: \"2026-12-08T14:03:22Z\"\n" +
		"category: \"decision\"\n" +
		"topics: [\"storage\",\"sqlite\"]\n" +
		"source: \"session 2026_12_08\"\n" +
		"---\n" +
		"WAL, because <readers> & writers\n"
	if string(data) != want {
		t.Fatalf("got:\n%s\nwant:\n%s", data, want)
	}
	tomb, err := encodeMemoryFile(ExportMemory{Keypath: "todo.a", Tombstone: true, CreatedAt: 1796738602})
	if err != nil || string(tomb) != "---\nkeypath: \"todo.a\"\nupdated: \"2026-12-08T14:03:22Z\"\ndeleted: true\n---\n" {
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
	}
	for name, text := range bad {
		if m, err := decodeMemoryFile([]byte(text)); err == nil {
			t.Errorf("%s: no error, got %+v", name, m)
		}
	}
	for name, m := range map[string]ExportMemory{
		"keypath is not UTF-8": {Keypath: "a\xff", CreatedAt: 1},
		"topic is not UTF-8":   {Keypath: "a", Topics: []string{"\xff"}, CreatedAt: 1},
		"time out of range":    {Keypath: "a", CreatedAt: 1 << 60},
	} {
		if data, err := encodeMemoryFile(m); err == nil {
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

// newTestMemDir makes a memory directory at root and opens it as the
// machine with the host slug host.
func newTestMemDir(t fataler, root string, byHost bool, host string) *memDir {
	cfg := memDirConfig{Format: memDirFormat, FormatVersion: memDirFormatVersion, ByHost: byHost}
	if err := writeMemDirConfig(root, cfg); err != nil {
		t.Fatalf("marker: %v", err)
	}
	return &memDir{root: root, byHost: byHost, host: host}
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

func mustSave(t fataler, d *memDir, s *Store, force bool) *SaveStats {
	st, err := d.save(s, "p", force)
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	return st
}

func mustLoad(t fataler, d *memDir, s *Store, force bool) *LoadStats {
	st, err := d.load(s, "p", force)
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

// A save and a load into an empty store must give that store the live
// memories of the first one, for each keypath and content that a store can
// hold. A second save and a second load must change nothing.
func TestSaveLoadRoundTripProperty(t *testing.T) {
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
		d := newTestMemDir(rt, filepath.Join(dir, memDirName), rapid.Bool().Draw(rt, "by_host"), "alpha")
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

		st := mustSave(rt, d, a, false)
		if st.Added != len(want) || st.changes() != len(want) {
			rt.Fatalf("first save: %+v, want %d added", st, len(want))
		}
		mustLoad(rt, d, b, false)
		if got := liveState(rt, b, "p"); !reflect.DeepEqual(got, want) {
			rt.Fatalf("the second store differs:\n got %v\nwant %v", got, want)
		}

		files := dirSnapshot(rt, d.root)
		for _, s := range []*Store{a, b} {
			if st := mustSave(rt, d, s, false); st.changes() != 0 || st.Unchanged != len(want) {
				rt.Fatalf("a second save wrote: %+v", st)
			}
			if st := mustLoad(rt, d, s, false); st.Restored+st.Updated+st.Deleted != 0 || st.Unchanged != len(want) || st.SkippedOlder != 0 {
				rt.Fatalf("a second load changed the store, or did not see each memory as unchanged: %+v", st)
			}
		}
		if after := dirSnapshot(rt, d.root); !reflect.DeepEqual(after, files) {
			rt.Fatalf("a second save changed the directory:\n%v\n%v", files, after)
		}
		if got := liveState(rt, b, "p"); !reflect.DeepEqual(got, want) {
			rt.Fatalf("a second load changed the second store:\n got %v\nwant %v", got, want)
		}
	})
}

// Two machines share one memory directory. After each one loads and saves,
// the two stores must hold the newest write of each keypath, in each order
// of writes, deletes, saves and loads. With by_host a save must not touch
// a path outside the host directory of its machine.
func TestTwoMachinesNewestWinsProperty(t *testing.T) {
	base := t.TempDir()
	run := 0
	keys := []string{"a", "a.b", "n.x", "N.x", "todo.k"}
	type fact struct {
		content  string
		category string
		deleted  bool
	}
	rapid.Check(t, func(rt *rapid.T) {
		run++
		dir := filepath.Join(base, fmt.Sprint(run))
		root := filepath.Join(dir, memDirName)
		byHost := rapid.Bool().Draw(rt, "by_host")
		hosts := []string{"alpha", "beta"}
		var stores []*Store
		var dirs []*memDir
		for _, host := range hosts {
			s := openRunStore(rt, filepath.Join(dir, host+".db"))
			defer s.Close()
			stores = append(stores, s)
			dirs = append(dirs, newTestMemDir(rt, root, byHost, host))
		}
		// foreign gives the files that the machine must not touch.
		foreign := func(machine int) map[string]string {
			files := dirSnapshot(rt, root)
			for rel := range files {
				if !byHost || strings.HasPrefix(rel, hosts[machine]+"/") {
					delete(files, rel)
				}
			}
			return files
		}
		save := func(machine int) *SaveStats {
			before := foreign(machine)
			st := mustSave(rt, dirs[machine], stores[machine], false)
			if after := foreign(machine); !reflect.DeepEqual(after, before) {
				rt.Fatalf("%s changed a file of another owner:\n%v\n%v", hosts[machine], before, after)
			}
			return st
		}

		clock := int64(1000)
		truth := map[string]fact{}
		for i, n := 0, rapid.IntRange(1, 40).Draw(rt, "steps"); i < n; i++ {
			machine := rapid.IntRange(0, 1).Draw(rt, "machine")
			s := stores[machine]
			kp := rapid.SampledFrom(keys).Draw(rt, "keypath")
			latest, err := s.GetLatest("p", kp)
			if err != nil {
				rt.Fatalf("latest: %v", err)
			}
			live := latest != nil && !latest.Tombstone
			switch rapid.IntRange(0, 5).Draw(rt, "step") {
			case 0, 1, 2:
				content := rapid.SampledFrom([]string{"one", "two", "three"}).Draw(rt, "content")
				category := rapid.SampledFrom([]string{"", "decision"}).Draw(rt, "category")
				if live && latest.Content == content && latest.Category == category {
					continue // The store makes no version for an equal write.
				}
				clock++
				writeAt(rt, s, "p", kp, content, WriteMeta{Category: category}, false, clock)
				truth[kp] = fact{content: content, category: category}
			case 3:
				if !live {
					continue
				}
				clock++
				writeAt(rt, s, "p", kp, "", WriteMeta{}, true, clock)
				truth[kp] = fact{deleted: true}
			case 4:
				save(machine)
			case 5:
				mustLoad(rt, dirs[machine], s, false)
			}
		}
		// Each machine loads and saves until all of them hold all files.
		for round := 0; round < 3; round++ {
			for machine := range stores {
				mustLoad(rt, dirs[machine], stores[machine], false)
				save(machine)
			}
		}
		for machine, s := range stores {
			live, err := s.List("p", "")
			if err != nil {
				rt.Fatalf("list: %v", err)
			}
			got := map[string]string{}
			for _, m := range live {
				got[m.Keypath] = m.Content + " / " + m.Category
			}
			want := map[string]string{}
			for kp, f := range truth {
				if !f.deleted {
					want[kp] = f.content + " / " + f.category
				}
			}
			if !reflect.DeepEqual(got, want) {
				rt.Fatalf("%s does not hold the newest writes:\n got %v\nwant %v", hosts[machine], got, want)
			}
		}
		// The state is stable: one more round writes nothing.
		files := dirSnapshot(rt, root)
		for machine := range stores {
			if st := mustLoad(rt, dirs[machine], stores[machine], false); st.Restored+st.Updated+st.Deleted+len(st.StoreNewer)+len(st.SameTime) != 0 {
				rt.Fatalf("%s: a load after the last round changed the store: %+v", hosts[machine], st)
			}
			if st := save(machine); st.changes() != 0 || len(st.FileNewer)+len(st.SameTime)+len(st.NotInStore) != 0 {
				rt.Fatalf("%s: a save after the last round is not clean: %+v", hosts[machine], st)
			}
		}
		if after := dirSnapshot(rt, root); !reflect.DeepEqual(after, files) {
			rt.Fatalf("the directory changed after the last round")
		}
		// At the end one file holds each keypath: each machine removed its
		// older file.
		grouped, err := readMemDir(root)
		if err != nil {
			rt.Fatalf("read: %v", err)
		}
		for kp, group := range grouped {
			if len(group) != 1 {
				rt.Fatalf("%d files hold %q at the end", len(group), kp)
			}
		}
	})
}

func TestSaveAndLoadCarryADelete(t *testing.T) {
	a, b := newTestStore(t), newTestStore(t)
	d := newTestMemDir(t, filepath.Join(t.TempDir(), memDirName), false, "alpha")
	writeAt(t, a, "p", "todo.k", "ship it", WriteMeta{}, false, 100)
	writeAt(t, a, "p", "todo.never_saved", "x", WriteMeta{}, false, 100)
	writeAt(t, a, "p", "todo.never_saved", "", WriteMeta{}, true, 101)
	if st := mustSave(t, d, a, false); st.Added != 1 {
		t.Fatalf("a deleted keypath with no file must get no file: %+v", st)
	}
	mustLoad(t, d, b, false)
	writeAt(t, a, "p", "todo.k", "", WriteMeta{}, true, 200)
	if st := mustSave(t, d, a, false); st.Deleted != 1 {
		t.Fatalf("save of a delete: %+v", st)
	}
	text := dirSnapshot(t, d.root)["todo/k.md"]
	if !strings.Contains(text, "deleted: true") || strings.Contains(text, "ship it") {
		t.Fatalf("the file must be a tombstone with no content:\n%s", text)
	}
	if st := mustLoad(t, d, b, false); st.Deleted != 1 {
		t.Fatalf("load of a delete: %+v", st)
	}
	if m, _ := b.GetLatest("p", "todo.k"); m == nil || !m.Tombstone || m.CreatedAt != 200 {
		t.Fatalf("the second store must hold the delete with its time: %+v", m)
	}
}

func TestSaveRemovesTheFileOfAPurgedKeypath(t *testing.T) {
	root := filepath.Join(t.TempDir(), memDirName)
	a, b := newTestStore(t), newTestStore(t)
	alpha := newTestMemDir(t, root, true, "alpha")
	beta := newTestMemDir(t, root, true, "beta")
	writeAt(t, a, "p", "notes.secret", "do not keep", WriteMeta{}, false, 100)
	writeAt(t, a, "p", "notes.keep", "keep", WriteMeta{}, false, 100)
	writeAt(t, b, "p", "notes.other", "from beta", WriteMeta{}, false, 100)
	mustSave(t, alpha, a, false)
	mustSave(t, beta, b, false)
	mustLoad(t, alpha, a, false)
	if _, err := a.Purge("p", "notes.secret", false); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Purge("p", "notes.other", false); err != nil {
		t.Fatal(err)
	}
	st := mustSave(t, alpha, a, false)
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
	if st := mustLoad(t, alpha, a, false); !slices.Equal(st.SkippedPurged, []string{"notes.other"}) {
		t.Fatalf("a load must not bring a purged keypath back: %+v", st)
	}
}

func TestLoadRefusesABadFileBeforeAnyChange(t *testing.T) {
	a, b := newTestStore(t), newTestStore(t)
	d := newTestMemDir(t, filepath.Join(t.TempDir(), memDirName), false, "alpha")
	writeAt(t, a, "p", "notes.good", "good", WriteMeta{}, false, 100)
	writeAt(t, a, "p", "notes.conflict", "ours", WriteMeta{}, false, 100)
	mustSave(t, d, a, false)
	conflict := "---\nkeypath: \"notes.conflict\"\n<<<<<<< HEAD\nupdated: \"2026-12-08T14:03:22Z\"\n=======\n" +
		"updated: \"2026-12-09T14:03:22Z\"\n>>>>>>> other\n---\nours\n"
	if err := os.WriteFile(filepath.Join(d.root, "notes", "conflict.md"), []byte(conflict), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := d.load(b, "p", false); err == nil || !strings.Contains(err.Error(), "notes/conflict.md") {
		t.Fatalf("the load must name the bad file: %v", err)
	}
	if projects, _ := b.ListProjects(); len(projects) != 0 {
		t.Fatalf("a refused load changed the store: %+v", projects)
	}
	if _, err := d.save(a, "p", false); err == nil {
		t.Fatal("a save must not write into a directory with a bad file")
	}
}

func TestReadMemDirRefusesAMovedFile(t *testing.T) {
	a := newTestStore(t)
	d := newTestMemDir(t, filepath.Join(t.TempDir(), memDirName), false, "alpha")
	writeAt(t, a, "p", "notes.a", "text", WriteMeta{}, false, 100)
	mustSave(t, d, a, false)
	text := dirSnapshot(t, d.root)["notes/a.md"]
	for _, rel := range []string{"notes/b.md", "alpha/beta/notes/a.md"} {
		path := filepath.Join(d.root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := readMemDir(d.root); err == nil || !strings.Contains(err.Error(), rel) {
			t.Errorf("%s: the error must name the file: %v", rel, err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	// The same path below one host directory is a file of that host.
	path := filepath.Join(d.root, "beta", "notes", "a.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	files, err := readMemDir(d.root)
	if err != nil || len(files["notes.a"]) != 2 {
		t.Fatalf("a file below a host directory: %+v err=%v", files, err)
	}
}

// Neither side wins when the file and the store have one time and not one
// content. The commands list the keypath, and --force decides.
// A load says which memories it did not take. A memory that is equal in
// the file and in the store is not one of them. Until 2026-12-08 each
// equal memory was "kept (local newer)", so a pull with no change looked
// like a list of conflicts.
func TestLoadListsWhatItDidNotTake(t *testing.T) {
	a, b := newTestStore(t), newTestStore(t)
	d := newTestMemDir(t, filepath.Join(t.TempDir(), memDirName), false, "alpha")
	writeAt(t, a, "p", "notes.equal", "one text", WriteMeta{}, false, 100)
	writeAt(t, a, "p", "notes.changed", "old", WriteMeta{}, false, 100)
	mustSave(t, d, a, false)
	mustLoad(t, d, b, false)
	if st := mustLoad(t, d, b, false); st.Unchanged != 2 || st.SkippedOlder != 0 || len(st.StoreNewer)+len(st.SameTime) != 0 {
		t.Fatalf("a load with no change: %+v", st)
	}
	// The second machine changes one memory and does not save it.
	writeAt(t, b, "p", "notes.changed", "new", WriteMeta{}, false, 200)
	st := mustLoad(t, d, b, false)
	if st.Unchanged != 1 || st.SkippedOlder != 1 || !slices.Equal(st.StoreNewer, []string{"notes.changed"}) || len(st.SameTime) != 0 {
		t.Fatalf("a load with a newer store: %+v", st)
	}
	if st.Restored+st.Updated+st.Deleted != 0 {
		t.Fatalf("the load changed the store: %+v", st)
	}
	if m, _ := b.GetLatest("p", "notes.changed"); m.Content != "new" {
		t.Fatalf("the newer state of the store: %+v", m)
	}
	// With force the file wins, so the load has nothing to list.
	st = mustLoad(t, d, b, true)
	if st.Updated != 1 || st.Unchanged != 1 || len(st.StoreNewer)+len(st.SameTime) != 0 {
		t.Fatalf("a forced load: %+v", st)
	}
	if m, _ := b.GetLatest("p", "notes.changed"); m.Content != "old" {
		t.Fatalf("the forced state: %+v", m)
	}
}

func TestSameTimeAndOtherContentNeedsForce(t *testing.T) {
	a, b := newTestStore(t), newTestStore(t)
	d := newTestMemDir(t, filepath.Join(t.TempDir(), memDirName), false, "alpha")
	writeAt(t, a, "p", "todo.k", "from a", WriteMeta{}, false, 100)
	writeAt(t, b, "p", "todo.k", "from b", WriteMeta{}, false, 100)
	mustSave(t, d, b, false)
	if st := mustSave(t, d, a, false); !slices.Equal(st.SameTime, []string{"todo.k"}) || st.changes() != 0 {
		t.Fatalf("save: %+v", st)
	}
	if st := mustLoad(t, d, a, false); st.SkippedOlder != 1 || !slices.Equal(st.SameTime, []string{"todo.k"}) || len(st.StoreNewer) != 0 {
		t.Fatalf("load: %+v", st)
	}
	// The forced file must also be the newest one for the other machine.
	if st := mustSave(t, d, a, true); st.Updated != 1 {
		t.Fatalf("forced save: %+v", st)
	}
	if st := mustLoad(t, d, b, false); st.Updated != 1 {
		t.Fatalf("load of the forced file: %+v", st)
	}
	if m, _ := b.GetLatest("p", "todo.k"); m.Content != "from a" || m.CreatedAt != 101 {
		t.Fatalf("the second store: %+v", m)
	}
	if st := mustSave(t, d, a, false); st.changes() != 0 || st.Unchanged != 1 {
		t.Fatalf("a save after the forced save: %+v", st)
	}
}

func TestSaveListsWhatItDidNotWrite(t *testing.T) {
	a, b := newTestStore(t), newTestStore(t)
	d := newTestMemDir(t, filepath.Join(t.TempDir(), memDirName), false, "alpha")
	writeAt(t, a, "p", "todo.k", "old", WriteMeta{}, false, 100)
	writeAt(t, b, "p", "todo.k", "new", WriteMeta{}, false, 200)
	writeAt(t, b, "p", "todo.only_b", "b", WriteMeta{}, false, 200)
	mustSave(t, d, b, false)
	files := dirSnapshot(t, d.root)
	st := mustSave(t, d, a, false)
	if !slices.Equal(st.FileNewer, []string{"todo.k"}) || !slices.Equal(st.NotInStore, []string{"todo.only_b"}) || st.changes() != 0 {
		t.Fatalf("save: %+v", st)
	}
	if after := dirSnapshot(t, d.root); !reflect.DeepEqual(after, files) {
		t.Fatal("a save with an older store changed the directory")
	}
}

func TestLoadOfAnEmptyDirectoryMakesNoProject(t *testing.T) {
	s := newTestStore(t)
	d := newTestMemDir(t, filepath.Join(t.TempDir(), memDirName), false, "alpha")
	if st := mustLoad(t, d, s, false); st.ProjectID != "p" || st.Restored != 0 {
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
	d := newTestMemDir(t, filepath.Join(t.TempDir(), memDirName), false, "alpha")
	writeAt(t, a, "p", "decisions.use_wal", "WAL for readers", WriteMeta{Category: "decision"}, false, 100)
	if err := a.UpsertKeypathEmbedding("p", "decisions.use_wal", "model-of-a", 2, []byte{0, 0, 128, 63, 0, 0, 0, 64}); err != nil {
		t.Fatal(err)
	}
	mustSave(t, d, a, false)
	latest, _ := a.GetLatest("p", "decisions.use_wal")
	want, err := encodeMemoryFile(ExportMemory{
		Keypath: latest.Keypath, Content: latest.Content, Category: latest.Category, CreatedAt: latest.CreatedAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	files := dirSnapshot(t, d.root)
	delete(files, memDirMarker)
	if len(files) != 1 || files["decisions/use_wal.md"] != string(want) {
		t.Fatalf("the directory must hold the text of the memory and nothing more: %v", files)
	}
	mustLoad(t, d, b, false)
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
	if _, err := openMemDir(root); err != errNoMemDir {
		t.Fatalf("no marker: %v", err)
	}
	d := newTestMemDir(t, root, true, "alpha")
	if cfg, err := readMemDirConfig(d.root); err != nil || !cfg.ByHost {
		t.Fatalf("read: %+v err=%v", cfg, err)
	}
	for name, text := range map[string]string{
		"later format":  `{"format":"memstate-dir","format_version":2,"by_host":false}`,
		"other format":  `{"format":"memstate-export","format_version":1}`,
		"unknown field": `{"format":"memstate-dir","format_version":1,"project_id":"x"}`,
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
