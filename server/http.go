package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// healthResponse is the JSON shape probed by double-start detection.
// Both fields MUST be present for a sibling daemon to conclude "it's us."
type healthResponse struct {
	Service string `json:"service"`
	Version string `json:"version"`
	// Build is buildID() of the daemon: the git revision behind Version.
	// `memstated recall` compares it with its own so a daemon that still
	// runs the previous build is reported.
	Build string `json:"build,omitempty"`
	// LatestAvailable is set when watchUpdates has seen a newer release —
	// the "run `memstated upgrade`" nudge, surfaced by `memstated status`.
	LatestAvailable string `json:"latest_available,omitempty"`
	// EmbedModel is the Ollama model this daemon embeds with; empty when
	// embeddings are disabled. The proxy compares it against its own
	// MEMSTATE_EMBED_MODEL when it attaches to a daemon it did not start.
	EmbedModel string `json:"embed_model,omitempty"`
	// SemanticThreshold is the daemon's default cosine floor for semantic
	// search, so CLI tools report the value search uses.
	SemanticThreshold float32 `json:"semantic_threshold,omitempty"`
	// EmbeddingURL, EmbedTimeout and IdleTimeout complete the effective
	// startup config. `memstated upgrade` reads them before it stops a
	// daemon and restarts it with the same settings.
	EmbeddingURL string `json:"embedding_url,omitempty"`
	EmbedTimeout string `json:"embed_timeout,omitempty"` // Go duration
	IdleTimeout  string `json:"idle_timeout,omitempty"`  // Go duration, absent when disabled
	// RerankModel, RerankURL and RerankTimeout are absent when no reranker
	// is configured.
	RerankModel   string `json:"rerank_model,omitempty"`
	RerankURL     string `json:"rerank_url,omitempty"`
	RerankTimeout string `json:"rerank_timeout,omitempty"` // Go duration
	// Pid, Args and ConfigFile say what is running and how it was started:
	// `memstated config` prints them, and restart/upgrade replay Args so
	// a daemon keeps the flags it was given.
	Pid        int      `json:"pid,omitempty"`
	Args       []string `json:"args,omitempty"`
	ConfigFile string   `json:"config_file,omitempty"`
}

// daemonIdleTimeout is the --idle-timeout in force, reported in /health.
// main sets it before the router starts; zero means disabled.
var daemonIdleTimeout time.Duration

func decodeHealth(r io.Reader) (*healthResponse, error) {
	var h healthResponse
	if err := json.NewDecoder(r).Decode(&h); err != nil {
		return nil, err
	}
	if h.Service == "" || h.Version == "" {
		return nil, errors.New("missing fields")
	}
	return &h, nil
}

func newRouter(store *Store, shutdown func(), embedder *Embedder, reranker *Reranker) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		h := healthResponse{
			Service:         healthServiceName,
			Version:         healthVersion,
			Build:           buildID(),
			LatestAvailable: updateAvailable(),
			Pid:             os.Getpid(),
			Args:            os.Args[1:],
			ConfigFile:      configFileLoaded,
		}
		if embedder != nil {
			h.EmbedModel = embedder.Model
			h.SemanticThreshold = envThreshold()
			h.EmbeddingURL = embedder.URL
			h.EmbedTimeout = embedder.timeout().String()
		}
		if daemonIdleTimeout > 0 {
			h.IdleTimeout = daemonIdleTimeout.String()
		}
		if reranker != nil {
			h.RerankModel = reranker.Model
			h.RerankURL = reranker.URL
			h.RerankTimeout = reranker.timeout().String()
		}
		writeJSON(w, http.StatusOK, h)
	})

	// POST /admin/shutdown — local-only kill switch for a manually-started
	// shared daemon. Loopback binding is the access control for programs:
	// one that can reach 127.0.0.1 on this user's system can also `pkill`.
	// requestGuard keeps web pages out; the request has no body, so the
	// Origin and Host rules are the ones that apply.
	mux.HandleFunc("POST /admin/shutdown", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "shutting down"})
		// Flush the response before cancelling so the caller gets a clean reply.
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if shutdown != nil {
			go shutdown()
		}
	})

	// --- writes -----------------------------------------------------------
	mux.HandleFunc("POST /api/v1/memories/store", handleStore(store, embedder))
	mux.HandleFunc("POST /api/v1/memories/remember", handleRemember(store, embedder))
	mux.HandleFunc("POST /api/v1/memories/delete", handleDelete(store))
	mux.HandleFunc("POST /api/v1/projects/delete", handleDeleteProject(store))

	// --- reads ------------------------------------------------------------
	mux.HandleFunc("POST /api/v1/memories/search", handleSearch(store, embedder, reranker))
	mux.HandleFunc("POST /api/v1/memories/history", handleHistory(store))
	mux.HandleFunc("POST /api/v1/keypaths", handleKeypaths(store))
	mux.HandleFunc("GET /api/v1/tree", handleTree(store))
	mux.HandleFunc("GET /api/v1/projects", handleProjects(store))
	mux.HandleFunc("GET /api/v1/memories/{id}", handleMemoryByID(store))

	return requestGuard(mux)
}

