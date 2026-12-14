package main

// memstate merge resolves the conflicts of the memory directory: a keypath
// whose head files (the files that no other file supersedes) hold more
// than one state. Two machines changed the memory and neither saw the
// change of the other, so memstate does not select a version: the user
// does, in a terminal, by a strategy, or by a file of answers that a
// skill writes from the JSON of "merge --json".
//
// A resolution is a new version with a clock above each head, so it
// supersedes each of them on each machine. Two machines that resolve one
// conflict to one state agree; two that resolve it to two states give a
// new conflict, as each concurrent change does.

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// mergeOption is one state that a conflict can take: the state of one or
// more head files, or the version of the store of this machine.
type mergeOption struct {
	// ID names the option in an answer: the start of the state hash, or
	// "deleted".
	ID string `json:"id"`
	// Hosts are the host directories whose head file holds the state.
	Hosts []string `json:"hosts"`
	// Store is true when the store of this machine holds the state.
	Store bool `json:"store"`
	// Replaced is true for a store version that no head file holds: a
	// file of another host replaced it. A strategy never selects it.
	Replaced bool     `json:"replaced,omitempty"`
	Updated  string   `json:"updated"`
	Deleted  bool     `json:"deleted,omitempty"`
	Category string   `json:"category,omitempty"`
	Topics   []string `json:"topics,omitempty"`
	Source   string   `json:"source,omitempty"`
	Content  string   `json:"content,omitempty"`
	mem      ExportMemory
}

// mergeConflict is one keypath in conflict.
type mergeConflict struct {
	Keypath string `json:"keypath"`
	// Guard identifies the conflict as it was asked: the head files with
	// their clocks and states, and the state of the store. An answer
	// applies only while the guard is the same.
	Guard   string        `json:"guard"`
	Options []mergeOption `json:"options"`
	// clock is the join of the heads, which is at least each file: a
	// resolution raises it for this host.
	clock vclock
}

// mergePlan is the JSON of "merge --json".
type mergePlan struct {
	Project   string          `json:"project"`
	Conflicts []mergeConflict `json:"conflicts"`
}

// mergeAnswer resolves one conflict. Exactly one of Take, Content and
// Delete is set.
type mergeAnswer struct {
	Keypath string  `json:"keypath"`
	Guard   string  `json:"guard"`
	Take    string  `json:"take,omitempty"`
	Content *string `json:"content,omitempty"`
	Delete  bool    `json:"delete,omitempty"`
}

// mergeAnswers is the file of "merge --answers".
type mergeAnswers struct {
	Answers []mergeAnswer `json:"answers"`
}

// MergeResult reports what applyMerge did with the answers.
type MergeResult struct {
	Resolved []string
	// Stale lists the answers whose conflict changed after the question:
	// a pull, a load or a write. Ask again.
	Stale []string
	// Gone lists the answers for a keypath that is not a conflict now.
	Gone []string
	// Purged lists the keypaths that were purged here: no resolution
	// writes them.
	Purged []string
	// StoreChanged is true when a resolution changed the store, so the
	// vectors need a backfill.
	StoreChanged bool
}

func optionID(state string) string {
	if state == "" {
		return "deleted"
	}
	return state[:12]
}

func ptrTo[T any](v T) *T { return &v }

func memoryExport(m *Memory) ExportMemory {
	return ExportMemory{Keypath: m.Keypath, Content: m.Content, Source: m.Source, Category: m.Category,
		Topics: m.Topics, Version: m.Version, Tombstone: m.Tombstone, CreatedAt: m.CreatedAt}
}

