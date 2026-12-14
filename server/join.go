package main

import (
	"bufio"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"
)

// memstate join SRC DST moves the memories of project SRC into project DST,
// deletes each keypath of SRC and then SRC (soft: its rows stay as
// history), so that one project remains. It is a human
// action on the SQLite file, like export and import: no HTTP route and no
// MCP tool. The rules are the decisions of the user of 2026-12-12:
//   - A keypath that only SRC holds moves with its full version chain.
//   - A keypath that both projects hold in one state does not change.
//   - A keypath that both projects hold in different states is a
//     conflict, and a deletion against a live fact is a conflict too. The
//     user selects the record of DST or of SRC, or edits the two texts as
//     in a git conflict. --newest takes the newer version with no
//     question.
//   - A keypath that SRC deleted and DST does not hold stays in the
//     history of SRC.
//   - SRC and DST must both exist. A reserved id ("_shared") is refused.
//   - The writes and the delete of SRC are one transaction. There is no
//     alias: a later write to SRC starts an empty project.

// joinPick is the record that a conflict keeps.
type joinPick int

const (
	pickDst  joinPick = iota // keep the version of DST
	pickSrc                  // take the version of SRC, also a deletion
	pickEdit                 // the text that the user wrote; empty deletes
)

// joinResolution is the answer to one conflict.
type joinResolution struct {
	Pick    joinPick
	Content string // pickEdit only
}

// joinConflict is one keypath that the two projects hold in different
// states. Dst and Src are the latest versions; one of them can be a
// deletion, not both.
type joinConflict struct {
	Keypath  string
	Dst, Src ExportMemory
}

// joinClasses sorts the keypaths of SRC by what a join does with them.
// Each list is in keypath order.
type joinClasses struct {
	New        []string // live in SRC, absent in DST: the chain moves
	Equal      []string // the same state in both: nothing to do
	SrcDeleted []string // deleted in SRC, absent in DST: stays in SRC
	Conflicts  []joinConflict
}

// classifyJoin compares the latest version of each keypath of DST with the
// version chains of SRC. It takes two sets of memories and no store, so
// that another merge (a memory directory against the store) can use it.
func classifyJoin(dst map[string]ExportMemory, src map[string][]ExportMemory) joinClasses {
	keys := make([]string, 0, len(src))
	for kp := range src {
		keys = append(keys, kp)
	}
	sort.Strings(keys)
	var c joinClasses
	for _, kp := range keys {
		chain := src[kp]
		s := chain[len(chain)-1]
		d, ok := dst[kp]
		switch {
		case !ok && s.Tombstone:
			c.SrcDeleted = append(c.SrcDeleted, kp)
		case !ok:
			c.New = append(c.New, kp)
		case sameMemoryState(d, s):
			c.Equal = append(c.Equal, kp)
		default:
			c.Conflicts = append(c.Conflicts, joinConflict{Keypath: kp, Dst: d, Src: s})
		}
	}
	return c
}

// newestResolution is the rule of --newest, the rule of an import: the
// version of SRC wins only when it is strictly newer, so a tie keeps DST.
func newestResolution(c joinConflict) joinResolution {
	if c.Src.CreatedAt > c.Dst.CreatedAt {
		return joinResolution{Pick: pickSrc}
	}
	return joinResolution{Pick: pickDst}
}

// joinMark identifies the state of one project: a write adds a row with a
// higher id, so the count and the highest id change.
type joinMark struct{ rows, maxID int64 }

func readJoinMark(exec dbExec, project string) (joinMark, error) {
	var m joinMark
	err := exec.QueryRow(
		"SELECT COUNT(*), COALESCE(MAX(id), 0) FROM memories WHERE project_id=?", project,
	).Scan(&m.rows, &m.maxID)
	return m, err
}

// joinPlan is what a join will do. Store.Join refuses a plan when a
// project changed after PlanJoin read it.
type joinPlan struct {
	Src, Dst string
	joinClasses
	chains           map[string][]ExportMemory // the chains of SRC
	srcMark, dstMark joinMark
}

var errJoinStale = errors.New("a project changed after the plan was made; run the join again")