// ---------- helpers ----------

// orEmpty replaces a nil slice with an empty one. Go encodes a nil slice
// as JSON null; response arrays must always encode as [] so clients can
// iterate without a null guard.
func orEmpty[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func decodeJSON(r *http.Request, dst any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

// checkProjectLive rejects soft-deleted projects on reads and deletes.
// Write handlers do NOT call this: any write revives a soft-deleted project
// (via ensureProject). A project that does not yet exist is NOT deleted.
// requestProject maps the project id of a request: the old name of the
// shared scope (legacyProject), then the alias of a joined project
// (Store.ProjectAlias). It writes the error response and gives false when
// the store cannot answer.
func requestProject(w http.ResponseWriter, store *Store, id string) (string, bool) {
	id = legacyProject(id)
	if id == "" {
		return id, true
	}
	p, err := store.ProjectAlias(id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return "", false
	}
	return p, true
}

func checkProjectLive(store *Store, projectID string) error {
	deleted, err := store.ProjectDeleted(projectID)
	if err != nil {
		return err
	}
	if deleted {
		return fmt.Errorf("project %q is soft-deleted; any write revives it", projectID)
	}
	return nil
}

// maybeEmbedContent fires a fire-and-forget goroutine that embeds the current
// content at keypath and upserts into keypath_embeddings. When the write
// changed content (changed=true) the vector is always recomputed; otherwise
// it is only computed if the row is missing — this heals keypaths whose
// embed failed earlier (e.g. Ollama was down). No-op if the embedder is nil.
// Errors are logged (throttled) and never surface — writes succeed regardless.
func maybeEmbedContent(store *Store, embedder *Embedder, projectID, keypath, content string, changed bool) {
	if embedder == nil {
		return
	}
	embedder.inFlight.Go(func() {
		if !changed {
			has, err := store.HasKeypathEmbedding(projectID, keypath, embedder.Model)
			if err != nil {
				embedder.maybeLog(fmt.Sprintf("has-embedding check failed for %s/%s: %v",
					projectID, keypath, err))
				return
			}
			if has {
				return
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), embedder.timeout())
		defer cancel()
		vec, err := embedder.EmbedDocument(ctx, content)
		if err != nil {
			embedder.maybeLog(fmt.Sprintf("embed failed for %s/%s: %v",
				projectID, keypath, err))
			return
		}
		if err := store.UpsertKeypathEmbedding(projectID, keypath, embedder.Model,
			len(vec), packVector(vec)); err != nil {
			embedder.maybeLog(fmt.Sprintf("upsert embedding for %s/%s: %v",
				projectID, keypath, err))
		}
	})
}

// ---------- write handlers ----------

type storeReq struct {
	ProjectID string   `json:"project_id"`
	Keypath   string   `json:"keypath"`
	Content   string   `json:"content"`
	Source    string   `json:"source,omitempty"`
	Category  string   `json:"category,omitempty"`
	Topics    []string `json:"topics,omitempty"`
}

// MemoryRef names one stored version without its content. Write responses
// use it: the caller knows the content it sent, and a prior version is one
// history call away. A superseded version carries a preview so the caller
// can see what it replaced.
type MemoryRef struct {
	ID        int64    `json:"id"`
	ProjectID string   `json:"project_id"`
	Keypath   string   `json:"keypath"`
	Source    string   `json:"source,omitempty"`
	Category  string   `json:"category,omitempty"`
	Topics    []string `json:"topics,omitempty"`
	Version   int      `json:"version"`
	CreatedAt int64    `json:"created_at"`
	Preview   string   `json:"preview,omitempty"`
}

// memoryRef converts a Memory to its reference. withPreview adds the first
// previewWordCount words of the content.
func memoryRef(m *Memory, withPreview bool) *MemoryRef {
	if m == nil {
		return nil
	}
	r := &MemoryRef{
		ID: m.ID, ProjectID: m.ProjectID, Keypath: m.Keypath,
		Source: m.Source, Category: m.Category, Topics: m.Topics,
		Version: m.Version, CreatedAt: m.CreatedAt,
	}
	if withPreview {
		r.Preview = previewWords(m.Content, previewWordCount)
	}
	return r
}

type writeResp struct {
	Action     string     `json:"action"` // "created" | "superseded" | "unchanged"
	Stored     *MemoryRef `json:"stored"`
	Superseded *MemoryRef `json:"superseded,omitempty"`
}

func handleStore(store *Store, embedder *Embedder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in storeReq
		if err := decodeJSON(r, &in); err != nil {
			writeErr(w, decodeStatus(err), err.Error())
			return
		}
		var ok bool
		if in.ProjectID, ok = requestProject(w, store, in.ProjectID); !ok {
			return
		}
		if in.ProjectID == "" || in.Keypath == "" || in.Content == "" {
			writeErr(w, http.StatusBadRequest, "project_id, keypath, content are required")
			return
		}
		kp := NormalizeKeypath(in.Keypath)
		meta := WriteMeta{Source: in.Source, Category: in.Category, Topics: in.Topics}
		stored, prev, err := store.Write(in.ProjectID, kp, in.Content, meta, false)
		if err != nil {
			writeErr(w, writeStatus(err), err.Error())
			return
		}
		action := classifyWrite(stored, prev)
		maybeEmbedContent(store, embedder, in.ProjectID, kp, stored.Content, action != "unchanged")
		writeJSON(w, http.StatusOK, writeResp{
			Action:     action,
			Stored:     memoryRef(stored, false),
			Superseded: memoryRef(prev, true),
		})
	}
}

type rememberReq struct {
	ProjectID string   `json:"project_id"`
	Keypath   string   `json:"keypath,omitempty"` // optional — extraction runs when empty
	Content   string   `json:"content"`
	Source    string   `json:"source,omitempty"`
	Category  string   `json:"category,omitempty"` // applies to every written section
	Topics    []string `json:"topics,omitempty"`   // applies to every written section
	// Root is an optional prefix applied to every extracted keypath.
	// Empty (the default) writes sections at the top level, in the same
	// tree as explicit-keypath writes.
	Root string `json:"root,omitempty"`
	// DenyKeypaths names keypaths that a heading split must not write.
	// The MCP proxy sends the names of the areas ("gotchas", "decisions"):
	// text below an area heading would replace the memory at that name
	// with a list of facts. The CLI and the compact hook send none.
	DenyKeypaths []string `json:"deny_keypaths,omitempty"`
}

// extractedItem is one entry in a batch remember response.
type extractedItem struct {
	Keypath    string     `json:"keypath"`
	Action     string     `json:"action"` // "created" | "superseded"
	Stored     *MemoryRef `json:"stored"`
	Superseded *MemoryRef `json:"superseded,omitempty"`
}

// rememberResp is returned from /memories/remember regardless of whether the
// caller supplied an explicit keypath or relied on heading extraction. The
// single-keypath path returns a one-element Items array so callers have one
// shape to parse.
type rememberResp struct {
	Method string          `json:"method"` // "explicit" | "headings"
	Items  []extractedItem `json:"items"`
}

func handleRemember(store *Store, embedder *Embedder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in rememberReq
		if err := decodeJSON(r, &in); err != nil {
			writeErr(w, decodeStatus(err), err.Error())
			return
		}
		var ok bool
		if in.ProjectID, ok = requestProject(w, store, in.ProjectID); !ok {
			return
		}
		if in.ProjectID == "" || in.Content == "" {
			writeErr(w, http.StatusBadRequest, "project_id and content are required")
			return
		}

		var sections []Section
		method := "explicit"
		if in.Keypath != "" {
			sections = []Section{{Keypath: NormalizeKeypath(in.Keypath), Content: in.Content}}
		} else {
			sections = ExtractHeadings(in.Content, NormalizeKeypath(in.Root))
			method = "headings"
			if len(sections) == 0 {
				writeErr(w, http.StatusBadRequest,
					"no keypath provided and no ## headings found in content; "+
						"either pass an explicit keypath or include h2+ headings")
				return
			}
		}

		for _, sec := range sections {
			if method == "headings" && slices.Contains(in.DenyKeypaths, sec.Keypath) {
				writeErr(w, http.StatusBadRequest, fmt.Sprintf(
					"%q is an area, not a fact, and nothing was written. Put each fact below a \"### <topic>\" heading, so that it goes to %s.<topic>.",
					sec.Keypath, sec.Keypath))
				return
			}
		}
		meta := WriteMeta{Source: in.Source, Category: in.Category, Topics: in.Topics}
		batch, err := store.WriteBatch(in.ProjectID, sections, meta)
		if err != nil {
			writeErr(w, writeStatus(err), err.Error())
			return
		}
		out := rememberResp{Method: method, Items: make([]extractedItem, len(batch))}
		for i, it := range batch {
			action := classifyWrite(it.Stored, it.Superseded)
			out.Items[i] = extractedItem{
				Keypath:    it.Keypath,
				Action:     action,
				Stored:     memoryRef(it.Stored, false),
				Superseded: memoryRef(it.Superseded, true),
			}
			maybeEmbedContent(store, embedder, in.ProjectID, it.Keypath,
				it.Stored.Content, action != "unchanged")
		}
		writeJSON(w, http.StatusOK, out)
	}
}

