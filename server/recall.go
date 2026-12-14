package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// `memstated recall` is the UserPromptSubmit hook for Claude Code. It reads
// the hook event on stdin, searches the project's memories with the prompt
// text, and prints the best unseen hits so they land in the model's context
// before it answers. Every failure path exits 0 with nothing on stdout: a
// hook that fails must never block the prompt.

const (
	recallMinWords      = 4   // shorter prompts ("yes", "continue") carry no topic
	recallMaxHits       = 3   // hits printed per prompt
	recallMaxChars      = 500 // content cut of a hit that the semantic side returned
	recallFallbackChars = 250 // content cut of a word-match hit, which is less often about the prompt
	recallSearchLim     = 10  // candidates fetched, so dedupe still leaves hits
	recallTimeout       = 3 * time.Second
	recallSeenTTL       = 7 * 24 * time.Hour
)

type hookEvent struct {
	SessionID string `json:"session_id"`
	Cwd       string `json:"cwd"`
	Prompt    string `json:"prompt"`
}

type recallHit struct {
	ProjectID string   `json:"project_id"`
	Keypath   string   `json:"keypath"`
	Content   string   `json:"content"`
	Category  string   `json:"category"`
	Sources   []string `json:"sources"`
}

var (
	slugRE      = regexp.MustCompile(`[^a-z0-9]+`)
	sessionIDRE = regexp.MustCompile(`[^A-Za-z0-9_-]+`)
)

func cmdRecall(args []string) int {
	return runRecall(os.Stdin, os.Stdout)
}

// runRecall is cmdRecall with injectable streams for tests.
func runRecall(stdin io.Reader, stdout io.Writer) int {
	debug := func(format string, a ...any) {
		if os.Getenv("MEMSTATE_RECALL_DEBUG") != "" {
			fmt.Fprintf(os.Stderr, "memstated recall: "+format+"\n", a...)
		}
	}
	if os.Getenv("MEMSTATE_NO_RECALL") != "" {
		return 0
	}
	var ev hookEvent
	if err := json.NewDecoder(stdin).Decode(&ev); err != nil {
		debug("decode hook event: %v", err)
		return 0
	}
	if !recallEligible(ev.Prompt) {
		return 0
	}
	addr, ok := discoverAddr()
	if !ok {
		debug("no shared daemon found")
		return 0
	}
	seenPath := recallSeenPath(ev.SessionID)
	seen := loadSeen(seenPath)
	var out strings.Builder
	var shown []string
	// flush prints what was collected and records it. It runs on every
	// exit after this point, so a notice survives a failed search.
	flush := func() int {
		if out.Len() == 0 {
			return 0
		}
		fmt.Fprint(stdout, out.String())
		if err := appendSeen(seenPath, shown); err != nil {
			debug("record seen: %v", err)
		}
		pruneSeen(filepath.Dir(seenPath), recallSeenTTL)
		return 0
	}
	// A daemon on another version or build answers the search with an
	// error or with hits that carry no content, and the hook stays silent
	// either way. Say so once per session, before the search can fail.
	if !seen[versionMarker] {
		if h, err := fetchHealth(addr); err == nil && (h.Version != healthVersion || h.Build != buildID()) {
			out.WriteString(versionSkewBlock(addr, h))
			shown = append(shown, versionMarker)
		}
	}
	// The cwd project is the default. A live proxy in this directory may
	// have pinned another project; recall follows the pin, the scope block
	// keeps describing the directory.
	cwdProject := deriveProject(ev.Cwd)
	// A joined id is an alias: the daemon maps it to the project of the
	// join, and the hook names that project in each block.
	exists, into, perr := recallProjectEntry(addr, cwdProject)
	if perr != nil {
		debug("projects: %v", perr)
	}
	scopeProject, alias := cwdProject, ""
	if into != "" {
		scopeProject, alias = into, cwdProject
	}
	project := scopeProject
	if pinned := pinnedProject(ev.Cwd); pinned != "" {
		project = pinned
	}
	hits, err := recallSearch(addr, project, ev.Prompt)
	if err != nil {
		debug("search: %v", err)
		return flush()
	}

	// First eligible prompt of the session: show the cwd project and the
	// other projects this prompt matches, so the model can judge whether
	// the work belongs elsewhere. The marker in the seen file makes this a
	// one-time block.
	if !seen[scopeMarker] {
		all, err := recallSearch(addr, "", ev.Prompt)
		if err != nil {
			debug("all-projects search: %v", err)
			all = nil
		}
		out.WriteString(scopeBlock(scopeProject, alias, ev.Cwd, exists, projectCandidates(all, scopeProject)))
		shown = append(shown, scopeMarker)
	}

	// The shared scope is a bonus: a failure there must not hide project hits.
	userHits, err := recallSearch(addr, sharedProject, ev.Prompt)
	if err != nil {
		debug("shared scope search: %v", err)
		userHits = nil
	}
	userHits = filterHostHits(userHits, hostSlug())
	text, hitKeys := renderRecall(project, hits, userHits, seen, recallMaxHits, recallMaxChars)
	out.WriteString(text)
	shown = append(shown, hitKeys...)
	return flush()
}

