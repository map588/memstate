package main

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCosine(t *testing.T) {
	cases := []struct {
		a, b  []float32
		want  float32
		label string
	}{
		{[]float32{1, 0, 0}, []float32{1, 0, 0}, 1.0, "identical"},
		{[]float32{1, 0, 0}, []float32{-1, 0, 0}, -1.0, "opposite"},
		{[]float32{1, 0, 0}, []float32{0, 1, 0}, 0.0, "orthogonal"},
		{[]float32{3, 4}, []float32{6, 8}, 1.0, "collinear different mag"},
		{[]float32{1}, []float32{1, 2}, 0.0, "mismatch returns 0"},
		{[]float32{0, 0}, []float32{1, 1}, 0.0, "zero magnitude returns 0"},
	}
	for _, c := range cases {
		got := cosine(c.a, c.b)
		if math.Abs(float64(got-c.want)) > 1e-5 {
			t.Errorf("cosine(%v,%v) %s: got %v want %v", c.a, c.b, c.label, got, c.want)
		}
	}
}

func TestPackUnpackVector(t *testing.T) {
	v := []float32{0.1, -2.5, 3.14, 0, 1e-10}
	blob := packVector(v)
	if len(blob) != len(v)*4 {
		t.Fatalf("pack size %d want %d", len(blob), len(v)*4)
	}
	back, err := unpackVector(blob)
	if err != nil {
		t.Fatalf("unpack: %v", err)
	}
	if len(back) != len(v) {
		t.Fatalf("roundtrip len: %d want %d", len(back), len(v))
	}
	for i := range v {
		if back[i] != v[i] {
			t.Errorf("element %d: got %v want %v", i, back[i], v[i])
		}
	}
}

// mockOllama returns a deterministic vector derived from the prompt — each
// distinct prompt produces a distinct unit vector, and the same prompt twice
// produces the same vector. Good enough to exercise write-embed + search.
func mockOllama(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/embeddings" {
			http.NotFound(w, r)
			return
		}
		var in struct{ Model, Prompt string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		// 8-dim vector seeded by prompt content.
		vec := make([]float32, 8)
		for i, ch := range in.Prompt {
			vec[i%8] += float32(ch) / 1000.0
		}
		// Normalize to unit length so cosine behaves like dot product.
		var mag float32
		for _, f := range vec {
			mag += f * f
		}
		mag = float32(math.Sqrt(float64(mag)))
		if mag > 0 {
			for i := range vec {
				vec[i] /= mag
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embedding": vec})
	}))
}

func newTestEmbedder(t *testing.T, ollama *httptest.Server) *Embedder {
	t.Helper()
	return &Embedder{
		URL:    ollama.URL,
		Model:  "mock",
		Client: &http.Client{Timeout: 2 * time.Second},
		// No throttle in tests — we want every goroutine error visible.
		errorLogCool: 0,
	}
}

func TestEmbedderRoundtrip(t *testing.T) {
	ollama := mockOllama(t)
	defer ollama.Close()
	e := newTestEmbedder(t, ollama)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	v, err := e.Embed(ctx, "auth.provider")
	if err != nil {
		t.Fatalf("embed: %v", err)
	}
	if len(v) != 8 {
		t.Fatalf("vec len %d want 8", len(v))
	}
}