// writeStatus maps a store write error to an HTTP status. A refused
// reserved-project write or an unsafe name is the caller's mistake, not a
// server fault.
func writeStatus(err error) int {
	if errors.Is(err, ErrReservedWrite) || errors.Is(err, ErrInvalidName) {
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

// classifyWrite names the outcome of a single write:
// "created"    — no prior version existed
// "superseded" — a new version superseded a distinct prior version
// "unchanged"  — identical content to the current version, nothing written
func classifyWrite(stored, prev *Memory) string {
	if prev == nil {
		return "created"
	}
	if stored != nil && stored.ID == prev.ID {
		return "unchanged"
	}
	return "superseded"
}

type deleteReq struct {
	ProjectID string `json:"project_id"`
	Keypath   string `json:"keypath"`
	Recursive bool   `json:"recursive,omitempty"`
}

type deleteResp struct {
	DeletedCount    int      `json:"deleted_count"`
	DeletedKeypaths []string `json:"deleted_keypaths"`
}

func handleDelete(store *Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in deleteReq
		if err := decodeJSON(r, &in); err != nil {
			writeErr(w, decodeStatus(err), err.Error())
			return
		}
		var ok bool
		if in.ProjectID, ok = requestProject(w, store, in.ProjectID); !ok {
			return
		}
		if in.ProjectID == "" || in.Keypath == "" {
			writeErr(w, http.StatusBadRequest, "project_id and keypath are required")
			return
		}
		if err := checkProjectLive(store, in.ProjectID); err != nil {
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
		kp := NormalizeKeypath(in.Keypath)

		if in.Recursive {
			killed, err := store.DeleteSubtree(in.ProjectID, kp)
			if err != nil {
				writeErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, deleteResp{
				DeletedCount: len(killed), DeletedKeypaths: orEmpty(killed),
			})
			return
		}
		_, _, err := store.Delete(in.ProjectID, kp)
		if err != nil {
			writeErr(w, http.StatusNotFound, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, deleteResp{
			DeletedCount: 1, DeletedKeypaths: []string{kp},
		})
	}
}

type deleteProjectReq struct {
	ProjectID string `json:"project_id"`
}

func handleDeleteProject(store *Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in deleteProjectReq
		if err := decodeJSON(r, &in); err != nil {
			writeErr(w, decodeStatus(err), err.Error())
			return
		}
		// No requestProject: a delete of the id of a joined project must not
		// delete the project that it was joined into.
		in.ProjectID = legacyProject(in.ProjectID)
		if in.ProjectID == "" {
			writeErr(w, http.StatusBadRequest, "project_id required")
			return
		}
		// Count deleted memories for parity with hosted response shape.
		live, _ := store.List(in.ProjectID, "")
		if err := store.DeleteProject(in.ProjectID); err != nil {
			writeErr(w, http.StatusNotFound, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"project_id":    in.ProjectID,
			"deleted_count": len(live),
		})
	}
}

// ---------- read handlers ----------

type searchReq struct {
	Query     string   `json:"query"`
	ProjectID string   `json:"project_id,omitempty"`
	Limit     int      `json:"limit,omitempty"`
	Mode      string   `json:"mode,omitempty"`     // "hybrid" (default) | "fts" | "semantic"
	Category  string   `json:"category,omitempty"` // exact-match filter
	Topics    []string `json:"topics,omitempty"`   // match-any filter
	// KeypathPrefix restricts hits to this keypath or its descendants
	// (dot-boundary). Used to scope a search to one subtree, e.g. a
	// branches.<slug> area.
	KeypathPrefix string `json:"keypath_prefix,omitempty"`
	// Threshold applies to the semantic and hybrid modes. nil (absent) → MEMSTATE_SEMANTIC_THRESHOLD
	// env / defaultThreshold. An explicit value (including 0 or negative) is
	// honoured as-is so callers can accept-all with threshold=0.
	Threshold *float32 `json:"threshold,omitempty"`
	// IncludeContent adds the full content to every hit. Off by default:
	// a hit carries a preview, and the caller reads the keypaths it wants.
	IncludeContent bool `json:"include_content,omitempty"`
	// Rerank applies to the hybrid mode. When the field is absent, the
	// reranker orders the hits if the daemon has one. false keeps the
	// order of rrfFuse. `memstated recall` sends false, because a rerank
	// is too slow for a hook that runs on each prompt. true on a daemon
	// with no reranker gives the order of rrfFuse and the reason in
	// rerank_degraded: a daemon without a reranker refuses no search.
	Rerank *bool `json:"rerank,omitempty"`
}

// searchResult is one hit as the API returns it: the memory's metadata, a
// preview of its content, and the content only when the request set
// include_content.
type searchResult struct {
	ID        int64    `json:"id"`
	ProjectID string   `json:"project_id"`
	Keypath   string   `json:"keypath"`
	Preview   string   `json:"preview"`
	Content   string   `json:"content,omitempty"`
	Source    string   `json:"source,omitempty"`
	Category  string   `json:"category,omitempty"`
	Topics    []string `json:"topics,omitempty"`
	Version   int      `json:"version"`
	CreatedAt int64    `json:"created_at"`
	Score     *float32 `json:"score,omitempty"`
	Sources   []string `json:"sources,omitempty"`
	// RerankScore is set on a hybrid hit that the reranker read.
	RerankScore *float32 `json:"rerank_score,omitempty"`
}

func newSearchResult(m *Memory, full bool) searchResult {
	r := searchResult{
		ID: m.ID, ProjectID: m.ProjectID, Keypath: m.Keypath,
		Preview: previewWords(m.Content, previewWordCount),
		Source:  m.Source, Category: m.Category, Topics: m.Topics,
		Version: m.Version, CreatedAt: m.CreatedAt,
	}
	if full {
		r.Content = m.Content
	}
	return r
}

// The three converters return an empty slice, never nil, so the JSON is
// always an array.
func ftsResults(ms []*Memory, full bool) []searchResult {
	out := make([]searchResult, 0, len(ms))
	for _, m := range ms {
		out = append(out, newSearchResult(m, full))
	}
	return out
}

func semanticResults(hs []*SemanticHit, full bool) []searchResult {
	out := make([]searchResult, 0, len(hs))
	for _, h := range hs {
		r := newSearchResult(h.Memory, full)
		score := h.Score
		r.Score = &score
		out = append(out, r)
	}
	return out
}

func hybridResults(hs []*HybridHit, full bool) []searchResult {
	out := make([]searchResult, 0, len(hs))
	for _, h := range hs {
		r := newSearchResult(h.Memory, full)
		score := h.Score
		r.Score = &score
		r.Sources = h.Sources
		r.RerankScore = h.RerankScore
		out = append(out, r)
	}
	return out
}

func handleSearch(store *Store, embedder *Embedder, reranker *Reranker) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in searchReq
		if err := decodeJSON(r, &in); err != nil {
			writeErr(w, decodeStatus(err), err.Error())
			return
		}
		var ok bool
		if in.ProjectID, ok = requestProject(w, store, in.ProjectID); !ok {
			return
		}
		if in.Query == "" {
			writeErr(w, http.StatusBadRequest, "query required")
			return
		}
		if in.ProjectID != "" {
			if err := checkProjectLive(store, in.ProjectID); err != nil {
				writeErr(w, http.StatusConflict, err.Error())
				return
			}
		}

		mode := in.Mode
		if mode == "" {
			mode = "hybrid"
		}
		filter := SearchFilter{
			Category:      in.Category,
			Topics:        in.Topics,
			KeypathPrefix: NormalizeKeypath(in.KeypathPrefix),
		}
		threshold := envThreshold()
		if in.Threshold != nil {
			threshold = *in.Threshold
		}
		if in.Rerank != nil && *in.Rerank && mode != "hybrid" {
			writeErr(w, http.StatusBadRequest, "rerank applies to the hybrid mode only")
			return
		}
		switch mode {
		case "hybrid":
			out, status, err := hybridSearch(r.Context(), store, embedder, reranker, in, filter, threshold)
			if err != nil {
				writeErr(w, status, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, out)
		case "fts":
			hits, err := store.Search(in.ProjectID, in.Query, filter, in.Limit)
			if err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"mode":        "fts",
				"query":       in.Query,
				"results":     ftsResults(hits, in.IncludeContent),
				"total_found": len(hits),
			})
		case "semantic":
			if embedder == nil {
				writeErr(w, http.StatusServiceUnavailable,
					"semantic search disabled (no embedder configured)")
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), embedder.timeout())
			defer cancel()
			qvec, err := embedder.EmbedQuery(ctx, in.Query)
			if err != nil {
				writeErr(w, http.StatusBadGateway,
					fmt.Sprintf("embed query: %v", err))
				return
			}
			hits, err := store.SemanticSearch(in.ProjectID, qvec, embedder.Model, threshold, filter, in.Limit)
			if err != nil {
				status := http.StatusInternalServerError
				var vse *vectorSizeError
				if errors.As(err, &vse) {
					status = http.StatusConflict
				}
				writeErr(w, status, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"mode":        "semantic",
				"model":       embedder.Model,
				"threshold":   threshold,
				"query":       in.Query,
				"results":     semanticResults(hits, in.IncludeContent),
				"total_found": len(hits),
			})
		default:
			writeErr(w, http.StatusBadRequest,
				fmt.Sprintf("unknown mode %q (expected hybrid|fts|semantic)", mode))
		}
	}
}