// PlanJoin reads the two projects and classifies the keypaths of SRC. It
// does not write.
func (s *Store) PlanJoin(src, dst string) (*joinPlan, error) {
	switch {
	case src == dst:
		return nil, fmt.Errorf("%s and %s are the same project", src, dst)
	case isReservedProject(src) || isReservedProject(dst):
		return nil, errors.New("a reserved project (an id that starts with _) cannot be joined; move shared facts with memstate set --shared")
	}
	p := &joinPlan{Src: src, Dst: dst, chains: map[string][]ExportMemory{}}
	var err error
	// The marks come first: a write after them changes them, so Join sees
	// it even when the reads below already hold the write.
	if p.srcMark, err = readJoinMark(s.db, src); err != nil {
		return nil, err
	}
	if p.dstMark, err = readJoinMark(s.db, dst); err != nil {
		return nil, err
	}
	data, err := s.Export([]string{src, dst})
	if errors.Is(err, ErrProjectNotFound) {
		return nil, fmt.Errorf("%v: it does not exist or is deleted; join needs two live projects (memstate projects lists them)", err)
	}
	if err != nil {
		return nil, err
	}
	latest := map[string]ExportMemory{}
	for _, m := range data.Projects[1].Memories {
		latest[m.Keypath] = m // in version order, so the last one stays
	}
	for _, m := range data.Projects[0].Memories {
		p.chains[m.Keypath] = append(p.chains[m.Keypath], m)
	}
	p.joinClasses = classifyJoin(latest, p.chains)
	return p, nil
}

func isReservedProject(id string) bool { return strings.HasPrefix(id, "_") }

// JoinStats reports what Store.Join did, in keypaths.
type JoinStats struct {
	MergeStats     // of the writes into DST: Restored are the moved chains
	KeptDst    int // conflicts that kept the version of DST
	SrcCleared int // live keypaths of SRC that the join deleted
}

// Join applies a plan in one transaction: the new chains, the answer to
// each conflict, and the delete of SRC. res must answer each conflict.
func (s *Store) Join(p *joinPlan, res map[string]joinResolution) (*JoinStats, error) {
	for _, c := range p.Conflicts {
		if _, ok := res[c.Keypath]; !ok {
			return nil, fmt.Errorf("conflict %s has no answer", c.Keypath)
		}
	}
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
	for _, pm := range []struct {
		id   string
		mark joinMark
	}{{p.Src, p.srcMark}, {p.Dst, p.dstMark}} {
		m, err := readJoinMark(tx, pm.id)
		if err != nil {
			return nil, err
		}
		var deleted *int64
		if err := tx.QueryRow("SELECT deleted_at FROM projects WHERE id=?", pm.id).Scan(&deleted); err != nil || deleted != nil || m != pm.mark {
			return nil, errJoinStale
		}
	}
	st := &JoinStats{MergeStats: MergeStats{ProjectID: p.Dst}}
	for _, kp := range p.New {
		if err := mergeKeypath(tx, p.Dst, p.chains[kp], &st.MergeStats, false); err != nil {
			return nil, fmt.Errorf("keypath %s: %w", kp, err)
		}
	}
	// classifyJoin compares the keypaths as stored, but mergeKeypath gives
	// a keypath that the name rule refuses a converted name. Such a name
	// can be a keypath of DST, and then a chain that the plan called new
	// would change or skip a memory of DST with no question.
	if st.Updated+st.Deleted+st.SkippedOlder+st.Unchanged > 0 {
		return nil, fmt.Errorf("a keypath of %s takes a converted name that %s holds already (%v); rename it in %s first",
			p.Src, p.Dst, st.Renamed, p.Src)
	}
	now := time.Now().Unix()
	for _, c := range p.Conflicts {
		var take ExportMemory
		switch r := res[c.Keypath]; {
		case r.Pick == pickDst:
			st.KeptDst++
			continue
		case r.Pick == pickSrc:
			take = c.Src
		case strings.TrimSpace(r.Content) == "":
			take = ExportMemory{Keypath: c.Keypath, Version: 1, Tombstone: true, CreatedAt: now}
		default:
			meta := c.Dst
			if meta.Tombstone {
				meta = c.Src
			}
			take = ExportMemory{Keypath: c.Keypath, Content: r.Content, Source: "memstate join",
				Category: meta.Category, Topics: meta.Topics, Version: 1, CreatedAt: now}
		}
		// force: the user chose this version, also when it is older than
		// the version of DST. mergeKeypath then gives it a newer time.
		if err := mergeKeypath(tx, p.Dst, []ExportMemory{take}, &st.MergeStats, true); err != nil {
			return nil, fmt.Errorf("keypath %s: %w", c.Keypath, err)
		}
	}
	// A join leaves one project (user, 2026-12-12). Each live keypath of
	// SRC gets a deletion, so a later write to SRC, for example from a
	// session in a directory with that name, starts an empty project and
	// does not bring the joined memories back. The versions stay in the
	// history of SRC.
	srcKeys := make([]string, 0, len(p.chains))
	for kp := range p.chains {
		srcKeys = append(srcKeys, kp)
	}
	sort.Strings(srcKeys)
	for _, kp := range srcKeys {
		if chain := p.chains[kp]; chain[len(chain)-1].Tombstone {
			continue
		}
		if _, _, err := writeExecAt(tx, p.Src, kp, "", WriteMeta{Source: "memstate join"}, true, now); err != nil {
			return nil, fmt.Errorf("delete %s in %s: %w", kp, p.Src, err)
		}
		st.SrcCleared++
	}
	// The memory directory of SRC must not carry the deletions above to the
	// other machines: each machine runs the join itself (joinedInto).
	if _, err := tx.Exec("INSERT INTO joined(project_id, into_project, joined_at) VALUES(?, ?, ?) "+
		"ON CONFLICT(project_id) DO UPDATE SET into_project=excluded.into_project, joined_at=excluded.joined_at",
		p.Src, p.Dst, now); err != nil {
		return nil, err
	}
	r, err := tx.Exec("UPDATE projects SET deleted_at=? WHERE id=? AND deleted_at IS NULL", now, p.Src)
	if err != nil {
		return nil, err
	}
	if n, _ := r.RowsAffected(); n != 1 {
		return nil, errJoinStale
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	committed = true
	return st, nil
}

// ---------- the verb ----------

// conflictEditor opens path in the editor of the user. Tests replace it.
var conflictEditor = func(path string) error {
	cmd, editor := editorCommand(path)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("editor %q: %w", editor, err)
	}
	return nil
}