func TestHTTPEmbedOnWriteAndSemanticSearch(t *testing.T) {
	ollama := mockOllama(t)
	defer ollama.Close()
	embedder := newTestEmbedder(t, ollama)
	ts := newTestServerWithEmbedder(t, embedder)

	// Seed three keypaths with distinct topics so the mock produces distinct vectors.
	for _, c := range []string{
		"## Authentication provider\n\nUsing SuperTokens.\n",
		"## Database engine\n\nPostgres 15.\n",
		"## Cache layer\n\nRedis cluster.\n",
	} {
		code, body := postJSON(t, ts.URL+"/api/v1/memories/remember", map[string]any{
			"project_id": "my_app",
			"content":    c,
		})
		if code != 200 {
			t.Fatalf("remember failed %d: %+v (content=%q)", code, body, c)
		}
	}

	// Deterministic: block until all fire-and-forget goroutines finish.
	embedder.WaitForPending()

	// Vectors are computed from CONTENT. Query == an existing section's
	// content → identical mock-vector → cosine==1, i.e. the top hit MUST be
	// the keypath holding that content. This tests the "query finds its
	// matching content" property without depending on the mock's arithmetic
	// for similar strings.
	_, body := postJSON(t, ts.URL+"/api/v1/memories/search", map[string]any{
		"project_id": "my_app",
		"query":      "Postgres 15.",
		"mode":       "semantic",
		"threshold":  0.0,
		"limit":      10,
	})
	if body["mode"] != "semantic" {
		t.Fatalf("want semantic mode, got %+v", body["mode"])
	}
	results, _ := body["results"].([]any)
	if len(results) != 3 {
		t.Fatalf("want 3 embedded keypaths in hits, got %d: %+v", len(results), results)
	}
	top := results[0].(map[string]any)
	if top["keypath"] != "database_engine" {
		t.Fatalf("identical-content query must rank database_engine first, got %v: %+v",
			top["keypath"], top)
	}
	if top["score"].(float64) < 0.999 {
		t.Fatalf("identical-content similarity should be ~1.0, got %v", top["score"])
	}
}

func TestEmbedContentReEmbedOnChangeAndDeleteOnTombstone(t *testing.T) {
	ollama := mockOllama(t)
	defer ollama.Close()
	embedder := newTestEmbedder(t, ollama)
	store := newTestStore(t)
	ts := httptest.NewServer(newRouter(store, nil, embedder, nil))
	t.Cleanup(ts.Close)

	write := func(content string) {
		code, body := postJSON(t, ts.URL+"/api/v1/memories/store", map[string]any{
			"project_id": "p", "keypath": "k", "content": content,
		})
		if code != 200 {
			t.Fatalf("store: %d %+v", code, body)
		}
		embedder.WaitForPending()
	}

	vector := func() []byte {
		var blob []byte
		err := store.db.QueryRow(
			`SELECT vector FROM keypath_embeddings WHERE project_id='p' AND keypath='k'`,
		).Scan(&blob)
		if err != nil {
			t.Fatalf("read vector: %v", err)
		}
		return blob
	}

	write("first content")
	v1 := vector()

	// Superseding write must re-embed from the new content.
	write("second content entirely different")
	v2 := vector()
	if bytes.Equal(v1, v2) {
		t.Fatal("vector not recomputed after content change")
	}

	// Tombstone must remove the embedding row entirely.
	postJSON(t, ts.URL+"/api/v1/memories/delete", map[string]any{
		"project_id": "p", "keypath": "k",
	})
	has, err := store.HasKeypathEmbedding("p", "k", "mock")
	if err != nil {
		t.Fatalf("has: %v", err)
	}
	if has {
		t.Fatal("embedding row should be deleted on tombstone")
	}
}

func TestEmbedHealsMissingVectorOnUnchangedWrite(t *testing.T) {
	ollama := mockOllama(t)
	defer ollama.Close()
	embedder := newTestEmbedder(t, ollama)

	// First write goes through a server whose embedder is unreachable, so no
	// vector lands.
	deadEmbedder := &Embedder{
		URL:          "http://127.0.0.1:1",
		Model:        "mock",
		Client:       &http.Client{Timeout: 50 * time.Millisecond},
		errorLogCool: time.Hour,
	}
	store := newTestStore(t)
	tsDead := httptest.NewServer(newRouter(store, nil, deadEmbedder, nil))
	postJSON(t, tsDead.URL+"/api/v1/memories/store", map[string]any{
		"project_id": "p", "keypath": "k", "content": "v",
	})
	deadEmbedder.WaitForPending()
	tsDead.Close()

	// Same store, healthy embedder, identical content: action=unchanged but
	// the missing vector must be healed.
	ts := httptest.NewServer(newRouter(store, nil, embedder, nil))
	t.Cleanup(ts.Close)
	code, body := postJSON(t, ts.URL+"/api/v1/memories/store", map[string]any{
		"project_id": "p", "keypath": "k", "content": "v",
	})
	if code != 200 || body["action"] != "unchanged" {
		t.Fatalf("expected unchanged rewrite: %d %+v", code, body)
	}
	embedder.WaitForPending()

	has, err := store.HasKeypathEmbedding("p", "k", "mock")
	if err != nil || !has {
		t.Fatalf("unchanged write should heal missing embedding: has=%v err=%v", has, err)
	}
}

