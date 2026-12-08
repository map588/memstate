package main

import (
	"path/filepath"
	"reflect"
	"regexp"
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