func cliJoin(args []string) int {
	fs := flag.NewFlagSet("join", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	newest := fs.Bool("newest", false, "answer each conflict with the newer version, with no question")
	yes := fs.Bool("yes", false, "skip the last confirmation")
	noColor := fs.Bool("no-color", false, "disable ANSI colors")
	db := fs.String("db", "", "SQLite file (default MEMSTATE_DB or ~/.memstate/memstate.db)")
	pos, err := parseInterspersed(fs, args)
	if err != nil || len(pos) != 2 {
		return cliUsage("join SRC DST [--newest] [--yes] [--db PATH]")
	}
	store, dbPath, err := openStoreCLI(*db)
	if err != nil {
		return cliFail("%v", err)
	}
	defer store.Close()
	plan, err := store.PlanJoin(pos[0], pos[1])
	if err != nil {
		return cliFail("join: %v", err)
	}
	p := newPalette(*noColor)
	printJoinPlan(p, plan)

	in := bufio.NewReader(cliIn)
	res := map[string]joinResolution{}
	switch {
	case len(plan.Conflicts) == 0:
	case *newest:
		for _, c := range plan.Conflicts {
			r := newestResolution(c)
			res[c.Keypath] = r
			side := "kept DST"
			if r.Pick == pickSrc {
				side = "took SRC"
			}
			fmt.Fprintf(cliOut, "  %s  %s (newest)\n", p.cyan(c.Keypath), side)
		}
	case !promptTerminal():
		names := make([]string, len(plan.Conflicts))
		for i, c := range plan.Conflicts {
			names[i] = c.Keypath
		}
		return cliFail("join: %d conflict(s) need an answer (%s); run in a terminal, or pass --newest",
			len(plan.Conflicts), strings.Join(names, ", "))
	default:
		for i, c := range plan.Conflicts {
			r, ok, err := askJoinConflict(p, in, plan, i, c)
			if err != nil {
				return cliFail("join: %v", err)
			}
			if !ok {
				fmt.Fprintln(cliOut, "aborted: nothing changed")
				return 1
			}
			res[c.Keypath] = r
		}
	}

	if !*yes {
		if !promptTerminal() {
			return cliFail("join: refusing to join without --yes (stdin is not a terminal)")
		}
		fmt.Fprintf(cliOut, "Join %s into %s and delete each keypath of %s and %s? [y/N] ", plan.Src, plan.Dst, plan.Src, plan.Src)
		answer, _ := in.ReadString('\n')
		if a := strings.ToLower(strings.TrimSpace(answer)); a != "y" && a != "yes" {
			fmt.Fprintln(cliOut, "aborted: nothing changed")
			return 1
		}
	}
	st, err := store.Join(plan, res)
	if err != nil {
		return cliFail("join: %v", err)
	}
	fmt.Fprintln(cliOut, p.green(fmt.Sprintf(
		"joined %s into %s: %d moved, %d updated, %d deleted, %d kept; %d keypath(s) of %s deleted, and %s is deleted",
		plan.Src, plan.Dst, st.Restored, st.Updated, st.Deleted, st.KeptDst+st.Unchanged, st.SrcCleared, plan.Src, plan.Src)))
	for _, r := range st.Renamed {
		fmt.Fprintf(cliOut, "  renamed %q to %q (unsafe characters in the keypath)\n", r.From, r.To)
	}
	for _, kp := range st.SkippedPurged {
		fmt.Fprintf(cliOut, "  did not restore %q (purged in %s)\n", kp, plan.Dst)
	}
	fmt.Fprintf(cliOut, "in %s\n", dbPath)
	backfillAfterMerge(store)
	return 0
}

func printJoinPlan(p palette, plan *joinPlan) {
	fmt.Fprintf(cliOut, "join %s into %s\n", p.bold(plan.Src), p.bold(plan.Dst))
	list := func(title string, kps []string) {
		if len(kps) == 0 {
			return
		}
		fmt.Fprintf(cliOut, "%s (%d):\n", title, len(kps))
		for _, kp := range kps {
			fmt.Fprintf(cliOut, "  %s\n", p.cyan(oneLine(kp)))
		}
	}
	list("move to "+plan.Dst, plan.New)
	list("the same in both, no change", plan.Equal)
	list("deleted in "+plan.Src+", the history stays there", plan.SrcDeleted)
	if n := len(plan.Conflicts); n > 0 {
		fmt.Fprintf(cliOut, "conflicts (%d)\n", n)
	}
}

// askJoinConflict shows one conflict and reads the answer. ok is false
// when the user quits or the input ends.
func askJoinConflict(p palette, in *bufio.Reader, plan *joinPlan, i int, c joinConflict) (joinResolution, bool, error) {
	fmt.Fprintf(cliOut, "\nconflict %d/%d  %s\n", i+1, len(plan.Conflicts), p.cyan(oneLine(c.Keypath)))
	showJoinSide(p, "DST "+plan.Dst, c.Dst)
	showJoinSide(p, "SRC "+plan.Src, c.Src)
	for {
		fmt.Fprint(cliOut, "[d] keep DST  [s] take SRC  [e] edit  [q] quit: ")
		answer, err := in.ReadString('\n')
		if err != nil && answer == "" {
			return joinResolution{}, false, nil
		}
		switch strings.ToLower(strings.TrimSpace(answer)) {
		case "d":
			return joinResolution{Pick: pickDst}, true, nil
		case "s":
			return joinResolution{Pick: pickSrc}, true, nil
		case "q":
			return joinResolution{}, false, nil
		case "e":
			text, done, err := editJoinConflict(plan, c)
			if err != nil {
				return joinResolution{}, false, err
			}
			if done {
				return joinResolution{Pick: pickEdit, Content: text}, true, nil
			}
			fmt.Fprintln(cliOut, "conflict markers remain; edit again or choose")
		}
	}
}

func showJoinSide(p palette, title string, m ExportMemory) {
	head := fmt.Sprintf("--- %s  v%d  %s", title, m.Version, time.Unix(m.CreatedAt, 0).Format("2006-01-02 15:04"))
	if m.Category != "" {
		head += "  [" + m.Category + "]"
	}
	if len(m.Topics) > 0 {
		head += "  topics: " + strings.Join(m.Topics, ",")
	}
	fmt.Fprintln(cliOut, p.dim(oneLine(head)))
	if m.Tombstone {
		fmt.Fprintln(cliOut, p.yellow("(deleted)"))
		return
	}
	fmt.Fprintln(cliOut, sanitizeTerm(m.Content))
}

// editJoinConflict writes the two versions with the conflict markers of
// git and opens the editor. done is false while a marker line remains. An
// empty text deletes the keypath.
func editJoinConflict(plan *joinPlan, c joinConflict) (string, bool, error) {
	side := func(m ExportMemory) string {
		if m.Tombstone || m.Content == "" {
			return ""
		}
		return strings.TrimRight(m.Content, "\n") + "\n"
	}
	body := "<<<<<<< DST " + plan.Dst + "\n" + side(c.Dst) + "=======\n" + side(c.Src) + ">>>>>>> SRC " + plan.Src + "\n"
	text, err := editInEditor(body, "memstate-join-*.md")
	if err != nil {
		return "", false, err
	}
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "<<<<<<< ") || strings.HasPrefix(line, ">>>>>>> ") {
			return "", false, nil
		}
	}
	return text, true, nil
}