func TestEmbedderQueryAndDocumentText(t *testing.T) {
	cases := []struct {
		model, query, doc string
	}{
		{"nomic-embed-text", "search_query: q", "search_document: d"},
		{"nomic-embed-text-v2", "search_query: q", "search_document: d"},
		{"qwen3-embedding", qwenQueryInstruct + "q", "d"},
		{"qwen3-embedding:4b", qwenQueryInstruct + "q", "d"},
		{"mxbai-embed-large", "q", "d"},
	}
	for _, c := range cases {
		e := &Embedder{Model: c.model}
		if got := e.queryText("q"); got != c.query {
			t.Errorf("%s query: got %q want %q", c.model, got, c.query)
		}
		if got := e.documentText("d"); got != c.doc {
			t.Errorf("%s document: got %q want %q", c.model, got, c.doc)
		}
	}
}

func TestNewEmbedderArgsBeatEnv(t *testing.T) {
	t.Setenv("MEMSTATE_EMBED_MODEL", "env-model")
	t.Setenv("MEMSTATE_EMBEDDING_URL", "http://env:1")
	t.Setenv("MEMSTATE_EMBED_TIMEOUT", "90s")
	if e := NewEmbedder("", "", 0); e.Model != "env-model" || e.URL != "http://env:1" || e.Timeout != 90*time.Second {
		t.Fatalf("env fallback: %+v", e)
	}
	e := NewEmbedder("http://flag:2", "flag-model", 5*time.Second)
	if e.Model != "flag-model" || e.URL != "http://flag:2" || e.Timeout != 5*time.Second || e.Client.Timeout != 5*time.Second {
		t.Fatalf("explicit args must win: %+v", e)
	}
	t.Setenv("MEMSTATE_EMBED_MODEL", "")
	t.Setenv("MEMSTATE_EMBEDDING_URL", "")
	t.Setenv("MEMSTATE_EMBED_TIMEOUT", "")
	if e := NewEmbedder("", "", 0); e.Model != defaultEmbedModel || e.URL != defaultEmbeddingURL || e.Timeout != defaultEmbedTimeout {
		t.Fatalf("defaults: %+v", e)
	}
	t.Setenv("MEMSTATE_EMBED_TIMEOUT", "garbage")
	if e := NewEmbedder("", "", 0); e.Timeout != defaultEmbedTimeout {
		t.Fatalf("bad env timeout must fall back to default: %+v", e)
	}
	if (&Embedder{}).timeout() != defaultEmbedTimeout {
		t.Fatal("zero-value Embedder must use the default timeout")
	}
}

func TestRebuildAndPruneEmbeddings(t *testing.T) {
	ollama := mockOllama(t)
	defer ollama.Close()
	store := newTestStore(t)
	_, _, _ = store.Write("p", "a", "alpha content", WriteMeta{}, false)
	_, _, _ = store.Write("p", "b", "bravo content", WriteMeta{}, false)

	// A stale vector under the current model name: rebuild must replace it.
	stale := packVector([]float32{1, 0, 0, 0, 0, 0, 0, 0})
	if err := store.UpsertKeypathEmbedding("p", "a", "mock", 8, stale); err != nil {
		t.Fatal(err)
	}
	// A vector under another model name: rebuild must leave it alone.
	if err := store.UpsertKeypathEmbedding("p", "a", "old-model", 3, packVector([]float32{1, 1, 1})); err != nil {
		t.Fatal(err)
	}

	emb := newTestEmbedder(t, ollama)
	var progress bytes.Buffer
	dropped, done, skipped, err := emb.Rebuild(store, &progress)
	if err != nil || dropped != 1 || done != 2 || skipped != 0 {
		t.Fatalf("rebuild: dropped=%d done=%d skipped=%d err=%v", dropped, done, skipped, err)
	}
	if !strings.Contains(progress.String(), "[2/2] p/b") {
		t.Fatalf("progress output: %q", progress.String())
	}
	rows, err := store.ListKeypathEmbeddings("p", "mock")
	if err != nil || len(rows) != 2 {
		t.Fatalf("mock rows after rebuild: %d %v", len(rows), err)
	}
	for _, r := range rows {
		if r.Keypath == "a" && cosine(r.Vector, []float32{1, 0, 0, 0, 0, 0, 0, 0}) > 0.999 {
			t.Fatal("rebuild kept the stale vector for p/a")
		}
	}

	stats, err := store.EmbeddingModelStats()
	if err != nil {
		t.Fatal(err)
	}
	want := []EmbeddingModelStat{{"mock", 2, 8, 8, 64}, {"old-model", 1, 3, 3, 12}}
	if len(stats) != 2 || stats[0] != want[0] || stats[1] != want[1] {
		t.Fatalf("stats: got %+v want %+v", stats, want)
	}

	n, err := store.DeleteEmbeddingsExcept("mock")
	if err != nil || n != 1 {
		t.Fatalf("prune: n=%d err=%v", n, err)
	}
	stats, _ = store.EmbeddingModelStats()
	if len(stats) != 1 || stats[0].Model != "mock" {
		t.Fatalf("stats after prune: %+v", stats)
	}
}