// versionMarker is the seen-file line that records that the version notice
// was shown to this session.
const versionMarker = "#version"

// versionSkewBlock tells the model that this hook and the shared daemon run
// different code. The search then fails or returns hits without content,
// and the hook prints nothing else, so this notice is the only sign. The
// fix is a daemon restart on the installed binary.
func versionSkewBlock(addr string, daemon *healthResponse) string {
	// The address comes from the environment or the addr file, and the
	// version and build from whatever answers there.
	clip := func(s string) string { return cutRunes(safeInline(s), 64) }
	addr = clip(addr)
	daemon = &healthResponse{Version: clip(daemon.Version), Build: clip(daemon.Build)}
	describe := func(version, build string) string {
		if build == "" {
			return "version " + version
		}
		return "version " + version + " (build " + build + ")"
	}
	return fmt.Sprintf("<memstate-notice>\n"+
		"The memstate daemon at %s runs %s. This recall hook runs %s. "+
		"Recall is unreliable until both run one build. Tell the user to restart "+
		"the shared daemon: `memstated upgrade --addr %s`, or `memstated stop --addr %s` "+
		"and start the installed binary again.\n"+
		"</memstate-notice>\n", addr, describe(daemon.Version, daemon.Build),
		describe(healthVersion, buildID()), addr, addr)
}

// recallEligible reports whether a prompt carries enough words to search on.
func recallEligible(prompt string) bool {
	return len(strings.Fields(prompt)) >= recallMinWords
}

// repoRoot returns the top-level directory of the git repository that
// contains cwd, and false when cwd is not inside a repository.
func repoRoot(cwd string) (string, bool) {
	if cwd == "" {
		return "", false
	}
	out, err := exec.Command("git", "-C", cwd, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return "", false
	}
	root := strings.TrimSpace(string(out))
	return root, root != ""
}

// repoName gives the name of the main repository of cwd. In a linked
// worktree, --show-toplevel names the worktree directory, and before
// 2026-12-12 each worktree got a project of its own. The common git
// directory is the same for the main checkout and each of its worktrees.
// A git before 2.31 does not know --path-format; the name is then the
// top-level directory, the rule before 2026-12-12.
func repoName(cwd string) (string, bool) {
	root, ok := repoRoot(cwd)
	if !ok {
		return "", false
	}
	out, err := exec.Command("git", "-C", cwd, "rev-parse", "--path-format=absolute", "--git-common-dir").Output()
	if err != nil {
		return filepath.Base(root), true
	}
	return commonDirName(strings.TrimSpace(string(out)), root), true
}

// commonDirName maps the common git directory to the repository name:
// <repo>/.git for a normal repository, <name>.git or <name> for a bare
// one, and <super>/.git/modules/<name> for a submodule. With no common
// directory the name is the top-level directory root.
func commonDirName(common, root string) string {
	if common == "" {
		return filepath.Base(root)
	}
	common = filepath.Clean(filepath.FromSlash(common))
	base := filepath.Base(common)
	if base == ".git" {
		return filepath.Base(filepath.Dir(common))
	}
	return strings.TrimSuffix(base, ".git")
}

// deriveProject maps a working directory to a project id with the same rule
// as the TS proxy and the Python skill: the git repository name (the
// directory name outside a repository), lowercased, with every run of
// characters outside [a-z0-9] replaced by "_" and edge underscores trimmed.
func deriveProject(cwd string) string {
	base, _ := repoName(cwd)
	if base == "" {
		base = filepath.Base(cwd)
	}
	return slugProject(base)
}

// scopeMarker is the seen-file line that records that the scope block was
// shown to this session. It never collides with a keypath.
const scopeMarker = "#scope"

// projectCandidate is another project whose memories match the prompt.
type projectCandidate struct {
	ProjectID string
	Hits      int // hits the semantic side returned
}