// editInEditor writes body to a temporary file, opens it in the editor of
// the user and gives the text without its last line ends.
func editInEditor(body, pattern string) (string, error) {
	tmp, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", err
	}
	path := tmp.Name()
	defer os.Remove(path)
	_, err = tmp.WriteString(body)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	fmt.Fprintln(cliOut, "Leave the file empty to delete the keypath.")
	if err := conflictEditor(path); err != nil {
		return "", err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(b), "\n"), nil
}

// ProjectAlias gives the project that a request for project goes to. While a
// project that "memstate join" moved is deleted, its id names the project it
// was joined into, and the rule follows later joins (user decision
// 2026-12-13: one project had ids from several directories, and a session in
// an old directory brought the old id back). A project that an import
// revived is live and is its own project again. A cycle, in which each
// project is deleted, gives project itself.
func (s *Store) ProjectAlias(project string) (string, error) {
	cur := project
	seen := map[string]bool{}
	for !seen[cur] {
		seen[cur] = true
		var into string
		var live bool
		err := s.db.QueryRow("SELECT j.into_project, p.id IS NOT NULL AND p.deleted_at IS NULL "+
			"FROM joined j LEFT JOIN projects p ON p.id = j.project_id WHERE j.project_id = ?", cur).Scan(&into, &live)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && live) {
			return cur, nil
		}
		if err != nil {
			return "", err
		}
		cur = into
	}
	return project, nil
}

