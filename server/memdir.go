package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// The memory directory is the directory .memstate in a git repository. It
// holds the current memories of the project as text, one memory file for
// one keypath, so that git carries them between machines. The store stays
// the search index: "memstate save" writes the store to the files, and
// "memstate load" merges the files into the store. Both are human actions,
// direct on SQLite like export and import. There is no HTTP route and no
// MCP tool for them.
//
// A memory file holds the current version only: git holds the history of
// the file. It holds no vector and no model name: each machine makes its
// own vectors, with its own model, after a load.

const (
	memFileExt   = ".md"
	memFileFence = "---"
	// memOtherDir holds the memory files of the keypaths that have no
	// portable path. "@" is not a name character, so no keypath gives it.
	memOtherDir = "@"
	// maxPortableKeypath keeps a path below the 260 characters of a Windows
	// path, with room for the repository and the host directory.
	maxPortableKeypath = 180
)

// encodeMemoryFile gives the text of the memory file of m.
//
// The header is one "key: value" line for each field, and each value is
// JSON. That is also YAML, so a git host shows the header as a table, and
// encoding/json reads and writes it: there is no YAML dependency. The body
// is the content and one line end.
//
// A tombstone is "deleted: true" and no body. Without it a delete cannot
// reach another machine, because a missing file does not say "deleted".
// The version number is not written: it is the count of one store.
func encodeMemoryFile(m ExportMemory) ([]byte, error) {
	updated := time.Unix(m.CreatedAt, 0).UTC().Format(time.RFC3339)
	if t, err := time.Parse(time.RFC3339, updated); err != nil || t.Unix() != m.CreatedAt {
		return nil, fmt.Errorf("the time %d has no RFC 3339 form", m.CreatedAt)
	}
	var b bytes.Buffer
	b.WriteString(memFileFence + "\n")
	field := func(key string, value any) error {
		text, err := headerValue(value)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		b.WriteString(key + ": " + text + "\n")
		return nil
	}
	if err := field("keypath", m.Keypath); err != nil {
		return nil, err
	}
	if err := field("updated", updated); err != nil {
		return nil, err
	}
	if m.Tombstone {
		if err := field("deleted", true); err != nil {
			return nil, err
		}
		b.WriteString(memFileFence + "\n")
		return b.Bytes(), nil
	}
	if m.Category != "" {
		if err := field("category", m.Category); err != nil {
			return nil, err
		}
	}
	if len(m.Topics) > 0 {
		if err := field("topics", m.Topics); err != nil {
			return nil, err
		}
	}
	if m.Source != "" {
		if err := field("source", m.Source); err != nil {
			return nil, err
		}
	}
	b.WriteString(memFileFence + "\n")
	b.WriteString(m.Content)
	b.WriteByte('\n')
	return b.Bytes(), nil
}

// headerValue gives the JSON text of one header value on one line. It
// refuses text that is not UTF-8: encoding/json replaces each such byte,
// and the file would then not hold the value of the store.
func headerValue(value any) (string, error) {
	var texts []string
	switch v := value.(type) {
	case string:
		texts = []string{v}
	case []string:
		texts = v
	}
	for _, text := range texts {
		if !utf8.ValidString(text) {
			return "", errors.New("the text is not UTF-8")
		}
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	// "<" and "&" stay readable in the file. The encoder still writes each
	// control character and each line separator as an escape.
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return "", err
	}
	return strings.TrimSuffix(b.String(), "\n"), nil
}

// decodeMemoryFile reads the text of a memory file. It is strict: an
// unknown key, a key that occurs two times, a missing keypath or time, and
// a header that is not complete are errors. A git merge conflict changes
// the "updated" line of the two sides, so its markers are in the header
// and the file is refused. The version of the result is 1.
func decodeMemoryFile(data []byte) (ExportMemory, error) {
	m := ExportMemory{Version: 1}
	rest, ok := bytes.CutPrefix(data, []byte(memFileFence+"\n"))
	if !ok {
		return m, fmt.Errorf("the first line is not %q", memFileFence)
	}
	seen := map[string]bool{}
	var updated string
	for {
		line, after, found := bytes.Cut(rest, []byte("\n"))
		if !found {
			return m, fmt.Errorf("the header has no closing %q line", memFileFence)
		}
		rest = after
		if string(line) == memFileFence {
			break
		}
		key, value, ok := strings.Cut(string(line), ": ")
		if !ok {
			return m, fmt.Errorf("the header line %.80q is not \"key: value\"", line)
		}
		if seen[key] {
			return m, fmt.Errorf("the header key %q occurs two times", key)
		}
		seen[key] = true
		var target any
		switch key {
		case "keypath":
			target = &m.Keypath
		case "updated":
			target = &updated
		case "deleted":
			target = &m.Tombstone
		case "category":
			target = &m.Category
		case "topics":
			target = &m.Topics
		case "source":
			target = &m.Source
		default:
			return m, fmt.Errorf("unknown header key %.80q", key)
		}
		if err := json.Unmarshal([]byte(value), target); err != nil {
			return m, fmt.Errorf("the value of the header key %q is not JSON of the correct type: %w", key, err)
		}
	}
	if m.Keypath == "" {
		return m, errors.New("the header has no keypath")
	}
	t, err := time.Parse(time.RFC3339, updated)
	if err != nil {
		return m, fmt.Errorf("the header key \"updated\" must hold an RFC 3339 time: %w", err)
	}
	m.CreatedAt = t.Unix()
	if m.Tombstone {
		if len(rest) != 0 {
			return m, errors.New("a deleted memory must have no body")
		}
		m.Category, m.Topics, m.Source = "", nil, ""
		return m, nil
	}
	m.Content = strings.TrimSuffix(string(rest), "\n")
	return m, nil
}

// memoryPath gives the path of the memory file of a keypath, with "/"
// between the parts and relative to the directory of its owner.
//
// A keypath of lower-case ASCII segments becomes directories: "a.b.c" is
// "a/b/c.md". Each other keypath (upper case, another script, a Windows
// device name, a long name) gets a name from its hash below memOtherDir.
// Stores hold such names from older clients, and a file system that
// ignores case would give "Notes.x" and "notes.x" one file. The rule is
// total and two keypaths never get paths that differ only in case.
//
// The path is for people and for git. A reader takes the keypath from the
// header of the file, never from the path.
func memoryPath(keypath string) string {
	if len(keypath) <= maxPortableKeypath {
		segments := strings.Split(keypath, ".")
		if !slices.ContainsFunc(segments, func(s string) bool { return !portableSegment(s) }) {
			return strings.Join(segments, "/") + memFileExt
		}
	}
	sum := sha256.Sum256([]byte(keypath))
	return memOtherDir + "/" + hex.EncodeToString(sum[:16]) + memFileExt
}

// portableSegment reports whether a keypath segment is a safe name for a
// file or a directory on each supported system: lower-case ASCII letters,
// digits, "_" and "-", and not a Windows device name.
func portableSegment(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' && c != '-' {
			return false
		}
	}
	return !isWindowsDevice(s)
}

// isWindowsDevice reports whether a lower-case name is a device name of
// Windows. Windows refuses a file with such a name, with an extension too.
func isWindowsDevice(s string) bool {
	switch s {
	case "con", "prn", "aux", "nul":
		return true
	}
	return len(s) == 4 && (s[:3] == "com" || s[:3] == "lpt") && s[3] >= '0' && s[3] <= '9'
}