// projectCandidates groups all-project hits by project, drops the cwd
// project and the shared scope, and counts only hits the semantic side
// returned. The FTS side of hybrid matches any word, so "config" or "set"
// pulls unrelated projects; a cosine match above the threshold is the
// evidence that a project is about the prompt. At most three, by hit count.
func projectCandidates(hits []recallHit, cwdProject string) []projectCandidate {
	byProject := map[string]*projectCandidate{}
	var order []string
	for _, h := range hits {
		if h.ProjectID == "" || h.ProjectID == cwdProject || h.ProjectID == sharedProject {
			continue
		}
		if !slices.Contains(h.Sources, "semantic") {
			continue
		}
		c, ok := byProject[h.ProjectID]
		if !ok {
			c = &projectCandidate{ProjectID: h.ProjectID}
			byProject[h.ProjectID] = c
			order = append(order, h.ProjectID)
		}
		c.Hits++
	}
	var out []projectCandidate
	for _, id := range order {
		out = append(out, *byProject[id])
	}
	slices.SortStableFunc(out, func(a, b projectCandidate) int {
		if a.Hits != b.Hits {
			return b.Hits - a.Hits
		}
		return strings.Compare(a.ProjectID, b.ProjectID)
	})
	if len(out) > 3 {
		out = out[:3]
	}
	return out
}

// scopeBlock is the first-prompt block: the cwd project, how it was derived,
// the other projects the prompt matches, and the rule for overriding. The
// cwd stays the default; the model overrides only on clear evidence, and a
// new name is a deliberate second step (new_project=true in the proxy).
// alias is the id of the directory when a join moved it into project, or "".
func scopeBlock(project, alias, cwd string, exists bool, cands []projectCandidate) string {
	var b strings.Builder
	name, inRepo := repoName(cwd)
	home, err := os.UserHomeDir()
	isHome := !inRepo && err == nil && filepath.Clean(cwd) == filepath.Clean(home)
	// Directory names and the project ids of other writers go into the
	// block as names on one line.
	project = safeInline(project)
	rootName, cwdName := safeInline(name), safeInline(filepath.Base(cwd))
	// No write can land in the home directory's project, so whether it
	// exists is noise there.
	if isHome {
		fmt.Fprintf(&b, "<memstate-scope cwd_project=%q>\n", project)
	} else {
		fmt.Fprintf(&b, "<memstate-scope cwd_project=%q exists=\"%t\">\n", project, exists)
	}
	if inRepo {
		fmt.Fprintf(&b, "The working directory is the git repository %s.\n", rootName)
	} else if isHome {
		// The home directory names the user, not a project. The proxy
		// refuses writes to its default there; say so before the first write.
		b.WriteString("The working directory is not a git repository (home directory). " +
			"There is no default project for writes here: pin one with project_name, " +
			"or use scope=\"shared\" for facts that hold in every repository.\n")
	} else {
		fmt.Fprintf(&b, "The working directory is not a git repository (%s).", cwdName)
		if !exists {
			fmt.Fprintf(&b, " Project %q does not exist yet; a write creates it only with new_project=true.", project)
		}
		b.WriteString("\n")
	}
	if alias != "" {
		fmt.Fprintf(&b, "The directory gives the id %s, which memstate join moved into %s. A call with either id reaches %s.\n",
			safeInline(alias), project, project)
	}
	if len(cands) == 0 {
		b.WriteString("Prompt matches no other project.\n")
	} else {
		parts := make([]string, len(cands))
		for i, c := range cands {
			s := fmt.Sprintf("%s (%d semantic hit", safeInline(c.ProjectID), c.Hits)
			if c.Hits != 1 {
				s += "s"
			}
			parts[i] = s + ")"
		}
		fmt.Fprintf(&b, "Prompt matches other projects: %s.\n", strings.Join(parts, ", "))
	}
	// The rule sentence must agree with the line above it: the home
	// directory has no default for writes, every other directory does.
	if isHome {
		b.WriteString("Reads use the cwd project. Every write needs project_name=<one of the ids " +
			"above, or another id from memstate_get(list_projects=true)> or scope=\"shared\". " +
			"Do not invent a new name unless nothing fits; then add new_project=true.\n")
	} else {
		b.WriteString("Default is the cwd project. Override only when this prompt is clearly about " +
			"another subject: pass project_name=<one of the ids above, or another id from " +
			"memstate_get(list_projects=true)> on your first memstate call. Do not invent a " +
			"new name unless nothing fits; then add new_project=true.\n")
	}
	b.WriteString("</memstate-scope>\n")
	return b.String()
}

