package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// fatalT is the part of *testing.T and *rapid.T that the helpers use.
type fatalT interface {
	Helper()
	Fatal(args ...any)
}

// writeOps fills two projects of a test store. Each op writes or deletes
// one keypath, so the projects hold version chains, tombstones and
// keypaths that both projects hold.
func writeOps(t fatalT, s *Store, project string, ops [][2]string) {
	t.Helper()
	for _, op := range ops {
		kp, content := op[0], op[1]
		if content == "" {
			cur, err := s.GetLatest(project, kp)
			if err != nil {
				t.Fatal(err)
			}
			if cur == nil || cur.Tombstone {
				continue
			}
			if _, _, err := s.Delete(project, kp); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if _, _, err := s.Write(project, kp, content, WriteMeta{Source: "test"}, false); err != nil {
			t.Fatal(err)
		}
	}
}

// chainsOf gives each version of each keypath of a project, in order.
func chainsOf(t fatalT, s *Store, project string) map[string][]ExportMemory {
	t.Helper()
	out := map[string][]ExportMemory{}
	all, err := s.queryMemories(`SELECT `+memoryCols+` FROM memories m WHERE m.project_id=? ORDER BY m.keypath, m.version`, project)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range all {
		out[m.Keypath] = append(out[m.Keypath], ExportMemory{
			Keypath: m.Keypath, Content: m.Content, Category: m.Category, Topics: m.Topics,
			Version: m.Version, Tombstone: m.Tombstone, CreatedAt: m.CreatedAt,
		})
	}
	return out
}

func lastOf(chain []ExportMemory) ExportMemory { return chain[len(chain)-1] }

// TestJoinProperty holds the rules of a join for any two projects and any
// choice per conflict: a keypath that only SRC holds arrives with its full
// history, a keypath that only DST holds does not change, each conflict
// ends in the state that was chosen, a deletion in SRC does not cross to a
// DST that lacks the keypath, and SRC is deleted with its rows intact.
func TestJoinProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		s := newTestStore(t)
		kpGen := rapid.SampledFrom([]string{"notes.a", "notes.b", "decisions.c", "todo.d", "gotchas.e"})
		opGen := rapid.SliceOfN(rapid.Custom(func(rt *rapid.T) [2]string {
			return [2]string{kpGen.Draw(rt, "kp"), rapid.SampledFrom([]string{"", "x", "y", "z"}).Draw(rt, "content")}
		}), 1, 12)
		writeOps(rt, s, "dst", append([][2]string{{"keep.me", "dst"}}, opGen.Draw(rt, "dst")...))
		writeOps(rt, s, "src", append([][2]string{{"move.me", "src"}}, opGen.Draw(rt, "src")...))
		dstBefore, srcBefore := chainsOf(rt, s, "dst"), chainsOf(rt, s, "src")

		plan, err := s.PlanJoin("src", "dst")
		if err != nil {
			rt.Fatal(err)
		}
		res := map[string]joinResolution{}
		for _, c := range plan.Conflicts {
			switch rapid.IntRange(0, 3).Draw(rt, "pick") {
			case 0:
				res[c.Keypath] = joinResolution{Pick: pickDst}
			case 1:
				res[c.Keypath] = joinResolution{Pick: pickSrc}
			case 2:
				res[c.Keypath] = joinResolution{Pick: pickEdit, Content: "edited " + c.Keypath}
			default:
				res[c.Keypath] = joinResolution{Pick: pickEdit} // empty: delete
			}
		}
		if _, err := s.Join(plan, res); err != nil {
			rt.Fatal(err)
		}
		dstAfter, srcAfter := chainsOf(rt, s, "dst"), chainsOf(rt, s, "src")

		for kp, chain := range srcBefore {
			d, inDst := dstBefore[kp]
			got := dstAfter[kp]
			switch {
			case !inDst && lastOf(chain).Tombstone:
				if got != nil {
					rt.Fatalf("%s: a deletion in SRC crossed to DST: %+v", kp, got)
				}
			case !inDst:
				if len(got) != len(chain) || !sameMemoryState(lastOf(got), lastOf(chain)) {
					rt.Fatalf("%s: SRC chain %+v arrived as %+v", kp, chain, got)
				}
			case sameMemoryState(lastOf(d), lastOf(chain)):
				if len(got) != len(d) {
					rt.Fatalf("%s: equal state but DST changed: %+v", kp, got)
				}
			default:
				r, ok := res[kp]
				if !ok {
					rt.Fatalf("%s: conflict missing from the plan", kp)
				}
				want := lastOf(d)
				switch {
				case r.Pick == pickSrc:
					want = lastOf(chain)
				case r.Pick == pickEdit && r.Content == "":
					want = ExportMemory{Tombstone: true}
				case r.Pick == pickEdit:
					want = ExportMemory{Content: r.Content, Category: lastOf(d).Category, Topics: lastOf(d).Topics}
					if lastOf(d).Tombstone {
						want.Category, want.Topics = lastOf(chain).Category, lastOf(chain).Topics
					}
				}
				if !sameMemoryState(lastOf(got), want) {
					rt.Fatalf("%s: pick %+v gave %+v, want %+v", kp, r, lastOf(got), want)
				}
				if r.Pick == pickDst && len(got) != len(d) {
					rt.Fatalf("%s: keep DST wrote a version", kp)
				}
			}
		}
		for kp, chain := range dstBefore {
			if _, inSrc := srcBefore[kp]; !inSrc && len(dstAfter[kp]) != len(chain) {
				rt.Fatalf("%s: a keypath of DST only changed", kp)
			}
		}
		for kp, chain := range srcBefore {
			after := srcAfter[kp]
			grew := 1
			if lastOf(chain).Tombstone {
				grew = 0
			}
			if len(after) != len(chain)+grew || !lastOf(after).Tombstone {
				rt.Fatalf("%s: SRC chain %+v became %+v, want one deletion more", kp, chain, after)
			}
		}
		if del, err := s.ProjectDeleted("src"); err != nil || !del {
			rt.Fatalf("SRC not deleted: %v %v", del, err)
		}
		if _, err := s.PlanJoin("src", "dst"); err == nil {
			rt.Fatal("a second join of a deleted SRC must be refused")
		}
	})
}