// hybridSearch runs the FTS side with OR semantics and the semantic side
// with the cosine threshold, then fuses both rankings with rrfFuse. When
// the embedder is nil or the query embedding fails, the FTS results are
// returned alone and the response carries a "degraded" reason, so a search
// never fails because Ollama is down. The returned status is only used when
// err is non-nil.
func hybridSearch(ctx context.Context, store *Store, embedder *Embedder, reranker *Reranker, in searchReq, filter SearchFilter, threshold float32) (map[string]any, int, error) {
	limit := in.Limit
	if limit <= 0 {
		limit = defaultSearchLimit
	}
	// Each side hands more candidates to the fuser than the caller asked
	// for, so a hit that ranks low on one side but high on the other still
	// surfaces.
	pool := max(3*limit, 30)
	fts, err := store.SearchAny(in.ProjectID, in.Query, filter, pool)
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	out := map[string]any{
		"mode":  "hybrid",
		"query": in.Query,
	}
	var sem []*SemanticHit
	if embedder == nil {
		out["degraded"] = "semantic unavailable: no embedder configured"
	} else {
		ctx, cancel := context.WithTimeout(ctx, embedder.timeout())
		defer cancel()
		qvec, err := embedder.EmbedQuery(ctx, in.Query)
		if err != nil {
			out["degraded"] = fmt.Sprintf("semantic unavailable: embed query: %v", err)
		} else {
			sem, err = store.SemanticSearch(in.ProjectID, qvec, embedder.Model, threshold, filter, pool)
			var vse *vectorSizeError
			switch {
			case errors.As(err, &vse):
				out["degraded"] = "semantic unavailable: " + err.Error()
			case err != nil:
				return nil, http.StatusInternalServerError, err
			default:
				out["model"] = embedder.Model
				out["threshold"] = threshold
			}
		}
	}
	// The reranker reads more hits than the caller asked for, so a hit
	// that the fusion put low can still come first.
	rerank := reranker != nil && (in.Rerank == nil || *in.Rerank)
	if reranker == nil && in.Rerank != nil && *in.Rerank {
		out["rerank_degraded"] = noRerankerNote
	}
	fuseLimit := limit
	if rerank {
		fuseLimit = max(limit, rerankMaxDocs)
	}
	hits := rrfFuse(fts, sem, fuseLimit)
	if rerank && len(hits) > 0 {
		docs := make([]string, min(len(hits), rerankMaxDocs))
		for i := range docs {
			docs[i] = rerankDoc(hits[i].Memory, in.Query)
		}
		rctx, cancel := context.WithTimeout(ctx, reranker.timeout())
		scores, err := reranker.Rerank(rctx, in.Query, docs)
		cancel()
		if err != nil {
			// The search still answers, in the order of rrfFuse.
			out["rerank_degraded"] = fmt.Sprintf("rerank unavailable: %v", err)
		} else {
			hits = applyRerank(hits, scores)
			out["reranker"] = reranker.Model
		}
	}
	if len(hits) > limit {
		hits = hits[:limit]
	}
	out["results"] = hybridResults(hits, in.IncludeContent)
	out["total_found"] = len(hits)
	return out, http.StatusOK, nil
}