// conflictOf gives the conflict of one keypath, or false when its heads
// hold one state. cur is the version of the store (nil when the store does
// not hold the keypath). The save before a plan leaves the base of this
// machine at most the clock of a file, so the heads cover it.
func conflictOf(kp string, group []dirFile, cur *ExportMemory) (mergeConflict, bool) {
	if len(group) == 0 {
		return mergeConflict{}, false
	}
	if _, _, conflict := truthOf(group); !conflict {
		return mergeConflict{}, false
	}
	hs := heads(group)
	slices.SortFunc(hs, func(a, b dirFile) int { return strings.Compare(a.rel, b.rel) })
	c := mergeConflict{Keypath: kp}
	byState := map[string]int{}
	// The version of an option is the newest head file of its state. The
	// store time is not used: after a load it can differ from the file,
	// and each machine must see the same options.
	add := func(m ExportMemory) int {
		state := stateHash(&m)
		i, ok := byState[state]
		if !ok {
			i = len(c.Options)
			byState[state] = i
			c.Options = append(c.Options, mergeOption{ID: optionID(state), Hosts: []string{}, mem: m})
		} else if m.CreatedAt > c.Options[i].mem.CreatedAt {
			c.Options[i].mem = m
		}
		return i
	}
	guard := sha256.New()
	clocks := []vclock{}
	for _, f := range hs {
		i := add(f.mem)
		c.Options[i].Hosts = append(c.Options[i].Hosts, f.owner)
		clocks = append(clocks, f.clock)
		fmt.Fprintf(guard, "%s %s %s\n", f.rel, f.clock.text(), stateHash(&f.mem))
	}
	if cur != nil {
		if i, ok := byState[stateHash(cur)]; ok {
			c.Options[i].Store = true
		} else {
			c.Options = append(c.Options, mergeOption{ID: optionID(stateHash(cur)), Hosts: []string{},
				Store: true, Replaced: true, mem: *cur})
		}
		fmt.Fprintf(guard, "store %s\n", stateHash(cur))
	} else {
		fmt.Fprintln(guard, "store none")
	}
	c.clock = joinClocks(clocks...)
	c.Guard = hex.EncodeToString(guard.Sum(nil))[:16]
	// The version of this store first, then the others in the order of
	// their first host.
	slices.SortStableFunc(c.Options, func(a, b mergeOption) int {
		if a.Store != b.Store {
			if a.Store {
				return -1
			}
			return 1
		}
		return strings.Compare(strings.Join(a.Hosts, ","), strings.Join(b.Hosts, ","))
	})
	for i := range c.Options {
		o := &c.Options[i]
		o.Updated = time.Unix(o.mem.CreatedAt, 0).UTC().Format(time.RFC3339)
		o.Deleted = o.mem.Tombstone
		if !o.Deleted {
			o.Category, o.Topics, o.Source, o.Content = o.mem.Category, o.mem.Topics, o.mem.Source, o.mem.Content
		}
	}
	return c, true
}

// planMerge saves the local changes, as load does, and gives each
// conflict of the directory.
func (d *memDir) planMerge(s *Store, project string) (*mergePlan, *SaveStats, error) {
	saved, err := d.save(s, project)
	if err != nil {
		return nil, saved, err
	}
	files, err := d.read()
	if err != nil {
		return nil, saved, err
	}
	current, err := latestVersions(s, project)
	if err != nil {
		return nil, saved, err
	}
	plan := &mergePlan{Project: project, Conflicts: []mergeConflict{}}
	for _, kp := range slices.Sorted(maps.Keys(files)) {
		var cur *ExportMemory
		if m, ok := current[kp]; ok {
			cur = &m
		}
		if c, ok := conflictOf(kp, files[kp], cur); ok {
			plan.Conflicts = append(plan.Conflicts, c)
		}
	}
	return plan, saved, nil
}

// strategyAnswer answers a conflict by a strategy, or gives false when the
// strategy does not select one option. A strategy selects only among the
// heads, never a replaced store version, so the clock decides what is
// current and each machine selects from the same options.
//   - ours: the head that the store of this machine holds.
//   - theirs: the one other head; false when there are more.
//   - newest: the head with the newest time of its file. For one time the
//     smaller ID wins, so that each machine selects the same option.
func strategyAnswer(c mergeConflict, strategy string) (mergeAnswer, bool) {
	a := mergeAnswer{Keypath: c.Keypath, Guard: c.Guard}
	var heads []mergeOption
	for _, o := range c.Options {
		if !o.Replaced {
			heads = append(heads, o)
		}
	}
	switch strategy {
	case "ours":
		for _, o := range heads {
			if o.Store {
				a.Take = o.ID
				return a, true
			}
		}
	case "theirs":
		var others []mergeOption
		for _, o := range heads {
			if !o.Store {
				others = append(others, o)
			}
		}
		if len(others) == 1 {
			a.Take = others[0].ID
			return a, true
		}
	case "newest":
		best := heads[0]
		for _, o := range heads[1:] {
			if o.mem.CreatedAt > best.mem.CreatedAt || (o.mem.CreatedAt == best.mem.CreatedAt && o.ID < best.ID) {
				best = o
			}
		}
		a.Take = best.ID
		return a, true
	}
	return a, false
}