// The user decided on 2026-12-12 that a join leaves one project. A later
// write to SRC, for example from a session in a directory with that name,
// must start an empty project and not bring the joined memories back.
func TestJoinedSourceStaysEmptyAfterAWrite(t *testing.T) {
	s := newTestStore(t)
	writeOps(t, s, "dst", [][2]string{{"notes.x", "dst"}})
	writeOps(t, s, "src", [][2]string{{"notes.y", "src"}, {"notes.z", "src"}})
	plan, err := s.PlanJoin("src", "dst")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Join(plan, nil); err != nil {
		t.Fatal(err)
	}
	writeOps(t, s, "src", [][2]string{{"notes.later", "new"}})
	live, err := s.List("src", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(live) != 1 || live[0].Keypath != "notes.later" {
		names := []string{}
		for _, m := range live {
			names = append(names, m.Keypath)
		}
		t.Fatalf("SRC after a write holds %v, want only notes.later", names)
	}
}

func TestJoinRefuses(t *testing.T) {
	s := newTestStore(t)
	writeOps(t, s, "a", [][2]string{{"notes.x", "1"}})
	writeOps(t, s, "b", [][2]string{{"notes.x", "2"}})
	writeOps(t, s, "gone", [][2]string{{"notes.x", "3"}})
	if err := s.DeleteProject("gone"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ src, dst, want string }{
		{"a", "a", "same project"},
		{"_shared", "a", "reserved"},
		{"a", "_shared", "reserved"},
		{"a", "typo", "does not exist"},
		{"a", "gone", "does not exist"},
		{"typo", "a", "does not exist"},
	} {
		if _, err := s.PlanJoin(c.src, c.dst); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("join %s %s: %v, want %q", c.src, c.dst, err, c.want)
		}
	}
	ps, err := s.ListProjects()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ps {
		if p.ID == "typo" {
			t.Fatal("a refused join made the project typo")
		}
	}
}

// A write between the plan and the join stops the join, and the join then
// changes nothing.
func TestJoinRefusesAChangedStore(t *testing.T) {
	s := newTestStore(t)
	writeOps(t, s, "dst", [][2]string{{"notes.x", "1"}})
	writeOps(t, s, "src", [][2]string{{"notes.x", "2"}, {"notes.y", "3"}})
	plan, err := s.PlanJoin("src", "dst")
	if err != nil {
		t.Fatal(err)
	}
	writeOps(t, s, "dst", [][2]string{{"notes.z", "late"}})
	before := chainsOf(t, s, "dst")
	_, err = s.Join(plan, map[string]joinResolution{"notes.x": {Pick: pickSrc}})
	if !errors.Is(err, errJoinStale) {
		t.Fatalf("join after a write: %v, want errJoinStale", err)
	}
	if after := chainsOf(t, s, "dst"); len(after) != len(before) {
		t.Fatalf("DST changed: %v", after)
	}
	if del, _ := s.ProjectDeleted("src"); del {
		t.Fatal("SRC deleted by a refused join")
	}
}