type historyReq struct {
	ProjectID string `json:"project_id,omitempty"`
	Keypath   string `json:"keypath,omitempty"`
	MemoryID  int64  `json:"memory_id,omitempty"`
}

func handleHistory(store *Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in historyReq
		if err := decodeJSON(r, &in); err != nil {
			writeErr(w, decodeStatus(err), err.Error())
			return
		}
		var ok bool
		if in.ProjectID, ok = requestProject(w, store, in.ProjectID); !ok {
			return
		}
		var versions []*Memory

		switch {
		case in.MemoryID != 0:
			m, err := store.GetByID(in.MemoryID)
			if err != nil {
				writeErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			if m == nil {
				writeErr(w, http.StatusNotFound, "memory not found")
				return
			}
			versions, err = store.History(m.ProjectID, m.Keypath)
			if err != nil {
				writeErr(w, http.StatusInternalServerError, err.Error())
				return
			}
		case in.ProjectID != "" && in.Keypath != "":
			var err error
			versions, err = store.History(in.ProjectID, NormalizeKeypath(in.Keypath))
			if err != nil {
				writeErr(w, http.StatusInternalServerError, err.Error())
				return
			}
		default:
			writeErr(w, http.StatusBadRequest,
				"provide memory_id OR (project_id AND keypath)")
			return
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"versions":       orEmpty(versions),
			"total_versions": len(versions),
		})
	}
}