func TestMigrationWipesForeignEmbedSource(t *testing.T) {
	dir := t.TempDir()
	dbPath := dir + "/m.db"
	s, err := OpenStore(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := s.UpsertKeypathEmbedding("p", "k", "mock", 2, packVector([]float32{1, 0})); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	// Simulate a DB written under a different embedding scheme.
	if _, err := s.db.Exec(`UPDATE meta SET value='keypath' WHERE key='embed_source'`); err != nil {
		t.Fatalf("update meta: %v", err)
	}
	s.Close()

	s2, err := OpenStore(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()
	has, err := s2.HasKeypathEmbedding("p", "k", "mock")
	if err != nil {
		t.Fatalf("has: %v", err)
	}
	if has {
		t.Fatal("vectors from a different embed_source must be wiped on open")
	}
	var src string
	if err := s2.db.QueryRow(`SELECT value FROM meta WHERE key='embed_source'`).Scan(&src); err != nil || src != embedSource {
		t.Fatalf("embed_source not stamped: %q err=%v", src, err)
	}
}

func TestHTTPSemanticSearchWithoutEmbedderReturns503(t *testing.T) {
	ts := newTestServer(t) // nil embedder
	postJSON(t, ts.URL+"/api/v1/memories/remember", map[string]any{
		"project_id": "p", "keypath": "x", "content": "v",
	})
	code, body := postJSON(t, ts.URL+"/api/v1/memories/search", map[string]any{
		"project_id": "p", "query": "anything", "mode": "semantic",
	})
	if code != 503 {
		t.Fatalf("want 503 without embedder, got %d %+v", code, body)
	}
}

func TestHTTPOllamaDownStillWrites(t *testing.T) {
	// Embedder points at an unreachable address; the daemon must still
	// accept writes and FTS searches.
	embedder := &Embedder{
		URL:          "http://127.0.0.1:1", // guaranteed unreachable
		Model:        "mock",
		Client:       &http.Client{Timeout: 50 * time.Millisecond},
		errorLogCool: time.Hour,
	}
	ts := newTestServerWithEmbedder(t, embedder)

	code, body := postJSON(t, ts.URL+"/api/v1/memories/remember", map[string]any{
		"project_id": "p", "keypath": "auth", "content": "jwt",
	})
	if code != 200 {
		t.Fatalf("write should succeed when Ollama down: %d %+v", code, body)
	}
	// FTS still works.
	_, fts := postJSON(t, ts.URL+"/api/v1/memories/search", map[string]any{
		"project_id": "p", "query": "jwt", "mode": "fts",
	})
	if int(fts["total_found"].(float64)) != 1 {
		t.Fatalf("fts should find the row: %+v", fts)
	}
}

func TestBackfillEmbeddings(t *testing.T) {
	ollama := mockOllama(t)
	defer ollama.Close()
	store := newTestStore(t)

	// Rows written with no embedder: no vectors exist yet.
	_, _, _ = store.Write("p", "a", "alpha content", WriteMeta{}, false)
	_, _, _ = store.Write("p", "b", "bravo content", WriteMeta{}, false)
	_, _, _ = store.Write("p", "dead", "tombstoned content", WriteMeta{}, false)
	_, _, _ = store.Delete("p", "dead")
	_, _, _ = store.Write("gone", "k", "deleted project content", WriteMeta{}, false)
	_ = store.DeleteProject("gone")

	missing, err := store.ListMissingEmbeddings("mock")
	if err != nil {
		t.Fatalf("list missing: %v", err)
	}
	if len(missing) != 2 {
		t.Fatalf("want 2 missing (tombstone + deleted project excluded), got %d: %+v",
			len(missing), missing)
	}

	embedder := newTestEmbedder(t, ollama)
	embedder.BackfillEmbeddings(store)
	embedder.WaitForPending()

	for _, kp := range []string{"a", "b"} {
		has, err := store.HasKeypathEmbedding("p", kp, "mock")
		if err != nil || !has {
			t.Fatalf("backfill missed p/%s: has=%v err=%v", kp, has, err)
		}
	}
	if has, _ := store.HasKeypathEmbedding("p", "dead", "mock"); has {
		t.Fatal("backfill must skip tombstoned keypaths")
	}
	if has, _ := store.HasKeypathEmbedding("gone", "k", "mock"); has {
		t.Fatal("backfill must skip soft-deleted projects")
	}
	if left, _ := store.ListMissingEmbeddings("mock"); len(left) != 0 {
		t.Fatalf("nothing should remain missing: %+v", left)
	}

	// Second run is a no-op (nothing missing) and must not error or hang.
	embedder.BackfillEmbeddings(store)
	embedder.WaitForPending()
}

func TestBackfillAbortsWhenOllamaDown(t *testing.T) {
	store := newTestStore(t)
	_, _, _ = store.Write("p", "a", "content", WriteMeta{}, false)

	dead := &Embedder{
		URL:          "http://127.0.0.1:1",
		Model:        "mock",
		Client:       &http.Client{Timeout: 50 * time.Millisecond},
		errorLogCool: time.Hour,
	}
	dead.BackfillEmbeddings(store)
	dead.WaitForPending() // must return promptly, not spin through timeouts

	if has, _ := store.HasKeypathEmbedding("p", "a", "mock"); has {
		t.Fatal("no vector should exist after failed backfill")
	}
}

func TestEmbedDocumentHalvesOnContextOverflow(t *testing.T) {
	// Mock rejects prompts over 1000 bytes with Ollama's context-length
	// error; EmbedDocument must halve and retry until accepted.
	var accepted string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Model, Prompt string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		if len(in.Prompt) > 1000 {
			w.WriteHeader(500)
			_, _ = w.Write([]byte(`{"error":"the input length exceeds the context length"}`))
			return
		}
		accepted = in.Prompt
		_ = json.NewEncoder(w).Encode(map[string]any{"embedding": []float32{1, 0}})
	}))
	defer srv.Close()

	e := &Embedder{URL: srv.URL, Model: "mock", Client: &http.Client{Timeout: 2 * time.Second}}
	big := strings.Repeat("dense-token-text ", 500) // 8500 bytes
	vec, err := e.EmbedDocument(context.Background(), big)
	if err != nil || len(vec) != 2 {
		t.Fatalf("embed should succeed after halving: vec=%v err=%v", vec, err)
	}
	if len(accepted) == 0 || len(accepted) > 1000 {
		t.Fatalf("accepted prompt should be halved under the limit, got %d bytes", len(accepted))
	}
}

