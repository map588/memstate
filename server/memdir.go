package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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
	memDirName          = ".memstate"
	memDirMarker        = "memstate.json"
	memDirAttributes    = ".gitattributes"
	memDirFormat        = "memstate-dir"
	memDirFormatVersion = 1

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

// memDirConfig is the marker file of a memory directory. The file makes
// the directory known as one, and it holds the options that each machine
// follows.
type memDirConfig struct {
	Format        string `json:"format"`
	FormatVersion int    `json:"format_version"`
	// ByHost puts the memory files that a machine writes below a directory
	// with the host slug of that machine.
	ByHost bool `json:"by_host"`
}

// errNoMemDir says that a directory has no marker file.
var errNoMemDir = errors.New("no memory directory")

// readMemDirConfig reads the marker file of the memory directory at root.
// A marker of a later format is refused, as an export file is.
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
	if cfg.FormatVersion != memDirFormatVersion {
		return cfg, fmt.Errorf("%s: format_version %d (this build reads %d)",
			memDirMarker, cfg.FormatVersion, memDirFormatVersion)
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
	root   string // the .memstate directory
	byHost bool
	host   string // the host slug of this machine
}

// openMemDir opens the memory directory at root. It returns errNoMemDir
// when root has no marker file.
func openMemDir(root string) (*memDir, error) {
	cfg, err := readMemDirConfig(root)
	if err != nil {
		return nil, err
	}
	d := &memDir{root: filepath.Clean(root), byHost: cfg.ByHost, host: memDirHost()}
	if d.byHost && !portableSegment(d.host) {
		return nil, fmt.Errorf("the host slug %q cannot be the name of a directory", d.host)
	}
	return d, nil
}