// JoinedAliases lists each joined project that ProjectAlias maps to another
// project, with JoinedInto set. GET /projects adds them to the live
// projects, so a client that checks whether a project exists before a write
// sends the write, and the daemon puts it into the project of the join.
func (s *Store) JoinedAliases() ([]*Project, error) {
	rows, err := s.db.Query("SELECT j.project_id, COALESCE(p.created_at, 0) FROM joined j " +
		"LEFT JOIN projects p ON p.id = j.project_id " +
		"WHERE p.id IS NULL OR p.deleted_at IS NOT NULL ORDER BY j.project_id")
	if err != nil {
		return nil, err
	}
	var ps []*Project
	for rows.Next() {
		p := &Project{}
		if err := rows.Scan(&p.ID, &p.CreatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		ps = append(ps, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := ps[:0]
	for _, p := range ps {
		into, err := s.ProjectAlias(p.ID)
		if err != nil {
			return nil, err
		}
		if into != p.ID {
			p.JoinedInto = into
			out = append(out, p)
		}
	}
	return out, nil
}

// joinedInto gives the project that "memstate join" moved project into on
// this machine, and false for a project that was not joined.
func joinedInto(q dbExec, project string) (string, bool, error) {
	var into string
	err := q.QueryRow("SELECT into_project FROM joined WHERE project_id=?", project).Scan(&into)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return into, true, nil
}

// checkNotJoined refuses the memory directory of a project that was joined
// into another on this machine. The store holds a deletion of each moved
// keypath, and a later write revives the project with those deletions, so
// a save would write a deletion file for each moved memory. Each other
// machine would then delete the memories, also when it does not have the
// copies in the other project yet.
func checkNotJoined(s *Store, project string) error {
	into, joined, err := joinedInto(s.db, project)
	if err != nil || !joined {
		return err
	}
	return fmt.Errorf("the project %s was joined into %s on this machine (memstate join), so memstate does not sync a memory directory for %s: "+
		"a save would send the deletions of the join to the other machines. "+
		"If this clone holds the memories of %s, run \"memstate init --hooks --project %s\" here, and give --project %s to save, load and merge. "+
		"Else remove %s/ and the memstate hooks of this clone. "+
		"Each other machine that holds %s runs \"memstate join %s %s\" itself",
		project, into, project, into, into, into, memDirName, project, project, into)
}