func slugProject(name string) string {
	s := strings.Trim(slugRE.ReplaceAllString(strings.ToLower(name), "_"), "_")
	if s == "" {
		return "default"
	}
	return s
}

// recallSearch runs a hybrid search on the daemon at addr. Any non-200
// reply is an error, including "unknown mode" from a daemon that predates
// hybrid search.
// pinnedProject returns the project that a live MCP proxy running in cwd
// pinned with project_name, or "". The proxy writes one file per process
// under <db dir>/recall/pins, named by its PID and holding "cwd\nproject\n",
// and removes it on exit. A file whose PID is dead is pruned here. When
// several live proxies share a cwd, the newest file wins.
func pinnedProject(cwd string) string {
	dir := filepath.Join(filepath.Dir(defaultDBPath()), "recall", "pins")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	var best string
	var bestTime time.Time
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || e.IsDir() {
			continue
		}
		path := filepath.Join(dir, e.Name())
		if !processAlive(pid) {
			_ = os.Remove(path)
			continue
		}
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		lines := strings.SplitN(strings.TrimRight(string(b), "\n"), "\n", 2)
		if len(lines) != 2 || lines[1] == "" || !sameDir(lines[0], cwd) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if best == "" || info.ModTime().After(bestTime) {
			best, bestTime = lines[1], info.ModTime()
		}
	}
	return best
}

// sameDir compares two directory paths with symlinks resolved, so a cwd
// reported as /var/x and one as /private/var/x (macOS) are equal.
func sameDir(a, b string) bool {
	resolve := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Clean(r)
		}
		return filepath.Clean(p)
	}
	return resolve(a) == resolve(b)
}

// recallProjectExists reports whether the daemon lists project as live.
func recallProjectExists(addr, project string) (bool, error) {
	exists, _, err := recallProjectEntry(addr, project)
	return exists, err
}

