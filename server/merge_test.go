package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// conflictWorld gives two machines with a conflict at todo.k: alpha holds
// "from alpha" (time 200), beta "from beta" (time 300). Each has pulled
// the file of the other.
func conflictWorld(t *testing.T) *syncWorld {
	t.Helper()
	w := newSyncWorld(t, t.TempDir(), []string{"alpha", "beta"})
	t.Cleanup(w.close)
	writeAt(t, w.stores[0], "p", "todo.k", "start", WriteMeta{}, false, 100)
	w.save(0)
	w.push(0)
	w.pull(1)
	w.load(1)
	writeAt(t, w.stores[0], "p", "todo.k", "from alpha", WriteMeta{}, false, 200)
	writeAt(t, w.stores[1], "p", "todo.k", "from beta", WriteMeta{}, false, 300)
	for m := range 2 {
		w.save(m)
		w.push(m)
	}
	for m := range 2 {
		w.pull(m)
		if st := w.load(m); !slices.Equal(st.Conflicts, []string{"todo.k"}) {
			t.Fatalf("%s: conflicts %v", w.hosts[m], st.Conflicts)
		}
	}
	return w
}

// plan gives the conflicts of one machine and checks that the machine
// changed no file of another host.
func (w *syncWorld) plan(machine int) *mergePlan {
	before := w.foreign(machine)
	plan, _, err := w.dirs[machine].planMerge(w.stores[machine], "p")
	if err != nil {
		w.t.Fatalf("plan: %v", err)
	}
	if !mapsEqual(before, w.foreign(machine)) {
		w.t.Fatalf("%s changed a file of another host", w.hosts[machine])
	}
	return plan
}

func (w *syncWorld) apply(machine int, answers []mergeAnswer) *MergeResult {
	before := w.foreign(machine)
	res, err := w.dirs[machine].applyMerge(w.stores[machine], "p", answers)
	if err != nil {
		w.t.Fatalf("apply: %v", err)
	}
	if !mapsEqual(before, w.foreign(machine)) {
		w.t.Fatalf("%s changed a file of another host", w.hosts[machine])
	}
	return res
}

// resolve answers each conflict of one machine by a strategy.
func (w *syncWorld) resolve(machine int, strategy string) *MergeResult {
	var answers []mergeAnswer
	for _, c := range w.plan(machine).Conflicts {
		if a, ok := strategyAnswer(c, strategy); ok {
			answers = append(answers, a)
		}
	}
	return w.apply(machine, answers)
}

