package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// The memory directory is the directory .memstate in a git repository. It
// holds the current memories of the project as text, one memory file for
// one keypath, so that git carries them between machines. The files are the
// source of truth of the project; the store is the search index and the
// work buffer of each machine. "memstate save" writes the changes of the
// store to the files, and "memstate load" brings the merged state of the
// files into the store. Both are human actions, direct on SQLite like
// export and import. There is no HTTP route and no MCP tool for them.
//
// Format 2 (2026-12-12). Each machine writes only below its own host
// directory, so git never merges one file from two machines; that also
// holds for encrypted files, which git cannot merge. Each file carries a
// version vector (vclock). For one keypath, a file whose clock is at least
// each other clock is the truth; two files that do not order and hold other
// states are a conflict, which the user resolves. The store records, for
// each keypath, the clock and the state that it last synced (memdir_base),
// so a save knows a local change from a change that it did not load yet.
//
// A memory file holds the current version only: git holds the history of
// the file. It holds no vector and no model name: each machine makes its
// own vectors, with its own model, after a load.

const (
	memDirName          = ".memstate"
	memDirMarker        = "memstate.json"
	memDirAttributes    = ".gitattributes"
	memDirFormat        = "memstate-dir"
	memDirFormatVersion = 2
	// memDirFormatOld is the format before version vectors: newest wins,
	// files at the top or below a host directory. Only init reads it, to
	// convert the directory.
	memDirFormatOld = 1

	memFileExt   = ".md"
	memFileFence = "---"
	// memOtherDir holds the memory files of the keypaths that have no
	// portable path. "@" is not a name character, so no keypath gives it.
	memOtherDir = "@"
	// maxPortableKeypath keeps a path below the 260 characters of a Windows
	// path, with room for the repository and the host directory.
	maxPortableKeypath = 180
)