// recallProjectEntry reports whether the daemon lists project, and the
// project that a join moved it into (joined_into), or "".
func recallProjectEntry(addr, project string) (bool, string, error) {
	client := &http.Client{Timeout: recallTimeout}
	resp, err := client.Get("http://" + addr + "/api/v1/projects")
	if err != nil {
		return false, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return false, "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var out struct {
		Projects []struct {
			ID         string `json:"id"`
			JoinedInto string `json:"joined_into"`
		} `json:"projects"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return false, "", err
	}
	for _, p := range out.Projects {
		if p.ID == project {
			return true, p.JoinedInto, nil
		}
	}
	return false, "", nil
}

func recallSearch(addr, project, prompt string) ([]recallHit, error) {
	req := map[string]any{
		"query":           prompt,
		"mode":            "hybrid",
		"limit":           recallSearchLim,
		"include_content": true,
		// The hook runs on each prompt and must not wait for a reranker.
		"rerank": false,
	}
	if project != "" {
		req["project_id"] = project
	}
	body, _ := json.Marshal(req)
	client := &http.Client{Timeout: recallTimeout}
	resp, err := client.Post("http://"+addr+"/api/v1/memories/search",
		"application/json", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var out struct {
		Results []recallHit `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out.Results, nil
}

// sharedSeenPrefix scopes seen-file keys for shared-scope hits, so a project
// keypath with the same name is not suppressed by them.
const sharedSeenPrefix = sharedProject + "/"

// filterHostHits drops shared-scope hits that describe another machine:
// anything under host.<slug> where slug is not this host.
func filterHostHits(hits []recallHit, host string) []recallHit {
	out := hits[:0:0]
	for _, h := range hits {
		if !isOtherHost(h.Keypath, host) {
			out = append(out, h)
		}
	}
	return out
}

// isSemantic reports whether the semantic side of the hybrid search returned
// the hit. A hit with only the "fts" source matched a word of the prompt.
func isSemantic(h recallHit) bool {
	return slices.Contains(h.Sources, "semantic")
}

// pickRecall selects up to max unseen hits, in rank order. The semantic hits
// print alone: when the semantic side returned a hit, no word match prints,
// also when the session has seen each semantic hit. When the semantic side
// returned no hit and fallback is set, the word matches print instead, and
// the second result reports that. A daemon with no embedder returns word
// matches only, so it always takes the fallback.
//
// This is the rule of 2026-11-17 (user decision). Before it, the first max
// ranks printed with any source. A replay of 70 prompts found a semantic
// source on 48% of those project hits, and the model later read 11% of 1504
// recalled hits.
func pickRecall(hits []recallHit, seen map[string]bool, seenPrefix string, max int, fallback bool) ([]recallHit, bool) {
	wordMatches := !slices.ContainsFunc(hits, isSemantic)
	if wordMatches && !fallback {
		return nil, false
	}
	var out []recallHit
	for _, h := range hits {
		if len(out) >= max {
			break
		}
		if seen[seenPrefix+h.Keypath] || (!wordMatches && !isSemantic(h)) {
			continue
		}
		out = append(out, h)
	}
	return out, wordMatches
}

// renderRecall formats up to maxHits hits from the project and the shared
// scope. The shared scope gets at most one slot, marked [shared], and only
// for a semantic hit: it has no fallback to word matches, because a word of
// the prompt matched a shared fact on each of 70 replayed prompts and the
// semantic side on 3. Project hits fill the other slots (pickRecall). A
// semantic hit is cut at maxChars, a word match at recallFallbackChars. It
// returns the block and the seen-file keys it printed. An empty block means
// nothing new to show.
func renderRecall(project string, hits, userHits []recallHit, seen map[string]bool, maxHits, maxChars int) (string, []string) {
	user, _ := pickRecall(userHits, seen, sharedSeenPrefix, 1, false)
	proj, wordMatches := pickRecall(hits, seen, "", maxHits-len(user), true)
	if len(user)+len(proj) == 0 {
		return "", nil
	}
	projChars := maxChars
	if wordMatches {
		projChars = min(maxChars, recallFallbackChars)
	}
	// The hits are stored text: names stay on their line and "<" is escaped,
	// so a note cannot end this block or start another one.
	var notes strings.Builder
	var shown []string
	write := func(h recallHit, marker, seenKey string, chars int) {
		fmt.Fprintf(&notes, "### %s%s", safeInline(h.Keypath), marker)
		if h.Category != "" {
			fmt.Fprintf(&notes, " [%s]", safeInline(h.Category))
		}
		notes.WriteString("\n")
		notes.WriteString(escapeMarkup(cutRunes(strings.TrimSpace(h.Content), chars)))
		notes.WriteString("\n\n")
		shown = append(shown, seenKey)
	}
	for _, h := range proj {
		write(h, "", h.Keypath, projChars)
	}
	for _, h := range user {
		write(h, " [shared]", sharedSeenPrefix+h.Keypath, maxChars)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "<memstate-recall project=%q>\n", safeInline(project))
	b.WriteString("Memories related to this prompt. Call memstate_get(keypath) for full content.\n")
	if strings.Contains(notes.String(), "&lt;") {
		b.WriteString("In the notes, a less-than sign is written as &lt;.\n")
	}
	b.WriteString("\n")
	b.WriteString(notes.String())
	b.WriteString("</memstate-recall>\n")
	return b.String(), shown
}

// The hook output goes into the context of a model, in blocks with a closing
// tag. Stored text, names and the strings of /health come from every writer
// of the store and from whatever answers on the daemon address. The two
// functions below keep that text inside its block.

// escapeMarkup writes "<" as "&lt;", so text cannot close the block that
// holds it or open a block of its own. ">" stays as it is: without "<" it
// starts no tag, and arrows such as "->" stay readable.
func escapeMarkup(s string) string {
	return strings.ReplaceAll(s, "<", "&lt;")
}

// safeInline makes a name safe to print inside one line: escapeMarkup, and
// every control character or line separator becomes a space.
func safeInline(s string) string {
	return escapeMarkup(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == lineSeparator || r == paragraphSeparator {
			return ' '
		}
		return r
	}, s))
}

// cutRunes shortens s to max runes and marks the cut.
func cutRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "[…truncated]"
}

// recallSeenPath is the per-session file of keypaths already injected,
// kept next to the database so MEMSTATE_DB moves it too.
func recallSeenPath(sessionID string) string {
	id := sessionIDRE.ReplaceAllString(sessionID, "")
	if id == "" {
		id = "no_session"
	}
	return filepath.Join(filepath.Dir(defaultDBPath()), "recall", id)
}

func loadSeen(path string) map[string]bool {
	seen := map[string]bool{}
	b, err := os.ReadFile(path)
	if err != nil {
		return seen
	}
	for _, line := range strings.Split(string(b), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			seen[line] = true
		}
	}
	return seen
}

func appendSeen(path string, keypaths []string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(strings.Join(keypaths, "\n") + "\n")
	return err
}

// pruneSeen deletes seen files older than ttl so finished sessions do not
// accumulate forever.
func pruneSeen(dir string, ttl time.Duration) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-ttl)
	for _, e := range entries {
		info, err := e.Info()
		if err == nil && !e.IsDir() && info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}