// liveContent reads the content of a keypath from a store file, or
// "<none>".
func liveContent(t *testing.T, db, project, keypath string) string {
	t.Helper()
	s, err := OpenStore(db)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	m, err := s.GetLatest(project, keypath)
	if err != nil {
		t.Fatal(err)
	}
	if m == nil || m.Tombstone {
		return "<none>"
	}
	return m.Content
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

// exchange makes each machine pull, load and push, two times, and gives
// the conflicts of the last load of each machine.
func (w *syncWorld) exchange() [][]string {
	out := make([][]string, len(w.hosts))
	for range 2 {
		for m := range w.hosts {
			w.pull(m)
			out[m] = w.load(m).Conflicts
			w.push(m)
		}
	}
	return out
}

func TestMergeOursReachesTheOtherMachine(t *testing.T) { bothModes(t, mergeOursReachesTheOtherMachine) }

func mergeOursReachesTheOtherMachine(t *testing.T) {
	w := conflictWorld(t)
	plan := w.plan(0)
	if len(plan.Conflicts) != 1 || len(plan.Conflicts[0].Options) != 2 {
		t.Fatalf("plan: %+v", plan)
	}
	c := plan.Conflicts[0]
	if !c.Options[0].Store || c.Options[0].Content != "from alpha" || !slices.Equal(c.Options[1].Hosts, []string{"beta"}) {
		t.Fatalf("options: %+v", c.Options)
	}
	if res := w.resolve(0, "ours"); !slices.Equal(res.Resolved, []string{"todo.k"}) {
		t.Fatalf("resolve: %+v", res)
	}
	w.push(0)
	for m, conflicts := range w.exchange() {
		if len(conflicts) != 0 {
			t.Fatalf("%s: conflicts %v after the resolution", w.hosts[m], conflicts)
		}
		if got := contentOf(t, w.stores[m], "todo.k"); got != "from alpha" {
			t.Fatalf("%s: %q", w.hosts[m], got)
		}
	}
	// beta removed its superseded file.
	if files := w.hostFiles(1, "beta"); len(files) != 0 {
		t.Fatalf("files of beta: %v", files)
	}
}

// Two machines that resolve one conflict to one state agree, with no new
// conflict. Two that resolve it to two states give a new conflict: memstate
// does not select between two answers of people.
func TestMergeOnTwoMachines(t *testing.T) { bothModes(t, mergeOnTwoMachines) }

func mergeOnTwoMachines(t *testing.T) {
	same := conflictWorld(t)
	same.resolve(0, "ours")
	same.resolve(1, "theirs")
	for m, conflicts := range same.exchange() {
		if len(conflicts) != 0 || contentOf(t, same.stores[m], "todo.k") != "from alpha" {
			t.Fatalf("same answer, %s: conflicts %v, %q", same.hosts[m], conflicts, contentOf(t, same.stores[m], "todo.k"))
		}
	}
	other := conflictWorld(t)
	other.resolve(0, "ours")
	other.resolve(1, "ours")
	for m, conflicts := range other.exchange() {
		if !slices.Equal(conflicts, []string{"todo.k"}) {
			t.Fatalf("two answers, %s: conflicts %v", other.hosts[m], conflicts)
		}
		if got, want := contentOf(t, other.stores[m], "todo.k"), []string{"from alpha", "from beta"}[m]; got != want {
			t.Fatalf("two answers, %s keeps %q", other.hosts[m], got)
		}
	}
}

// "newest" selects the same option on each machine, also for one time.
func TestMergeNewestIsTheSameOnEachMachine(t *testing.T) {
	bothModes(t, mergeNewestIsTheSameOnEachMachine)
}

func mergeNewestIsTheSameOnEachMachine(t *testing.T) {
	w := conflictWorld(t)
	w.resolve(0, "newest")
	w.resolve(1, "newest")
	for m, conflicts := range w.exchange() {
		if len(conflicts) != 0 || contentOf(t, w.stores[m], "todo.k") != "from beta" {
			t.Fatalf("%s: conflicts %v, %q", w.hosts[m], conflicts, contentOf(t, w.stores[m], "todo.k"))
		}
	}
	tie := newSyncWorld(t, t.TempDir(), []string{"alpha", "beta"})
	defer tie.close()
	writeAt(t, tie.stores[0], "p", "todo.k", "a", WriteMeta{}, false, 500)
	writeAt(t, tie.stores[1], "p", "todo.k", "b", WriteMeta{}, false, 500)
	for m := range 2 {
		tie.save(m)
		tie.push(m)
	}
	for m := range 2 {
		tie.pull(m)
		tie.resolve(m, "newest")
	}
	for m, conflicts := range tie.exchange() {
		if len(conflicts) != 0 {
			t.Fatalf("one time, %s: conflicts %v", tie.hosts[m], conflicts)
		}
	}
	if a, b := contentOf(t, tie.stores[0], "todo.k"), contentOf(t, tie.stores[1], "todo.k"); a != b {
		t.Fatalf("one time: %q and %q", a, b)
	}
}

// Three machines give three versions. "theirs" does not select one of two
// other versions; an answer by option does, on each machine.
func TestMergeThreeVersions(t *testing.T) { bothModes(t, mergeThreeVersions) }

func mergeThreeVersions(t *testing.T) {
	w := newSyncWorld(t, t.TempDir(), []string{"alpha", "beta", "gamma"})
	defer w.close()
	for m, text := range []string{"a", "b", "c"} {
		writeAt(t, w.stores[m], "p", "todo.k", text, WriteMeta{}, false, int64(100+m))
		w.save(m)
		w.push(m)
	}
	w.pull(0)
	plan := w.plan(0)
	if len(plan.Conflicts) != 1 || len(plan.Conflicts[0].Options) != 3 {
		t.Fatalf("plan: %+v", plan)
	}
	if _, ok := strategyAnswer(plan.Conflicts[0], "theirs"); ok {
		t.Fatal("theirs selected one of two other versions")
	}
	c := plan.Conflicts[0]
	var gamma string
	for _, o := range c.Options {
		if slices.Equal(o.Hosts, []string{"gamma"}) {
			gamma = o.ID
		}
	}
	res := w.apply(0, []mergeAnswer{{Keypath: "todo.k", Guard: c.Guard, Take: gamma}})
	if !slices.Equal(res.Resolved, []string{"todo.k"}) {
		t.Fatalf("apply: %+v", res)
	}
	w.push(0)
	for m, conflicts := range w.exchange() {
		if len(conflicts) != 0 || contentOf(t, w.stores[m], "todo.k") != "c" {
			t.Fatalf("%s: conflicts %v, %q", w.hosts[m], conflicts, contentOf(t, w.stores[m], "todo.k"))
		}
	}
}

// A machine that wrote no file of the keypath (it only pulled) can
// resolve the conflict: its file needs a counter of its own host, or the
// other machines refuse the directory.
func TestMergeOnAMachineWithNoFileOfItsOwn(t *testing.T) {
	bothModes(t, mergeOnAMachineWithNoFileOfItsOwn)
}

func mergeOnAMachineWithNoFileOfItsOwn(t *testing.T) {
	w := newSyncWorld(t, t.TempDir(), []string{"alpha", "beta", "gamma"})
	defer w.close()
	for m, text := range []string{"a", "b"} {
		writeAt(t, w.stores[m], "p", "todo.k", text, WriteMeta{}, false, int64(100+m))
		w.save(m)
		w.push(m)
	}
	w.pull(2)
	if res := w.resolve(2, "newest"); !slices.Equal(res.Resolved, []string{"todo.k"}) {
		t.Fatalf("resolve: %+v", res)
	}
	w.push(2)
	for m, conflicts := range w.exchange() {
		if len(conflicts) != 0 || contentOf(t, w.stores[m], "todo.k") != "b" {
			t.Fatalf("%s: conflicts %v, %q", w.hosts[m], conflicts, contentOf(t, w.stores[m], "todo.k"))
		}
	}
}

// After a conversion of format 1 on one machine, the other machine has no
// base, so each memory that it holds in another version is a conflict.
// "merge --newest" applies the rule of format 1 one time.
func TestMergeNewestAfterAConversion(t *testing.T) {
	root := filepath.Join(t.TempDir(), memDirName)
	if err := writeMemDirConfig(root, memDirConfig{Format: memDirFormat, FormatVersion: memDirFormatOld}); err != nil {
		t.Fatal(err)
	}
	writeOldFile(t, root, "todo/k.md", "todo.k", "new text", 300)
	writeOldFile(t, root, "todo/j.md", "todo.j", "same", 100)
	alpha, beta := newTestStore(t), newTestStore(t)
	writeAt(t, beta, "p", "todo.k", "old text", WriteMeta{}, false, 200)
	writeAt(t, beta, "p", "todo.j", "same", WriteMeta{}, false, 100)
	if _, err := convertOldMemDir(root, "alpha", alpha, "p"); err != nil {
		t.Fatal(err)
	}
	da, db := &memDir{root: root, host: "alpha"}, &memDir{root: root, host: "beta"}
	mustSave(t, da, alpha)
	if st := mustLoad(t, db, beta); !slices.Equal(st.Conflicts, []string{"todo.k"}) {
		t.Fatalf("load on beta: %+v", st)
	}
	var answers []mergeAnswer
	plan, _, err := db.planMerge(beta, "p")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range plan.Conflicts {
		a, _ := strategyAnswer(c, "newest")
		answers = append(answers, a)
	}
	if res, err := db.applyMerge(beta, "p", answers); err != nil || !slices.Equal(res.Resolved, []string{"todo.k"}) {
		t.Fatalf("merge: %+v %v", res, err)
	}
	for name, s := range map[string]*Store{"alpha": alpha, "beta": beta} {
		d := map[string]*memDir{"alpha": da, "beta": db}[name]
		if st := mustLoad(t, d, s); len(st.Conflicts) != 0 {
			t.Fatalf("%s: %+v", name, st)
		}
		if got := contentOf(t, s, "todo.k"); got != "new text" {
			t.Fatalf("%s: %q", name, got)
		}
	}
}

// A store version that a file of another host replaced is not a head. It
// must not win "newest" by its time, and "ours" must not restore it: the
// clock decides, and each machine must select from the same options.
func TestMergeStrategiesUseTheHeadsOnly(t *testing.T) { bothModes(t, mergeStrategiesUseTheHeadsOnly) }

func mergeStrategiesUseTheHeadsOnly(t *testing.T) {
	w := newSyncWorld(t, t.TempDir(), []string{"alpha", "beta", "gamma"})
	defer w.close()
	writeAt(t, w.stores[0], "p", "todo.k", "a", WriteMeta{}, false, 500)
	w.save(0)
	w.push(0)
	w.pull(1)
	w.load(1)
	writeAt(t, w.stores[1], "p", "todo.k", "b", WriteMeta{}, false, 100)
	w.save(1)
	w.push(1)
	writeAt(t, w.stores[2], "p", "todo.k", "c", WriteMeta{}, false, 50)
	w.save(2)
	w.push(2)
	for m := range 3 {
		w.pull(m)
	}
	c := w.plan(0).Conflicts[0]
	var replaced *mergeOption
	for i := range c.Options {
		if c.Options[i].Store {
			replaced = &c.Options[i]
		}
	}
	if replaced == nil || len(replaced.Hosts) != 0 || !replaced.Replaced {
		t.Fatalf("the store version of alpha must be an option marked replaced: %+v", c.Options)
	}
	if _, ok := strategyAnswer(c, "ours"); ok {
		t.Fatal("ours restored a replaced version")
	}
	w.resolve(0, "newest")
	w.resolve(1, "newest")
	for m, conflicts := range w.exchange() {
		if len(conflicts) != 0 || contentOf(t, w.stores[m], "todo.k") != "b" {
			t.Fatalf("%s: conflicts %v, %q", w.hosts[m], conflicts, contentOf(t, w.stores[m], "todo.k"))
		}
	}
}

// An answer applies only to the conflict that it answers. A write to the
// store or a new file after the question makes it stale; a keypath that is
// not a conflict now is not changed.
func TestMergeRefusesAStaleAnswer(t *testing.T) { bothModes(t, mergeRefusesAStaleAnswer) }

func mergeRefusesAStaleAnswer(t *testing.T) {
	w := conflictWorld(t)
	c := w.plan(0).Conflicts[0]
	a, _ := strategyAnswer(c, "theirs")
	writeAt(t, w.stores[0], "p", "todo.k", "alpha again", WriteMeta{}, false, 400)
	if res := w.apply(0, []mergeAnswer{a}); !slices.Equal(res.Stale, []string{"todo.k"}) || len(res.Resolved) != 0 {
		t.Fatalf("a write after the question: %+v", res)
	}
	if got := contentOf(t, w.stores[0], "todo.k"); got != "alpha again" {
		t.Fatalf("a stale answer changed the store: %q", got)
	}

	w = conflictWorld(t)
	c = w.plan(0).Conflicts[0]
	a, _ = strategyAnswer(c, "ours")
	writeAt(t, w.stores[1], "p", "todo.k", "beta again", WriteMeta{}, false, 400)
	w.save(1)
	w.push(1)
	w.pull(0)
	if res := w.apply(0, []mergeAnswer{a}); !slices.Equal(res.Stale, []string{"todo.k"}) {
		t.Fatalf("a pull after the question: %+v", res)
	}
	gone := w.apply(0, []mergeAnswer{{Keypath: "todo.none", Guard: "x", Take: "y"}})
	if !slices.Equal(gone.Gone, []string{"todo.none"}) {
		t.Fatalf("an answer for no conflict: %+v", gone)
	}
	fresh := w.plan(0).Conflicts[0]
	if _, err := w.dirs[0].applyMerge(w.stores[0], "p", []mergeAnswer{{Keypath: "todo.k", Guard: fresh.Guard}}); err == nil {
		t.Fatal("an answer with no choice must be an error")
	}
}

// An edit and a delete are new versions that reach each machine.
func TestMergeEditAndDelete(t *testing.T) { bothModes(t, mergeEditAndDelete) }

func mergeEditAndDelete(t *testing.T) {
	w := conflictWorld(t)
	c := w.plan(0).Conflicts[0]
	text := "alpha and beta"
	w.apply(0, []mergeAnswer{{Keypath: "todo.k", Guard: c.Guard, Content: &text}})
	w.push(0)
	for m, conflicts := range w.exchange() {
		if len(conflicts) != 0 || contentOf(t, w.stores[m], "todo.k") != text {
			t.Fatalf("edit, %s: conflicts %v, %q", w.hosts[m], conflicts, contentOf(t, w.stores[m], "todo.k"))
		}
	}
	w = conflictWorld(t)
	c = w.plan(1).Conflicts[0]
	w.apply(1, []mergeAnswer{{Keypath: "todo.k", Guard: c.Guard, Delete: true}})
	w.push(1)
	for m, conflicts := range w.exchange() {
		if len(conflicts) != 0 || contentOf(t, w.stores[m], "todo.k") != "<none>" {
			t.Fatalf("delete, %s: conflicts %v, %q", w.hosts[m], conflicts, contentOf(t, w.stores[m], "todo.k"))
		}
	}
}

// A write between the read of the store and the import of a load is a
// local change. The load must not replace it, and the next load saves it.
func TestLoadKeepsAWriteDuringTheLoad(t *testing.T) { bothModes(t, loadKeepsAWriteDuringTheLoad) }

func loadKeepsAWriteDuringTheLoad(t *testing.T) {
	w := newSyncWorld(t, t.TempDir(), []string{"alpha", "beta"})
	defer w.close()
	writeAt(t, w.stores[0], "p", "todo.k", "start", WriteMeta{}, false, 100)
	w.save(0)
	w.push(0)
	w.pull(1)
	w.load(1)
	writeAt(t, w.stores[0], "p", "todo.k", "from alpha", WriteMeta{}, false, 200)
	w.save(0)
	w.push(0)
	w.pull(1)
	prev := loadBeforeImport
	loadBeforeImport = func() {
		writeAt(t, w.stores[1], "p", "todo.k", "written during the load", WriteMeta{}, false, 300)
	}
	st := w.load(1)
	loadBeforeImport = prev
	if !slices.Equal(st.Changed, []string{"todo.k"}) {
		t.Fatalf("load: %+v", st)
	}
	if got := contentOf(t, w.stores[1], "todo.k"); got != "written during the load" {
		t.Fatalf("the load replaced the write: %q", got)
	}
	// beta wrote after it saw nothing of "from alpha": a conflict, and no
	// version is lost.
	if st := w.load(1); !slices.Equal(st.Conflicts, []string{"todo.k"}) {
		t.Fatalf("next load: %+v", st)
	}
}

func TestMergeVerb(t *testing.T) {
	r := useMemRepo(t, "merge-repo")
	seedMemory(t, r.db, "merge_repo", "todo.k", "start")
	if code, out := runCLI(t, "init"); code != 0 {
		t.Fatalf("init: exit %d\n%s", code, out)
	}
	if code, out := runCLI(t, "merge"); code != 0 || !strings.Contains(out, "merge merge_repo: no conflict") {
		t.Fatalf("merge with no conflict: exit %d\n%s", code, out)
	}
	// beta loads, and both machines change the memory.
	beta := newTestStore(t)
	db := &memDir{root: r.root, host: "beta"}
	if _, err := db.load(beta, "merge_repo"); err != nil {
		t.Fatal(err)
	}
	writeAt(t, beta, "merge_repo", "todo.k", "from beta", WriteMeta{}, false, 2000000000)
	if _, err := db.save(beta, "merge_repo"); err != nil {
		t.Fatal(err)
	}
	seedMemory(t, r.db, "merge_repo", "todo.k", "from alpha")

	code, out, errText := runCLIErr(t, "load")
	if code != 0 || !strings.Contains(out, "run \"memstate merge\"") {
		t.Fatalf("load: exit %d\n%s\n%s", code, out, errText)
	}
	if code, _, errText := runCLIErr(t, "merge"); code != 1 || !strings.Contains(errText, "--answers FILE") {
		t.Fatalf("merge without a terminal: exit %d, %q", code, errText)
	}
	if code, _, _ := runCLIErr(t, "merge", "--ours", "--json"); code != 2 {
		t.Fatalf("two modes: exit %d", code)
	}

	code, out, errText = runCLIErr(t, "merge", "--json")
	if code != 0 {
		t.Fatalf("merge --json: exit %d\n%s", code, errText)
	}
	var plan mergePlan
	if err := json.Unmarshal([]byte(out), &plan); err != nil || len(plan.Conflicts) != 1 {
		t.Fatalf("merge --json: %v\n%s", err, out)
	}
	c := plan.Conflicts[0]
	if c.Keypath != "todo.k" || len(c.Options) != 2 || !c.Options[0].Store || c.Options[1].Content != "from beta" {
		t.Fatalf("plan: %+v", plan)
	}
	answers, _ := json.Marshal(mergeAnswers{Answers: []mergeAnswer{{Keypath: "todo.k", Guard: c.Guard, Take: c.Options[1].ID}}})
	path := filepath.Join(t.TempDir(), "answers.json")
	if err := os.WriteFile(path, answers, 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := runCLI(t, "merge", "--answers", path); code != 0 || !strings.Contains(out, "merge merge_repo: 1 resolved") {
		t.Fatalf("merge --answers: exit %d\n%s", code, out)
	}
	if got := liveContent(t, r.db, "merge_repo", "todo.k"); got != "from beta" {
		t.Fatalf("the store holds %q", got)
	}
	// The same answers again: not a conflict now, exit 1.
	if code, out := runCLI(t, "merge", "--answers", path); code != 1 || !strings.Contains(out, "not a conflict now") {
		t.Fatalf("answers again: exit %d\n%s", code, out)
	}
	if code, _, errText := runCLIErr(t, "merge", "--answers", "-"); code != 1 || !strings.Contains(errText, "not valid") {
		t.Fatalf("empty answers: exit %d, %q", code, errText)
	}
}

func TestMergeVerbAsks(t *testing.T) {
	r := useMemRepo(t, "ask-repo")
	seedMemory(t, r.db, "ask_repo", "todo.k", "start")
	seedMemory(t, r.db, "ask_repo", "todo.j", "start")
	if code, out := runCLI(t, "init"); code != 0 {
		t.Fatalf("init: exit %d\n%s", code, out)
	}
	beta := newTestStore(t)
	db := &memDir{root: r.root, host: "beta"}
	if _, err := db.load(beta, "ask_repo"); err != nil {
		t.Fatal(err)
	}
	writeAt(t, beta, "ask_repo", "todo.k", "k from beta", WriteMeta{}, false, 2000000000)
	writeAt(t, beta, "ask_repo", "todo.j", "j from beta", WriteMeta{}, false, 2000000000)
	if _, err := db.save(beta, "ask_repo"); err != nil {
		t.Fatal(err)
	}
	seedMemory(t, r.db, "ask_repo", "todo.k", "k from alpha")
	seedMemory(t, r.db, "ask_repo", "todo.j", "j from alpha")

	prevTerm, prevIn, prevEd := promptTerminal, cliIn, conflictEditor
	t.Cleanup(func() { promptTerminal, cliIn, conflictEditor = prevTerm, prevIn, prevEd })
	promptTerminal = func() bool { return true }
	conflictEditor = func(path string) error {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !strings.Contains(string(data), "<<<<<<< [1] this store") || !strings.Contains(string(data), "======= [2] files of beta") {
			t.Errorf("the editor got:\n%s", data)
		}
		return os.WriteFile(path, []byte("edited\n"), 0o644)
	}
	// todo.j first: "x" asks again, then "e" edits. todo.k: "2" takes beta.
	cliIn = strings.NewReader("x\ne\n2\n")
	code, out := runCLI(t, "merge")
	if code != 0 || !strings.Contains(out, "merge ask_repo: 2 resolved") {
		t.Fatalf("merge: exit %d\n%s", code, out)
	}
	if got := liveContent(t, r.db, "ask_repo", "todo.j"); got != "edited" {
		t.Fatalf("todo.j: %q", got)
	}
	if got := liveContent(t, r.db, "ask_repo", "todo.k"); got != "k from beta" {
		t.Fatalf("todo.k: %q", got)
	}
}