type keypathsReq struct {
	ProjectID string `json:"project_id"`
	Keypath   string `json:"keypath,omitempty"`
	// Recursive false gives the one memory at Keypath, and not the
	// memories below it. Absent means true: clients from before
	// 2026-11-19 do not send the field or expect the subtree.
	Recursive      *bool `json:"recursive,omitempty"`
	IncludeContent bool  `json:"include_content,omitempty"`
	// MaxContentBytes is the read guard. A read of more than one memory
	// whose content is above this size answers with a preview per memory.
	// Zero means no limit: the CLI and older clients send none. The MCP
	// proxy sends its budget, because a read of all "decisions" of one
	// project put 29 KB into the context of a model (2026-11).
	MaxContentBytes int `json:"max_content_bytes,omitempty"`
}

// memoryPreview stands for one memory in a read that is above its content
// limit: the reference of the memory with a preview, and the size of the
// content that the read left out.
type memoryPreview struct {
	MemoryRef
	ContentBytes int `json:"content_bytes"`
}

// overContentLimit reports the content size of a read and whether the read
// must answer with previews. One memory always reads in full, so each fact
// stays readable whatever its size.
func overContentLimit(list []*Memory, limit int) (total int, over bool) {
	for _, m := range list {
		total += len(m.Content)
	}
	return total, limit > 0 && len(list) > 1 && total > limit
}