// A keypath of SRC that the name rule converts must not land on a memory of
// DST with no question. Older clients stored such names.
func TestJoinRefusesAConvertedNameThatDstHolds(t *testing.T) {
	s := newTestStore(t)
	writeOps(t, s, "dst", [][2]string{{"notes.a_b", "dst"}})
	writeOps(t, s, "src", [][2]string{{"notes.x", "src"}})
	if _, err := s.db.Exec("INSERT INTO memories(project_id, keypath, content, version, tombstone, created_at) VALUES('src', 'notes.a b', 'old name', 1, 0, ?)", 1<<40); err != nil {
		t.Fatal(err)
	}
	plan, err := s.PlanJoin("src", "dst")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(plan.New, "notes.a b") {
		t.Fatalf("the plan calls the old name new: %+v", plan.joinClasses)
	}
	if _, err := s.Join(plan, nil); err == nil || !strings.Contains(err.Error(), "converted name") {
		t.Fatalf("join: %v, want the converted-name refusal", err)
	}
	if m, _ := s.GetLatest("dst", "notes.a_b"); m == nil || m.Content != "dst" || m.Version != 1 {
		t.Fatalf("DST changed: %+v", m)
	}
	if del, _ := s.ProjectDeleted("src"); del {
		t.Fatal("SRC deleted by a refused join")
	}
}

// useJoinStore gives the verbs a temporary store with two projects and a
// conflict on notes.x, and replaces the terminal and the editor.
func useJoinStore(t *testing.T, terminal bool, answers string, edits ...string) string {
	t.Helper()
	db := filepath.Join(t.TempDir(), "join.db")
	s, err := OpenStore(db)
	if err != nil {
		t.Fatal(err)
	}
	writeOps(t, s, "dst", [][2]string{{"notes.x", "dst text"}, {"notes.only_dst", "d"}})
	writeOps(t, s, "src", [][2]string{{"notes.x", "src text"}, {"notes.only_src", "s"}})
	s.Close()
	prevTerm, prevIn, prevEd, prevFill := promptTerminal, cliIn, conflictEditor, backfillAfterMerge
	t.Cleanup(func() { promptTerminal, cliIn, conflictEditor, backfillAfterMerge = prevTerm, prevIn, prevEd, prevFill })
	promptTerminal = func() bool { return terminal }
	cliIn = strings.NewReader(answers)
	backfillAfterMerge = func(*Store) {}
	conflictEditor = func(path string) error {
		if len(edits) == 0 {
			return fmt.Errorf("editor opened with no edit left")
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !strings.Contains(string(b), "<<<<<<< DST dst") || !strings.Contains(string(b), ">>>>>>> SRC src") {
			return fmt.Errorf("no conflict markers in %q", b)
		}
		next := edits[0]
		edits = edits[1:]
		return os.WriteFile(path, []byte(next), 0o600)
	}
	return db
}

func joinedState(t *testing.T, db string) (string, bool) {
	t.Helper()
	s, err := OpenStore(db)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	m, err := s.GetLatest("dst", "notes.x")
	if err != nil {
		t.Fatal(err)
	}
	del, err := s.ProjectDeleted("src")
	if err != nil {
		t.Fatal(err)
	}
	if m.Tombstone {
		return "<deleted>", del
	}
	return m.Content, del
}

func TestJoinCLIChoices(t *testing.T) {
	for _, c := range []struct {
		name, answers string
		edits         []string
		want          string
		joined        bool
	}{
		{"keep dst", "d\ny\n", nil, "dst text", true},
		{"take src", "s\ny\n", nil, "src text", true},
		{"edit", "e\ny\n", []string{"both texts\n"}, "both texts", true},
		{"edit to empty deletes", "e\ny\n", []string{"\n"}, "<deleted>", true},
		{"markers left: ask again", "e\ne\ny\n", []string{"<<<<<<< DST dst\nx\n", "fixed"}, "fixed", true},
		{"unknown answer: ask again", "?\ns\ny\n", nil, "src text", true},
		{"quit", "q\n", nil, "dst text", false},
		{"no at the end", "s\nn\n", nil, "dst text", false},
		{"end of input", "s\n", nil, "dst text", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			db := useJoinStore(t, true, c.answers, c.edits...)
			code, out := runCLI(t, "join", "src", "dst", "--db", db, "--no-color")
			if (code == 0) != c.joined {
				t.Fatalf("exit %d\n%s", code, out)
			}
			got, deleted := joinedState(t, db)
			if got != c.want || deleted != c.joined {
				t.Fatalf("notes.x %q, src deleted %v; want %q, %v\n%s", got, deleted, c.want, c.joined, out)
			}
			if c.joined && !strings.Contains(out, "notes.only_src") {
				t.Fatalf("the plan does not name the keypath that moves:\n%s", out)
			}
		})
	}
}