// mockOpenAI serves only POST /v1/embeddings, in the OpenAI shape that the
// llama.cpp server uses. An input longer than maxBytes (when maxBytes > 0)
// gets the llama.cpp error for input over the batch size. Each embedded
// input is appended to accepted.
func mockOpenAI(t *testing.T, maxBytes int, accepted *[]string) *httptest.Server {
	t.Helper()
	return mockOpenAIOverflow(t, maxBytes, 500, llamaBatchOverflow, accepted)
}

// Two errors of the llama.cpp server for an input that is too long. The
// first is for input over the physical batch size. The second is for input
// over the context window (build b11146 and later; the text is from a live
// server on 2026-12-12).
const (
	llamaBatchOverflow   = `{"error":{"code":500,"message":"input (2206 tokens) is too large to process. increase the physical batch size (current batch size: 512)","type":"server_error"}}`
	llamaContextOverflow = `{"error":{"code":400,"message":"request (20002 tokens) exceeds the available context size (8192 tokens), try increasing it","type":"exceed_context_size_error","n_prompt_tokens":20002,"n_ctx":8192}}`
)

// mockOpenAIOverflow is mockOpenAI with the status and the body that it
// sends for an input longer than maxBytes.
func mockOpenAIOverflow(t *testing.T, maxBytes, status int, body string, accepted *[]string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/embeddings" {
			http.NotFound(w, r)
			return
		}
		var in struct{ Model, Input string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		if maxBytes > 0 && len(in.Input) > maxBytes {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
			return
		}
		*accepted = append(*accepted, in.Input)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"object": "list",
			"model":  in.Model,
			"data":   []map[string]any{{"object": "embedding", "index": 0, "embedding": []float32{0.6, 0.8}}},
		})
	}))
}