// dirFile is one memory file of a memory directory.
type dirFile struct {
	rel string // the path below the directory, with "/"
	// owner is the host directory that holds the file, and "" for a file
	// that is not below one.
	owner string
	mem   ExportMemory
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
func readMemDir(root string) (map[string][]dirFile, error) {
	files := map[string][]dirFile{}
	var bad []error
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() || filepath.Ext(path) != memFileExt {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		m, err := decodeMemoryFile(data)
		if err != nil {
			bad = append(bad, fmt.Errorf("%s: %w", rel, err))
			return nil
		}
		want := memoryPath(m.Keypath)
		owner, below := strings.CutSuffix(rel, "/"+want)
		if rel == want {
			owner = ""
		} else if !below || strings.Contains(owner, "/") {
			bad = append(bad, fmt.Errorf("%s: the path does not agree with the keypath %q of the header (%s, or that path below one host directory)",
				rel, m.Keypath, want))
			return nil
		}
		files[m.Keypath] = append(files[m.Keypath], dirFile{rel: rel, owner: owner, mem: m})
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

// bestFile gives the file that counts for a keypath that more than one file
// holds: the newest. For files of one time it is the first path, so that
// each machine selects the same file.
func bestFile(files []dirFile) dirFile {
	best := files[0]
	for _, f := range files[1:] {
		if f.mem.CreatedAt > best.mem.CreatedAt ||
			(f.mem.CreatedAt == best.mem.CreatedAt && f.rel < best.rel) {
			best = f
		}
	}
	return best
}

// owns reports whether this machine can write and remove f. With by_host a
// machine changes only the files below its host directory, so two machines
// never change one file and a git merge of their work has no conflict.
// Without by_host each file belongs to each machine.
func (d *memDir) owns(f dirFile) bool {
	return !d.byHost || f.owner == d.host
}

// pathOf gives the path of the file that this machine writes for a keypath.
func (d *memDir) pathOf(keypath string) string {
	if d.byHost {
		return d.host + "/" + memoryPath(keypath)
	}
	return memoryPath(keypath)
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

// SaveStats reports what a save did to a memory directory.
type SaveStats struct {
	Added     int // no file held the keypath
	Updated   int // the store was newer than the file
	Deleted   int // the store holds a tombstone that is newer than the file
	Unchanged int // the file holds the state of the store
	// Removed lists the files that the save removed: an older file of a
	// keypath that a newer file holds, and the file of a purged keypath.
	Removed []string
	// FileNewer lists the keypaths whose file is newer than the store.
	FileNewer []string
	// SameTime lists the keypaths whose file and store version have one
	// time and not one state. Neither side wins.
	SameTime []string
	// NotInStore lists the keypaths of files that the store does not hold.
	NotInStore []string
	// PurgedKept lists the keypaths that were purged here and that a file
	// of another host still holds.
	PurgedKept []string
}

// changes gives the number of files that the save wrote or removed.
func (st *SaveStats) changes() int {
	return st.Added + st.Updated + st.Deleted + len(st.Removed)
}

// save writes the current memories of a project to the memory directory.
//
// The newest version wins, as in Merge: save writes a file only when the
// store holds another state and is newer than the file, and it lists the
// keypaths that it did not write. force makes the store win, and gives the
// file a time after the older file, so that the forced state is also the
// newest one for the other machines. A file is written only when the state
// differs, so a second save writes nothing.
//
// A tombstone becomes a file only when a file holds the keypath: with no
// file, no other machine has the memory from here.
//
// A keypath that was purged here loses its file when the file is not newer
// than the purge: a purge says that the memory must not be in the
// collection. Git history still holds the text.
func (d *memDir) save(s *Store, project string, force bool) (*SaveStats, error) {
	files, err := readMemDir(d.root)
	if err != nil {
		return nil, err
	}
	current, err := latestVersions(s, project)
	if err != nil {
		return nil, err
	}
	holder := map[string]string{} // path of each file to its keypath
	keypaths := make([]string, 0, len(current)+len(files))
	for kp, group := range files {
		for _, f := range group {
			holder[f.rel] = kp
		}
		if _, ok := current[kp]; !ok {
			keypaths = append(keypaths, kp)
		}
	}
	for kp := range current {
		keypaths = append(keypaths, kp)
	}
	slices.Sort(keypaths)

	st := &SaveStats{}
	remove := func(group []dirFile, keep string) error {
		removed, err := d.removeOwned(group, keep)
		st.Removed = append(st.Removed, removed...)
		return err
	}
	for _, kp := range keypaths {
		group := files[kp]
		local, inStore := current[kp]
		if !inStore {
			at, purged, err := purgedAt(s.db, project, kp)
			if err != nil {
				return st, err
			}
			if !purged || bestFile(group).mem.CreatedAt > at {
				st.NotInStore = append(st.NotInStore, kp)
				continue
			}
			before := len(st.Removed)
			if err := remove(group, ""); err != nil {
				return st, err
			}
			if len(st.Removed)-before < len(group) {
				st.PurgedKept = append(st.PurgedKept, kp)
			}
			continue
		}
		if len(group) == 0 {
			if local.Tombstone {
				continue
			}
		} else {
			best := bestFile(group)
			switch {
			case sameMemoryState(local, best.mem):
				if err := remove(group, best.rel); err != nil {
					return st, err
				}
				st.Unchanged++
				continue
			case local.CreatedAt > best.mem.CreatedAt:
			case force:
				local.CreatedAt = best.mem.CreatedAt + 1
			case local.CreatedAt == best.mem.CreatedAt:
				st.SameTime = append(st.SameTime, kp)
				continue
			default:
				st.FileNewer = append(st.FileNewer, kp)
				continue
			}
		}
		target := d.pathOf(kp)
		if other, taken := holder[target]; taken && other != kp {
			return st, fmt.Errorf("the file %s holds the keypath %q, and the keypath %q needs that path", target, other, kp)
		}
		data, err := encodeMemoryFile(local)
		if err != nil {
			return st, fmt.Errorf("keypath %q: %w", kp, err)
		}
		if err := writeFileAtomic(filepath.Join(d.root, filepath.FromSlash(target)), data); err != nil {
			return st, err
		}
		if err := remove(group, target); err != nil {
			return st, err
		}
		switch {
		case len(group) == 0:
			st.Added++
		case local.Tombstone:
			st.Deleted++
		default:
			st.Updated++
		}
	}
	return st, nil
}

// removeOwned removes the files of group that this machine owns, except
// the file at keep, and then each directory that became empty. It returns
// the paths that it removed.
func (d *memDir) removeOwned(group []dirFile, keep string) ([]string, error) {
	var removed []string
	for _, f := range group {
		if f.rel == keep || !d.owns(f) {
			continue
		}
		path := filepath.Join(d.root, filepath.FromSlash(f.rel))
		if err := os.Remove(path); err != nil {
			return removed, err
		}
		removed = append(removed, f.rel)
		// os.Remove refuses a directory that is not empty, which ends
		// the loop. The loop never reaches the memory directory itself.
		for dir := filepath.Dir(path); len(dir) > len(d.root); dir = filepath.Dir(dir) {
			if os.Remove(dir) != nil {
				break
			}
		}
	}
	return removed, nil
}

// LoadStats is the result of a load: the counts of the merge, and the
// keypaths that the load did not take.
type LoadStats struct {
	MergeStats
	// StoreNewer lists the keypaths where the store holds another state
	// that is newer than the file. The next save writes that state.
	StoreNewer []string
	// SameTime lists the keypaths where the file and the store hold
	// another state with one time. No side wins.
	SameTime []string
}

// load merges the memory files into the store with Store.Merge, so the
// rules are those of an import: a keypath that the store does not hold
// comes in, a file that is newer than the store wins, and force makes each
// file win. Vectors are not in the files: the caller makes them with the
// embedder of this machine.
//
// A memory that is equal in the file and in the store does not go into
// the merge, and it counts as unchanged. Merge would count it as "kept"
// when the file is not newer, and that count is for a store that wins.
//
// load reads and checks each file before it changes the store. A directory
// with no memory file changes nothing and makes no project.
func (d *memDir) load(s *Store, project string, force bool) (*LoadStats, error) {
	files, err := readMemDir(d.root)
	if err != nil {
		return nil, err
	}
	st := &LoadStats{MergeStats: MergeStats{ProjectID: project}}
	if len(files) == 0 {
		return st, nil
	}
	current, err := latestVersions(s, project)
	if err != nil {
		return nil, err
	}
	memories := make([]ExportMemory, 0, len(files))
	equal := 0
	for keypath, group := range files {
		m := bestFile(group).mem
		cur, held := current[keypath]
		switch {
		case held && sameMemoryState(cur, m):
			equal++
			continue
		case held && !force && cur.CreatedAt > m.CreatedAt:
			st.StoreNewer = append(st.StoreNewer, keypath)
		case held && !force && cur.CreatedAt == m.CreatedAt:
			st.SameTime = append(st.SameTime, keypath)
		}
		memories = append(memories, m)
	}
	slices.Sort(st.StoreNewer)
	slices.Sort(st.SameTime)
	if len(memories) > 0 {
		var stats []MergeStats
		stats, err = s.Merge(&ExportData{
			Format:        exportFormat,
			FormatVersion: exportFormatVersion,
			Projects:      []ProjectExport{{ProjectID: project, Memories: memories}},
		}, "", force)
		if len(stats) == 1 {
			st.MergeStats = stats[0]
		}
	}
	st.Unchanged += equal
	return st, err
}