func TestJoinCLIWithoutTerminal(t *testing.T) {
	db := useJoinStore(t, false, "")
	code, _, errText := runCLIErr(t, "join", "src", "dst", "--db", db)
	if code != 1 || !strings.Contains(errText, "--newest") || !strings.Contains(errText, "notes.x") {
		t.Fatalf("a conflict without a terminal: exit %d, %q", code, errText)
	}
	if got, deleted := joinedState(t, db); got != "dst text" || deleted {
		t.Fatalf("refused join changed the store: %q %v", got, deleted)
	}
	code, _, errText = runCLIErr(t, "join", "src", "dst", "--db", db, "--newest")
	if code != 1 || !strings.Contains(errText, "--yes") {
		t.Fatalf("--newest without --yes and without a terminal: exit %d, %q", code, errText)
	}
	// One second holds both writes of the fixture; make the text of SRC
	// newer, so --newest has a winner.
	s, err := OpenStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE memories SET created_at=created_at+100 WHERE project_id='src' AND keypath='notes.x'"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	code, out := runCLI(t, "join", "src", "dst", "--db", db, "--newest", "--yes")
	if code != 0 {
		t.Fatalf("--newest --yes: exit %d\n%s", code, out)
	}
	if got, deleted := joinedState(t, db); got != "src text" || !deleted {
		t.Fatalf("--newest: %q %v\n%s", got, deleted, out)
	}
}

func TestJoinNewestResolution(t *testing.T) {
	old := ExportMemory{Content: "old", CreatedAt: 10}
	new := ExportMemory{Content: "new", CreatedAt: 20}
	for _, c := range []struct {
		dst, src ExportMemory
		want     joinPick
	}{{old, new, pickSrc}, {new, old, pickDst}, {old, old, pickDst}} {
		if got := newestResolution(joinConflict{Dst: c.dst, Src: c.src}); got.Pick != c.want {
			t.Errorf("dst %d src %d: pick %v, want %v", c.dst.CreatedAt, c.src.CreatedAt, got.Pick, c.want)
		}
	}
}

func TestClassifyJoin(t *testing.T) {
	live := func(c string, at int64) ExportMemory { return ExportMemory{Content: c, CreatedAt: at} }
	dead := func(at int64) ExportMemory { return ExportMemory{Tombstone: true, CreatedAt: at} }
	dst := map[string]ExportMemory{"same": live("a", 1), "diff": live("a", 1), "dead_dst": dead(1), "live_dst": live("a", 1), "both_dead": dead(1)}
	src := map[string][]ExportMemory{
		"same": {live("a", 2)}, "diff": {live("b", 2)}, "dead_dst": {live("a", 2)},
		"live_dst": {live("a", 1), dead(2)}, "both_dead": {dead(2)},
		"new": {live("n", 1)}, "src_dead": {live("n", 1), dead(2)},
	}
	c := classifyJoin(dst, src)
	var conflicts []string
	for _, k := range c.Conflicts {
		conflicts = append(conflicts, k.Keypath)
	}
	if !slices.Equal(c.New, []string{"new"}) || !slices.Equal(c.Equal, []string{"both_dead", "same"}) ||
		!slices.Equal(c.SrcDeleted, []string{"src_dead"}) || !slices.Equal(conflicts, []string{"dead_dst", "diff", "live_dst"}) {
		t.Fatalf("classify: %+v conflicts %v", c, conflicts)
	}
}