func TestEmbedOpenAICompatibleAPI(t *testing.T) {
	// A base URL that ends in /v1 (with or without a slash) selects the
	// OpenAI embeddings API; the nomic query prefix still applies.
	var accepted []string
	srv := mockOpenAI(t, 0, &accepted)
	defer srv.Close()
	for _, base := range []string{srv.URL + "/v1", srv.URL + "/v1/"} {
		e := &Embedder{URL: base, Model: "nomic-embed-text", Client: &http.Client{Timeout: 2 * time.Second}}
		vec, err := e.EmbedQuery(context.Background(), "auth provider")
		if err != nil || len(vec) != 2 || vec[0] != 0.6 || vec[1] != 0.8 {
			t.Fatalf("base %s: vec=%v err=%v", base, vec, err)
		}
	}
	if len(accepted) != 2 || accepted[0] != "search_query: auth provider" || accepted[1] != accepted[0] {
		t.Fatalf("inputs sent: %q", accepted)
	}
}

func TestEmbedDocumentHalvesOnLlamaCppOverflow(t *testing.T) {
	// The llama.cpp server rejects a long input with "is too large to
	// process" (batch size) or "exceeds the available context size"
	// (context window), not with Ollama's "context length". EmbedDocument
	// must halve and retry for each of these messages.
	for _, c := range []struct {
		name   string
		status int
		body   string
	}{
		{"batch size", 500, llamaBatchOverflow},
		{"context size", 400, llamaContextOverflow},
	} {
		t.Run(c.name, func(t *testing.T) {
			var accepted []string
			srv := mockOpenAIOverflow(t, 1000, c.status, c.body, &accepted)
			defer srv.Close()
			e := &Embedder{URL: srv.URL + "/v1", Model: "mock", Client: &http.Client{Timeout: 2 * time.Second}}
			big := strings.Repeat("dense-token-text ", 500) // 8500 bytes
			vec, err := e.EmbedDocument(context.Background(), big)
			if err != nil || len(vec) != 2 {
				t.Fatalf("embed should succeed after halving: vec=%v err=%v", vec, err)
			}
			if len(accepted) != 1 || len(accepted[0]) > 1000 {
				t.Fatalf("want one accepted input under 1000 bytes, got %d: %q", len(accepted), accepted)
			}
		})
	}
}

// The old URL name is still read when the new one is unset; the new one wins.
func TestNewEmbedderOldURLName(t *testing.T) {
	t.Setenv("MEMSTATE_EMBEDDING_URL", "")
	t.Setenv("MEMSTATE_OLLAMA_URL", "http://old:1")
	if e := NewEmbedder("", "", 0); e.URL != "http://old:1" {
		t.Fatalf("old name must still be read: %+v", e)
	}
	t.Setenv("MEMSTATE_EMBEDDING_URL", "http://new:1")
	if e := NewEmbedder("", "", 0); e.URL != "http://new:1" {
		t.Fatalf("new name must win: %+v", e)
	}
}