// resolution gives the version that an answer selects.
func (c mergeConflict) resolution(a mergeAnswer, now int64) (ExportMemory, error) {
	set := 0
	for _, b := range []bool{a.Take != "", a.Content != nil, a.Delete} {
		if b {
			set++
		}
	}
	if set != 1 {
		return ExportMemory{}, errors.New("an answer must set exactly one of take, content and delete")
	}
	switch {
	case a.Take != "":
		for _, o := range c.Options {
			if o.ID == a.Take {
				m := o.mem
				m.Version = 1
				return m, nil
			}
		}
		return ExportMemory{}, fmt.Errorf("no option %q", a.Take)
	case a.Delete:
		return ExportMemory{Keypath: c.Keypath, Version: 1, Tombstone: true, CreatedAt: now}, nil
	default:
		// The category and the topics come from the version of the store,
		// else from the first live option.
		meta := ExportMemory{}
		for _, o := range c.Options {
			if !o.mem.Tombstone && (o.Store || meta.Keypath == "") {
				meta = o.mem
			}
		}
		return ExportMemory{Keypath: c.Keypath, Content: *a.Content, Source: "memstate merge",
			Category: meta.Category, Topics: meta.Topics, Version: 1, CreatedAt: now}, nil
	}
}

// applyMerge applies answers. For each answer it reads the conflict again
// in the transaction that writes, and it applies the answer only when the
// guard is the same. A resolution writes the store, the base and then the
// file of this machine. When the file write fails, the base names a clock
// that no file holds, and the next save writes the file again.
func (d *memDir) applyMerge(s *Store, project string, answers []mergeAnswer) (*MergeResult, error) {
	files, err := d.read()
	if err != nil {
		return nil, err
	}
	res := &MergeResult{}
	type fileWrite struct {
		path string
		data []byte
	}
	var writes []fileWrite
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	now := time.Now().Unix()
	madeProject := false
	seen := map[string]bool{}
	for _, a := range answers {
		if seen[a.Keypath] {
			return nil, fmt.Errorf("two answers for the keypath %q", a.Keypath)
		}
		seen[a.Keypath] = true
		latest, err := getLatestExec(tx, project, a.Keypath)
		if err != nil {
			return nil, err
		}
		var cur *ExportMemory
		if latest != nil {
			m := memoryExport(latest)
			cur = &m
		}
		c, ok := conflictOf(a.Keypath, files[a.Keypath], cur)
		if !ok {
			res.Gone = append(res.Gone, a.Keypath)
			continue
		}
		if c.Guard != a.Guard {
			res.Stale = append(res.Stale, a.Keypath)
			continue
		}
		m, err := c.resolution(a, now)
		if err != nil {
			return nil, fmt.Errorf("keypath %s: %w", a.Keypath, err)
		}
		if !madeProject {
			if err := ensureProject(tx, project); err != nil {
				return nil, err
			}
			madeProject = true
		}
		var ms MergeStats
		// force: the user selected this version, also when it is older
		// than the version of the store.
		if err := mergeKeypath(tx, project, []ExportMemory{m}, &ms, true); err != nil {
			return nil, fmt.Errorf("keypath %s: %w", a.Keypath, err)
		}
		if len(ms.SkippedPurged) > 0 {
			res.Purged = append(res.Purged, a.Keypath)
			continue
		}
		if len(ms.Renamed) > 0 {
			return nil, fmt.Errorf("keypath %s: the name is not valid in a store; rename it with memstate first", a.Keypath)
		}
		if ms.Restored+ms.Updated+ms.Deleted > 0 {
			res.StoreChanged = true
		}
		clock := c.clock.bump(d.host)
		state := stateHash(&m)
		if err := setBase(tx, project, a.Keypath, memBase{clock: clock, state: state}); err != nil {
			return nil, err
		}
		path := d.pathOf(a.Keypath)
		data, err := d.fileData(path, m, clock)
		if err != nil {
			return nil, fmt.Errorf("keypath %s: %w", a.Keypath, err)
		}
		writes = append(writes, fileWrite{path: path, data: data})
		res.Resolved = append(res.Resolved, a.Keypath)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	committed = true
	for _, w := range writes {
		if err := writeFileAtomic(filepath.Join(d.root, filepath.FromSlash(w.path)), w.data); err != nil {
			return res, err
		}
	}
	return res, nil
}

// ---------- the verb ----------

func cliMerge(args []string) int {
	flags, o := newVerbFlags("merge")
	ours := flags.Bool("ours", false, "take the version of this store")
	theirs := flags.Bool("theirs", false, "take the version of the other machine, when there is one")
	newest := flags.Bool("newest", false, "take the version with the newest time")
	answersPath := flags.String("answers", "", "apply the answers of a JSON file (- for stdin)")
	pos, err := parseInterspersed(flags, args)
	strategies := 0
	strategy := ""
	for name, on := range map[string]bool{"ours": *ours, "theirs": *theirs, "newest": *newest} {
		if on {
			strategies++
			strategy = name
		}
	}
	modes := strategies
	if *answersPath != "" {
		modes++
	}
	if o.json {
		modes++
	}
	if err != nil || len(pos) != 0 || modes > 1 {
		return cliUsage("merge [--ours | --theirs | --newest | --json | --answers FILE] [--project ID]")
	}
	d, store, project, err := openMemDirCLI(*o)
	if err != nil {
		return cliFail("%v", err)
	}
	defer store.Close()

	if *answersPath != "" {
		var in io.Reader = cliIn
		if *answersPath != "-" {
			f, err := os.Open(*answersPath)
			if err != nil {
				return cliFail("%v", err)
			}
			defer f.Close()
			in = f
		}
		dec := json.NewDecoder(in)
		dec.DisallowUnknownFields()
		var file mergeAnswers
		if err := dec.Decode(&file); err != nil {
			return cliFail("merge: the answers are not valid: %v", err)
		}
		return finishMerge(d, store, project, file.Answers, nil)
	}

	plan, saved, err := d.planMerge(store, project)
	if saved != nil && saveNeedsReport(saved) {
		saved.NotInStore = nil
		w := cliOut
		if o.json {
			w = cliErr
		}
		printSaveStats(w, project, saved)
	}
	if err != nil {
		return cliFail("merge: %v", err)
	}
	if o.json {
		enc := json.NewEncoder(cliOut)
		enc.SetIndent("", "  ")
		if err := enc.Encode(plan); err != nil {
			return cliFail("%v", err)
		}
		return 0
	}
	if len(plan.Conflicts) == 0 {
		fmt.Fprintf(cliOut, "merge %s: no conflict\n", project)
		return 0
	}
	var answers []mergeAnswer
	var left []string
	switch {
	case strategy != "":
		for _, c := range plan.Conflicts {
			if a, ok := strategyAnswer(c, strategy); ok {
				answers = append(answers, a)
			} else {
				left = append(left, c.Keypath)
			}
		}
	case !promptTerminal():
		names := make([]string, len(plan.Conflicts))
		for i, c := range plan.Conflicts {
			names[i] = c.Keypath
		}
		return cliFail("merge: %d conflict(s) need an answer (%s); run in a terminal, or pass --ours, --theirs, --newest or --answers FILE",
			len(plan.Conflicts), strings.Join(names, ", "))
	default:
		p := newPalette(o.noColor)
		in := bufio.NewReader(cliIn)
		for i, c := range plan.Conflicts {
			a, answered, quit, err := askMergeConflict(p, in, i, len(plan.Conflicts), c)
			if err != nil {
				return cliFail("merge: %v", err)
			}
			if quit {
				fmt.Fprintln(cliOut, "aborted: nothing changed")
				return 1
			}
			if answered {
				answers = append(answers, a)
			} else {
				left = append(left, c.Keypath)
			}
		}
	}
	return finishMerge(d, store, project, answers, left)
}

// finishMerge applies the answers and reports. The exit code is 1 when an
// answer did not apply.
func finishMerge(d *memDir, store *Store, project string, answers []mergeAnswer, left []string) int {
	res, err := d.applyMerge(store, project, answers)
	if res != nil {
		fmt.Fprintf(cliOut, "merge %s: %d resolved\n", project, len(res.Resolved))
		printNames(cliOut, "resolved", res.Resolved)
		printNames(cliOut, "not applied, the conflict changed after the question (run memstate merge again)", res.Stale)
		printNames(cliOut, "not applied, not a conflict now", res.Gone)
		printNames(cliOut, "not applied, purged here", res.Purged)
		printNames(cliOut, "no answer, still a conflict", left)
		if res.StoreChanged {
			backfillAfterMerge(store)
		}
	}
	if err != nil {
		return cliFail("merge: %v", err)
	}
	if len(res.Stale)+len(res.Gone)+len(left) > 0 {
		return 1
	}
	return 0
}

func optionLabel(o mergeOption) string {
	var parts []string
	switch {
	case o.Replaced:
		parts = append(parts, "this store (a file of another host replaced it)")
	case o.Store:
		parts = append(parts, "this store")
	}
	if len(o.Hosts) > 0 {
		parts = append(parts, "files of "+strings.Join(o.Hosts, ", "))
	}
	return strings.Join(parts, " and ")
}

// askMergeConflict asks for one conflict. answered is false for a skip.
func askMergeConflict(p palette, in *bufio.Reader, i, n int, c mergeConflict) (a mergeAnswer, answered, quit bool, err error) {
	fmt.Fprintf(cliOut, "\nconflict %d/%d  %s\n", i+1, n, p.cyan(oneLine(c.Keypath)))
	for j, o := range c.Options {
		showMergeOption(p, j+1, o)
	}
	a = mergeAnswer{Keypath: c.Keypath, Guard: c.Guard}
	for {
		fmt.Fprintf(cliOut, "[1-%d] take  [e] edit  [s] skip  [q] quit: ", len(c.Options))
		line, rerr := in.ReadString('\n')
		if rerr != nil && line == "" {
			return a, false, true, nil
		}
		answer := strings.ToLower(strings.TrimSpace(line))
		switch answer {
		case "s":
			return a, false, false, nil
		case "q":
			return a, false, true, nil
		case "e":
			text, done, err := editMergeConflict(c)
			if err != nil {
				return a, false, false, err
			}
			if !done {
				fmt.Fprintln(cliOut, "conflict markers remain; edit again or choose")
				continue
			}
			if strings.TrimSpace(text) == "" {
				a.Delete = true
			} else {
				a.Content = &text
			}
			return a, true, false, nil
		}
		var k int
		if _, err := fmt.Sscanf(answer, "%d", &k); err == nil && k >= 1 && k <= len(c.Options) && fmt.Sprint(k) == answer {
			a.Take = c.Options[k-1].ID
			return a, true, false, nil
		}
	}
}

func showMergeOption(p palette, n int, o mergeOption) {
	head := fmt.Sprintf("--- [%d] %s  %s", n, optionLabel(o), time.Unix(o.mem.CreatedAt, 0).Format("2006-01-02 15:04"))
	if o.mem.Category != "" {
		head += "  [" + o.mem.Category + "]"
	}
	if len(o.mem.Topics) > 0 {
		head += "  topics: " + strings.Join(o.mem.Topics, ",")
	}
	fmt.Fprintln(cliOut, p.dim(oneLine(head)))
	if o.mem.Tombstone {
		fmt.Fprintln(cliOut, p.yellow("(deleted)"))
		return
	}
	fmt.Fprintln(cliOut, sanitizeTerm(o.mem.Content))
}

// editMergeConflict writes each option between markers and opens the
// editor. done is false while a marker line remains. An empty text
// deletes the keypath.
func editMergeConflict(c mergeConflict) (string, bool, error) {
	var b strings.Builder
	for j, o := range c.Options {
		marker := "======= "
		if j == 0 {
			marker = "<<<<<<< "
		}
		fmt.Fprintf(&b, "%s[%d] %s\n", marker, j+1, optionLabel(o))
		if !o.mem.Tombstone && o.mem.Content != "" {
			b.WriteString(strings.TrimRight(o.mem.Content, "\n") + "\n")
		}
	}
	b.WriteString(">>>>>>> end\n")
	text, err := editInEditor(b.String(), "memstate-merge-*.md")
	if err != nil {
		return "", false, err
	}
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "<<<<<<< ") || strings.HasPrefix(line, ">>>>>>> ") || strings.HasPrefix(line, "======= [") {
			return "", false, nil
		}
	}
	return text, true, nil
}