// encodeMemoryFile gives the text of the memory file of m with its clock.
//
// The header is one "key: value" line for each field, and each value is
// JSON. That is also YAML, so a git host shows the header as a table, and
// encoding/json reads and writes it: there is no YAML dependency. The body
// is the content and one line end.
//
// A tombstone is "deleted: true" and no body. Without it a delete cannot
// reach another machine, because a missing file does not say "deleted".
// The version number is not written: it is the count of one store. The
// time is for people and for the strategy "newest"; the clock decides.
func encodeMemoryFile(m ExportMemory, clock vclock) ([]byte, error) {
	if err := clock.check(); err != nil {
		return nil, err
	}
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
	b.WriteString("clock: " + clock.text() + "\n")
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
// and the file is refused. The version of the result is 1. The clock is
// nil in a file of format 1; a reader of format 2 refuses that.
func decodeMemoryFile(data []byte) (ExportMemory, vclock, error) {
	m := ExportMemory{Version: 1}
	var clock vclock
	rest, ok := bytes.CutPrefix(data, []byte(memFileFence+"\n"))
	if !ok {
		return m, nil, fmt.Errorf("the first line is not %q", memFileFence)
	}
	seen := map[string]bool{}
	var updated string
	for {
		line, after, found := bytes.Cut(rest, []byte("\n"))
		if !found {
			return m, nil, fmt.Errorf("the header has no closing %q line", memFileFence)
		}
		rest = after
		if string(line) == memFileFence {
			break
		}
		key, value, ok := strings.Cut(string(line), ": ")
		if !ok {
			return m, nil, fmt.Errorf("the header line %.80q is not \"key: value\"", line)
		}
		if seen[key] {
			return m, nil, fmt.Errorf("the header key %q occurs two times", key)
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
		case "clock":
			target = &clock
		default:
			return m, nil, fmt.Errorf("unknown header key %.80q", key)
		}
		if err := json.Unmarshal([]byte(value), target); err != nil {
			return m, nil, fmt.Errorf("the value of the header key %q is not JSON of the correct type: %w", key, err)
		}
	}
	if m.Keypath == "" {
		return m, nil, errors.New("the header has no keypath")
	}
	if seen["clock"] {
		if err := clock.check(); err != nil {
			return m, nil, err
		}
	}
	t, err := time.Parse(time.RFC3339, updated)
	if err != nil {
		return m, nil, fmt.Errorf("the header key \"updated\" must hold an RFC 3339 time: %w", err)
	}
	m.CreatedAt = t.Unix()
	if m.Tombstone {
		if len(rest) != 0 {
			return m, nil, errors.New("a deleted memory must have no body")
		}
		m.Category, m.Topics, m.Source = "", nil, ""
		return m, clock, nil
	}
	m.Content = strings.TrimSuffix(string(rest), "\n")
	return m, clock, nil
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

// memDirConfig is the marker file of a memory directory. The file makes
// the directory known as one, and it holds the options that each machine
// follows.
type memDirConfig struct {
	Format        string `json:"format"`
	FormatVersion int    `json:"format_version"`
	// ByHost is an option of format 1: the files of each machine below a
	// directory with its host slug. Format 2 always has that layout.
	ByHost bool `json:"by_host,omitempty"`
	// Encryption is set for an encrypted directory (memcrypt.go).
	Encryption *memDirEncryption `json:"encryption,omitempty"`
}

// memDirEncryption names the cipher and the key of an encrypted directory.
// The key id is public: it names the key in the key store of each machine.
type memDirEncryption struct {
	Cipher string `json:"cipher"`
	KeyID  string `json:"key_id"`
}

// errNoMemDir says that a directory has no marker file.
var errNoMemDir = errors.New("no memory directory")

// errOldMemDir says that a directory has the format before version
// vectors. "memstate init" converts it.
var errOldMemDir = errors.New("the memory directory has format 1; run \"memstate init\" one time on one machine to convert it to format 2, commit, then pull on the other machines")

// readMemDirConfig reads the marker file of the memory directory at root.
// A marker of a later format is refused, as an export file is. A marker of
// format 1 is read, so that init can convert the directory.
func readMemDirConfig(root string) (memDirConfig, error) {
	var cfg memDirConfig
	data, err := os.ReadFile(filepath.Join(root, memDirMarker))
	if errors.Is(err, fs.ErrNotExist) {
		return cfg, errNoMemDir
	}
	if err != nil {
		return cfg, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return cfg, fmt.Errorf("%s: %w", memDirMarker, err)
	}
	if cfg.Format != memDirFormat {
		return cfg, fmt.Errorf("%s: the format is %q, not %q", memDirMarker, cfg.Format, memDirFormat)
	}
	if cfg.FormatVersion != memDirFormatVersion && cfg.FormatVersion != memDirFormatOld {
		return cfg, fmt.Errorf("%s: format_version %d (this build reads %d)",
			memDirMarker, cfg.FormatVersion, memDirFormatVersion)
	}
	// Format 1 had no encryption, and its conversion reads plain files: a
	// marker with both was changed by hand.
	if cfg.FormatVersion == memDirFormatOld && cfg.Encryption != nil {
		return cfg, fmt.Errorf("%s: format_version %d has no encryption; restore the file from git history",
			memDirMarker, memDirFormatOld)
	}
	return cfg, nil
}

func writeMemDirConfig(root string, cfg memDirConfig) error {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(root, memDirMarker), append(data, '\n'))
}

// writeFileAtomic writes data to a temporary file in the directory of path
// and renames it to path, so that a reader never gets a part of a file.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".memstate-*.tmp")
	if err != nil {
		return err
	}
	// After the rename the temporary name is gone and this does nothing.
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// memDirHost names this machine in a memory directory. Tests replace it to
// act as two machines.
var memDirHost = hostSlug

// memDir is one memory directory, as this machine uses it.
type memDir struct {
	root string // the .memstate directory
	host string // the host slug of this machine: the directory that it writes
	// crypt is the cipher of an encrypted directory, and nil for a plain
	// one.
	crypt *memCrypt
}

// openMemDir opens the memory directory at root. It returns errNoMemDir
// when root has no marker file, and errOldMemDir for format 1. An
// encrypted directory needs its key in the key store keyDir; without it
// the error wraps errNoMemKey.
func openMemDir(root, keyDir string) (*memDir, error) {
	cfg, err := readMemDirConfig(root)
	if err != nil {
		return nil, err
	}
	if cfg.FormatVersion == memDirFormatOld {
		return nil, errOldMemDir
	}
	d := &memDir{root: filepath.Clean(root), host: memDirHost()}
	if !portableSegment(d.host) {
		return nil, fmt.Errorf("the host slug %q cannot be the name of a directory", d.host)
	}
	if e := cfg.Encryption; e != nil {
		if e.Cipher != memCipherName {
			return nil, fmt.Errorf("%s: the cipher is %q (this build has %s)", memDirMarker, e.Cipher, memCipherName)
		}
		if d.crypt, err = loadMemKey(keyDir, e.KeyID); err != nil {
			return nil, err
		}
	}
	return d, nil
}

// dirFile is one memory file of a memory directory.
type dirFile struct {
	rel string // the path below the directory, with "/"
	// owner is the host directory that holds the file, and "" for a file
	// that is not below one (format 1 only).
	owner string
	mem   ExportMemory
	clock vclock // nil in format 1
}

// maxDirErrors is the number of bad files that readMemDir names.
const maxDirErrors = 10

// readMemDir reads each memory file below root and groups the files by
// keypath. It reads all files before it returns, and one file that it
// cannot use is an error: a caller must not change a store or a directory
// from a part of the files.
//
// The keypath comes from the header. The path must agree with it: the path
// of memoryPath, or that path below one host directory. A file that a
// person moved or copied is thus an error and not a second copy.
//
// With v2 (format 2) each file must be below a host directory and carry a
// clock with a counter for that host: a machine raises its own counter on
// each file that it writes, so a file without it was copied from another
// host directory.
func readMemDir(root string, v2 bool, c *memCrypt) (map[string][]dirFile, error) {
	files := map[string][]dirFile{}
	var bad []error
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		ext := filepath.Ext(path)
		if !entry.Type().IsRegular() || (ext != memFileExt && ext != memSealExt) {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		switch {
		case c != nil && ext == memFileExt:
			bad = append(bad, fmt.Errorf("%s: a plain memory file in an encrypted directory", rel))
			return nil
		case c == nil && ext == memSealExt:
			bad = append(bad, fmt.Errorf("%s: an encrypted memory file in a plain directory", rel))
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if c != nil {
			if data, err = c.open(rel, data); err != nil {
				bad = append(bad, fmt.Errorf("%s: %w", rel, err))
				return nil
			}
		}
		m, clock, err := decodeMemoryFile(data)
		if err != nil {
			bad = append(bad, fmt.Errorf("%s: %w", rel, err))
			return nil
		}
		want := memoryPath(m.Keypath)
		if c != nil {
			want = c.fileName(m.Keypath)
		}
		owner, below := strings.CutSuffix(rel, "/"+want)
		if rel == want {
			owner = ""
		} else if !below || strings.Contains(owner, "/") {
			bad = append(bad, fmt.Errorf("%s: the path does not agree with the keypath %q of the header (%s, or that path below one host directory)",
				rel, m.Keypath, want))
			return nil
		}
		if v2 {
			switch {
			case owner == "":
				bad = append(bad, fmt.Errorf("%s: a file of format 2 must be below a host directory", rel))
				return nil
			case clock == nil:
				bad = append(bad, fmt.Errorf("%s: the header has no clock", rel))
				return nil
			case clock[owner] == 0:
				bad = append(bad, fmt.Errorf("%s: the clock has no counter for the host %q of the directory", rel, owner))
				return nil
			}
		}
		files[m.Keypath] = append(files[m.Keypath], dirFile{rel: rel, owner: owner, mem: m, clock: clock})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(bad) > maxDirErrors {
		more := fmt.Errorf("and %d more files", len(bad)-maxDirErrors)
		bad = append(bad[:maxDirErrors:maxDirErrors], more)
	}
	if len(bad) > 0 {
		return nil, errors.Join(bad...)
	}
	return files, nil
}

// read reads the files of a format 2 directory.
func (d *memDir) read() (map[string][]dirFile, error) { return readMemDir(d.root, true, d.crypt) }

// newestFile is the rule of format 1: the newest file counts, and for one
// time the first path. Only the conversion to format 2 uses it.
func newestFile(files []dirFile) dirFile {
	best := files[0]
	for _, f := range files[1:] {
		if f.mem.CreatedAt > best.mem.CreatedAt ||
			(f.mem.CreatedAt == best.mem.CreatedAt && f.rel < best.rel) {
			best = f
		}
	}
	return best
}

// heads gives the files of one keypath that no other file supersedes, in
// path order.
func heads(group []dirFile) []dirFile {
	var out []dirFile
	for _, f := range group {
		if !slices.ContainsFunc(group, func(g dirFile) bool { return f.clock.less(g.clock) }) {
			out = append(out, f)
		}
	}
	slices.SortFunc(out, func(a, b dirFile) int { return strings.Compare(a.rel, b.rel) })
	return out
}

// truthOf gives the merged state of one keypath: the head when the heads
// hold one state, with the join of their clocks. conflict is true when the
// heads hold more than one state: changes that did not see each other.
func truthOf(group []dirFile) (head dirFile, clock vclock, conflict bool) {
	hs := heads(group)
	state := stateHash(&hs[0].mem)
	clocks := make([]vclock, len(hs))
	for i, f := range hs {
		if stateHash(&f.mem) != state {
			return dirFile{}, nil, true
		}
		clocks[i] = f.clock
	}
	return hs[0], joinClocks(clocks...), false
}

// ownFile gives the file of this machine in a group, or nil.
func (d *memDir) ownFile(group []dirFile) *dirFile {
	for i := range group {
		if group[i].owner == d.host {
			return &group[i]
		}
	}
	return nil
}

// pathOf gives the path of the file that this machine writes for a keypath.
func (d *memDir) pathOf(keypath string) string {
	if d.crypt != nil {
		return d.host + "/" + d.crypt.fileName(keypath)
	}
	return d.host + "/" + memoryPath(keypath)
}

// fileData gives the bytes of the memory file at rel: the text of
// encodeMemoryFile, sealed in an encrypted directory.
func (d *memDir) fileData(rel string, m ExportMemory, clock vclock) ([]byte, error) {
	data, err := encodeMemoryFile(m, clock)
	if err != nil || d.crypt == nil {
		return data, err
	}
	return d.crypt.seal(rel, data), nil
}

// sameMemoryState reports whether two versions hold one state: both
// deleted, or the same content, category and topics. This is the rule by
// which writeExec makes no new version. The source and the time are not
// state.
func sameMemoryState(a, b ExportMemory) bool {
	if a.Tombstone || b.Tombstone {
		return a.Tombstone == b.Tombstone
	}
	return a.Content == b.Content && a.Category == b.Category && slices.Equal(a.Topics, b.Topics)
}

// latestVersions gives the latest version of each keypath of a project,
// tombstones included. A project that the store does not hold has none.
func latestVersions(s *Store, project string) (map[string]ExportMemory, error) {
	current := map[string]ExportMemory{}
	data, err := s.Export([]string{project})
	if errors.Is(err, ErrProjectNotFound) {
		return current, nil
	}
	if err != nil {
		return nil, err
	}
	for _, pe := range data.Projects {
		// Export gives the versions of a keypath in order, so the last
		// one stays.
		for _, m := range pe.Memories {
			current[m.Keypath] = m
		}
	}
	return current, nil
}

// stateHash identifies the state of a version: content, category and
// topics, the fields that sameMemoryState compares. Time, source and
// version number are not state. A deleted version and a missing version
// have one state, the empty hash, because neither holds a fact.
func stateHash(m *ExportMemory) string {
	if m == nil || m.Tombstone {
		return ""
	}
	topics := m.Topics
	if topics == nil {
		topics = []string{}
	}
	b, err := json.Marshal(struct {
		Content  string   `json:"content"`
		Category string   `json:"category"`
		Topics   []string `json:"topics"`
	}{m.Content, m.Category, topics})
	if err != nil {
		panic(err) // strings only: Marshal cannot fail
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// memBase is what the store of this machine last synced for one keypath:
// the clock of the files and the state. A store state that differs from
// the base is a local change; a file clock above the base is a change of
// another machine.
type memBase struct {
	clock vclock
	state string
}

func readBases(s *Store, project string) (map[string]memBase, error) {
	rows, err := s.db.Query("SELECT keypath, clock, state FROM memdir_base WHERE project_id=?", project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]memBase{}
	for rows.Next() {
		var kp, clock, state string
		if err := rows.Scan(&kp, &clock, &state); err != nil {
			return nil, err
		}
		b := memBase{state: state}
		if err := json.Unmarshal([]byte(clock), &b.clock); err != nil {
			return nil, fmt.Errorf("the base clock of %q: %w", kp, err)
		}
		out[kp] = b
	}
	return out, rows.Err()
}

func setBase(exec dbExec, project, keypath string, b memBase) error {
	_, err := exec.Exec(
		"INSERT INTO memdir_base(project_id, keypath, clock, state) VALUES(?, ?, ?, ?) "+
			"ON CONFLICT(project_id, keypath) DO UPDATE SET clock=excluded.clock, state=excluded.state",
		project, keypath, b.clock.text(), b.state)
	return err
}

// SaveStats reports what a save did to a memory directory.
type SaveStats struct {
	Added     int // a live keypath that this machine had no file for
	Updated   int // a local change of a keypath that this machine had a file for
	Deleted   int // a local delete of a keypath that a file holds
	Unchanged int // the files hold the state of the store
	// Removed lists the files that the save removed: a file of this
	// machine that a file of another machine supersedes, and the file of a
	// purged keypath.
	Removed []string
	// NotInStore lists the keypaths of files that the store does not hold
	// (run "memstate load").
	NotInStore []string
	// PurgedKept lists the keypaths that were purged here and that a file
	// of another host still holds.
	PurgedKept []string
}

// changes gives the number of files that the save wrote or removed.
func (st *SaveStats) changes() int {
	return st.Added + st.Updated + st.Deleted + len(st.Removed)
}

// save writes each local change of the project to the directory of this
// machine. A local change is a store state that differs from the base. The
// new file gets the base clock, joined with the clock of the old file of
// this machine, with the counter of this machine raised: it supersedes
// each version that this machine loaded, and it does not order with a
// change of another machine that this machine did not load (a conflict).
//
// A keypath with no base whose state a file holds takes the clock of that
// file and needs no write (a new clone, a converted directory). A save
// writes nothing when nothing changed, and it removes the file of this
// machine that a file of another machine supersedes.
//
// A tombstone becomes a file only when a file holds the keypath: with no
// file, no other machine has the memory from here.
//
// A keypath that was purged here loses its file when no file is newer than
// the purge: a purge says that the memory must not be in the collection.
// Git history still holds the text.
func (d *memDir) save(s *Store, project string) (*SaveStats, error) {
	files, err := d.read()
	if err != nil {
		return nil, err
	}
	current, err := latestVersions(s, project)
	if err != nil {
		return nil, err
	}
	bases, err := readBases(s, project)
	if err != nil {
		return nil, err
	}
	holder := map[string]string{} // path of each file to its keypath
	seen := map[string]bool{}
	var keypaths []string
	for kp, group := range files {
		for _, f := range group {
			holder[f.rel] = kp
		}
		seen[kp] = true
		keypaths = append(keypaths, kp)
	}
	for kp := range current {
		if !seen[kp] {
			keypaths = append(keypaths, kp)
		}
	}
	slices.Sort(keypaths)

	st := &SaveStats{}
	remove := func(f *dirFile) error {
		removed, err := d.removeOwned(f)
		st.Removed = append(st.Removed, removed...)
		return err
	}
	for _, kp := range keypaths {
		group := files[kp]
		own := d.ownFile(group)
		local, inStore := current[kp]
		if !inStore {
			at, purged, err := purgedAt(s.db, project, kp)
			if err != nil {
				return st, err
			}
			if !purged || slices.ContainsFunc(group, func(f dirFile) bool { return f.mem.CreatedAt > at }) {
				st.NotInStore = append(st.NotInStore, kp)
				continue
			}
			if own != nil {
				if err := remove(own); err != nil {
					return st, err
				}
			}
			if len(group) > 1 || (len(group) == 1 && own == nil) {
				st.PurgedKept = append(st.PurgedKept, kp)
			}
			if _, err := s.db.Exec("DELETE FROM memdir_base WHERE project_id=? AND keypath=?", project, kp); err != nil {
				return st, err
			}
			continue
		}
		state := stateHash(&local)
		base, hasBase := bases[kp]
		if !hasBase {
			var same []vclock
			for _, f := range group {
				if stateHash(&f.mem) == state {
					same = append(same, f.clock)
				}
			}
			if len(same) > 0 {
				base, hasBase = memBase{clock: joinClocks(same...), state: state}, true
				if err := setBase(s.db, project, kp, base); err != nil {
					return st, err
				}
			} else if local.Tombstone && len(group) == 0 {
				continue
			}
		}
		// The base says what this machine last synced. The directory covers
		// it when a file has a clock at least the base clock: that file is
		// the synced version, or a later change that load brings in. A git
		// checkout, a reset, a new worktree or a removed directory can take
		// each such file away; the store then holds a version that the
		// directory does not give.
		holds := hasBase && slices.ContainsFunc(group, func(f dirFile) bool { return base.clock.leq(f.clock) })
		if holds && base.state == state {
			st.Unchanged++
			if own != nil && slices.ContainsFunc(group, func(g dirFile) bool { return own.clock.less(g.clock) }) {
				if err := remove(own); err != nil {
					return st, err
				}
			}
			continue
		}
		var clock vclock
		switch {
		case hasBase && base.state == state && (own == nil || own.clock.leq(base.clock)):
			// Write the synced version again with its clock. Two branches
			// that do this give the same bytes, so git merges them. The
			// reader needs a counter of the owner.
			clock = base.clock
			if clock[d.host] == 0 {
				clock = clock.bump(d.host)
			}
		default:
			// A local change, or an own file that the base does not cover:
			// a new version that supersedes each version that this machine
			// saw.
			clock = base.clock
			if own != nil {
				clock = joinClocks(clock, own.clock)
			}
			clock = clock.bump(d.host)
		}
		target := d.pathOf(kp)
		if other, taken := holder[target]; taken && other != kp {
			return st, fmt.Errorf("the file %s holds the keypath %q, and the keypath %q needs that path", target, other, kp)
		}
		data, err := d.fileData(target, local, clock)
		if err != nil {
			return st, fmt.Errorf("keypath %q: %w", kp, err)
		}
		if err := writeFileAtomic(filepath.Join(d.root, filepath.FromSlash(target)), data); err != nil {
			return st, err
		}
		if err := setBase(s.db, project, kp, memBase{clock: clock, state: state}); err != nil {
			return st, err
		}
		switch {
		case local.Tombstone:
			st.Deleted++
		case own == nil:
			st.Added++
		default:
			st.Updated++
		}
	}
	return st, nil
}

// removeOwned removes f when this machine owns it, and then each directory
// that became empty. It returns the paths that it removed.
func (d *memDir) removeOwned(f *dirFile) ([]string, error) {
	if f.owner != d.host {
		return nil, nil
	}
	path := filepath.Join(d.root, filepath.FromSlash(f.rel))
	if err := os.Remove(path); err != nil {
		return nil, err
	}
	// os.Remove refuses a directory that is not empty, which ends the
	// loop. The loop never reaches the memory directory itself.
	for dir := filepath.Dir(path); len(dir) > len(d.root); dir = filepath.Dir(dir) {
		if os.Remove(dir) != nil {
			break
		}
	}
	return []string{f.rel}, nil
}

// LoadStats is the result of a load: the save that ran first, the counts
// of the writes into the store, and the conflicts.
type LoadStats struct {
	MergeStats
	Saved *SaveStats
	// Conflicts lists the keypaths whose files hold changes that did not
	// see each other. The store keeps its version until the user resolves
	// them with "memstate merge".
	Conflicts []string
	// Changed lists the keypaths that a write changed in the store while
	// the load ran. The load does not replace that write; the next load
	// saves it first.
	Changed []string
}

// loadBeforeImport runs between the read of the store and the transaction
// of a load. Tests use it to write in that window.
var loadBeforeImport = func() {}

// load brings the merged state of the files into the store. It saves
// first, so each local change is a file before the files are compared.
// For each keypath with no conflict, the head of the files comes in when
// its clock is above the base; a conflict changes nothing. Vectors are not
// in the files: the caller makes them with the embedder of this machine.
//
// load reads and checks each file before it changes the store, and it
// writes the store in one transaction. A directory with no memory file
// changes nothing and makes no project.
func (d *memDir) load(s *Store, project string) (*LoadStats, error) {
	saved, err := d.save(s, project)
	st := &LoadStats{MergeStats: MergeStats{ProjectID: project}, Saved: saved}
	if err != nil {
		return st, err
	}
	files, err := d.read()
	if err != nil {
		return st, err
	}
	if len(files) == 0 {
		return st, nil
	}
	current, err := latestVersions(s, project)
	if err != nil {
		return st, err
	}
	bases, err := readBases(s, project)
	if err != nil {
		return st, err
	}
	keypaths := slices.Sorted(maps.Keys(files))
	loadBeforeImport()
	tx, err := s.db.Begin()
	if err != nil {
		return st, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	madeProject := false
	for _, kp := range keypaths {
		head, clock, conflict := truthOf(files[kp])
		if conflict {
			st.Conflicts = append(st.Conflicts, kp)
			continue
		}
		state := stateHash(&head.mem)
		base, hasBase := bases[kp]
		if hasBase && clock.leq(base.clock) {
			st.Unchanged++
			continue
		}
		cur, held := current[kp]
		if (held && stateHash(&cur) == state) || (!held && head.mem.Tombstone) {
			if err := setBase(tx, project, kp, memBase{clock: clock, state: state}); err != nil {
				return st, err
			}
			st.Unchanged++
			continue
		}
		// A write after the read of the store is a local change that no
		// file holds yet: the import must not replace it.
		latest, err := getLatestExec(tx, project, kp)
		if err != nil {
			return st, err
		}
		if (latest == nil) != !held || (latest != nil && stateHash(&cur) != stateHash(ptrTo(memoryExport(latest)))) {
			st.Changed = append(st.Changed, kp)
			continue
		}
		if !madeProject {
			if err := ensureProject(tx, project); err != nil {
				return st, err
			}
			madeProject = true
		}
		skipped := len(st.SkippedPurged)
		// force: the clock decides, not the time, so the head comes in
		// also when its time is older than the version of the store.
		if err := mergeKeypath(tx, project, []ExportMemory{head.mem}, &st.MergeStats, true); err != nil {
			return st, fmt.Errorf("keypath %s: %w", kp, err)
		}
		if len(st.SkippedPurged) > skipped {
			continue
		}
		if err := setBase(tx, project, kp, memBase{clock: clock, state: state}); err != nil {
			return st, err
		}
	}
	if err := tx.Commit(); err != nil {
		return st, err
	}
	committed = true
	return st, nil
}

// convertOldMemDir converts a directory of format 1 to format 2 on this
// machine: it loads the files into the store with the old rule (the
// newest file wins against the store, as an import), removes each file of
// format 1, writes the marker of format 2 and saves. Each live memory of
// the project then has a file of this machine. Run it on one machine,
// commit, and pull on the others: a second machine that converts too
// changes the same files, and git gives a conflict.
func convertOldMemDir(root, host string, s *Store, project string) (*MergeStats, error) {
	old, err := readMemDir(root, false, nil)
	if err != nil {
		return nil, err
	}
	st := &MergeStats{ProjectID: project}
	if len(old) > 0 {
		memories := make([]ExportMemory, 0, len(old))
		for _, kp := range slices.Sorted(maps.Keys(old)) {
			memories = append(memories, newestFile(old[kp]).mem)
		}
		stats, err := s.Merge(&ExportData{
			Format:        exportFormat,
			FormatVersion: exportFormatVersion,
			Projects:      []ProjectExport{{ProjectID: project, Memories: memories}},
		}, "", false)
		if len(stats) == 1 {
			st = &stats[0]
		}
		if err != nil {
			return st, err
		}
	}
	d := &memDir{root: root, host: host}
	for _, group := range old {
		for _, f := range group {
			f.owner = host // each file of format 1 goes
			if _, err := d.removeOwned(&f); err != nil {
				return st, err
			}
		}
	}
	return st, writeMemDirConfig(root, memDirConfig{Format: memDirFormat, FormatVersion: memDirFormatVersion})
}