func handleKeypaths(store *Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in keypathsReq
		if err := decodeJSON(r, &in); err != nil {
			writeErr(w, decodeStatus(err), err.Error())
			return
		}
		var ok bool
		if in.ProjectID, ok = requestProject(w, store, in.ProjectID); !ok {
			return
		}
		if in.ProjectID == "" {
			writeErr(w, http.StatusBadRequest, "project_id required")
			return
		}
		if in.MaxContentBytes < 0 {
			writeErr(w, http.StatusBadRequest, "max_content_bytes must not be negative")
			return
		}
		if err := checkProjectLive(store, in.ProjectID); err != nil {
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
		list, err := store.List(in.ProjectID, NormalizeKeypath(in.Keypath))
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if in.Recursive != nil && !*in.Recursive && in.Keypath != "" {
			exact := NormalizeKeypath(in.Keypath)
			list = slices.DeleteFunc(list, func(m *Memory) bool { return m.Keypath != exact })
		}
		// Strip content when not requested, to match hosted behavior.
		if !in.IncludeContent {
			for _, m := range list {
				m.Content = ""
			}
		}
		resp := map[string]any{
			"memories":    orEmpty(list),
			"total_count": len(list),
		}
		if total, over := overContentLimit(list, in.MaxContentBytes); in.IncludeContent && over {
			previews := make([]memoryPreview, len(list))
			for i, m := range list {
				previews[i] = memoryPreview{MemoryRef: *memoryRef(m, true), ContentBytes: len(m.Content)}
			}
			resp["memories"] = previews
			resp["truncated"] = true
			resp["note"] = fmt.Sprintf(
				"%d memories hold %d bytes of content, above the limit of %d. "+
					"Each carries a preview. Read the keypaths that you need. "+
					"A keypath that has keypaths below it reads alone with recursive=false.",
				len(list), total, in.MaxContentBytes)
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleTree(store *Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		pid, ok := requestProject(w, store, r.URL.Query().Get("project_id"))
		if !ok {
			return
		}
		if pid == "" {
			writeErr(w, http.StatusBadRequest, "project_id required")
			return
		}
		if err := checkProjectLive(store, pid); err != nil {
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
		tree, err := store.Tree(pid)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		// Flatten top-level children into "domains" for hosted-shape parity.
		domains := tree.Children
		total := 0
		countValues(tree, &total)
		writeJSON(w, http.StatusOK, map[string]any{
			"project_id":     pid,
			"domains":        orEmpty(domains),
			"total_memories": total,
		})
	}
}

func countValues(n *TreeNode, total *int) {
	if n.HasValue {
		*total++
	}
	for _, c := range n.Children {
		countValues(c, total)
	}
}

func handleProjects(store *Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ps, err := store.ListProjects()
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		joined, err := store.JoinedAliases()
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		ps = append(ps, joined...)
		slices.SortFunc(ps, func(a, b *Project) int { return strings.Compare(a.ID, b.ID) })
		writeJSON(w, http.StatusOK, map[string]any{"projects": orEmpty(ps)})
	}
}

func handleMemoryByID(store *Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw := r.PathValue("id")
		id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "id must be integer")
			return
		}
		m, err := store.GetByID(id)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if m == nil {
			writeErr(w, http.StatusNotFound, "memory not found")
			return
		}
		writeJSON(w, http.StatusOK, m)
	}
}
