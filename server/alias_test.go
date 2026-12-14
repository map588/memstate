package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// callRouter sends one request to a router with no network and decodes
// the reply.
func callRouter(t fatalT, h http.Handler, method, path string, body any) (int, any) {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, "/api/v1"+path, rd)
	req.Host = "127.0.0.1" // requestGuard refuses a name with a dot
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// withoutTimes removes each field that holds a time, so the replies of two
// stores that did the same work at other times compare equal.
func withoutTimes(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, e := range x {
			if strings.HasSuffix(k, "_at") || k == "updated" {
				continue
			}
			out[k] = withoutTimes(e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = withoutTimes(e)
		}
		return out
	}
	return v
}

// joinAll joins src into dst and keeps the version of DST for each
// conflict.
func joinAll(t fatalT, s *Store, src, dst string) {
	t.Helper()
	plan, err := s.PlanJoin(src, dst)
	if err != nil {
		t.Fatal(err)
	}
	res := map[string]joinResolution{}
	for _, c := range plan.Conflicts {
		res[c.Keypath] = joinResolution{Pick: pickDst}
	}
	if _, err := s.Join(plan, res); err != nil {
		t.Fatal(err)
	}
}

// After "memstate join src dst" a request that names src is the request
// that names dst (user decision 2026-12-13): the same replies, the same
// store, and src stays deleted with no new row. The two stores do the same
// work; one names src and the other names dst.
func TestJoinedProjectIsAnAliasProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		kpGen := rapid.SampledFrom([]string{"notes.a", "notes.b", "decisions.c", "todo.d"})
		wordGen := rapid.SampledFrom([]string{"alpha", "beta", "gamma"})
		type op struct {
			method, path string
			body         func(project string) any
		}
		ops := rapid.SliceOfN(rapid.Custom(func(rt *rapid.T) op {
			kp, word := kpGen.Draw(rt, "kp"), wordGen.Draw(rt, "word")
			switch rapid.IntRange(0, 6).Draw(rt, "kind") {
			case 0:
				return op{"POST", "/memories/store", func(p string) any {
					return map[string]any{"project_id": p, "keypath": kp, "content": word + " fact"}
				}}
			case 1:
				return op{"POST", "/memories/remember", func(p string) any {
					return map[string]any{"project_id": p, "content": "## " + word + "\n" + word + " text"}
				}}
			case 2:
				return op{"POST", "/memories/delete", func(p string) any {
					return map[string]any{"project_id": p, "keypath": kp}
				}}
			case 3:
				return op{"POST", "/keypaths", func(p string) any {
					return map[string]any{"project_id": p, "keypath": kp}
				}}
			case 4:
				return op{"POST", "/memories/search", func(p string) any {
					return map[string]any{"project_id": p, "query": word, "mode": "fts"}
				}}
			case 5:
				return op{"POST", "/memories/history", func(p string) any {
					return map[string]any{"project_id": p, "keypath": kp}
				}}
			default:
				return op{"GET", "/tree?project_id=", nil}
			}
		}), 1, 10).Draw(rt, "ops")

		setup := func() (*Store, http.Handler) {
			s := newTestStore(t)
			writeOps(rt, s, "dst", [][2]string{{"notes.a", "dst alpha"}, {"keep.me", "dst"}})
			writeOps(rt, s, "src", [][2]string{{"notes.a", "src alpha"}, {"notes.b", "src beta"}})
			joinAll(rt, s, "src", "dst")
			return s, newRouter(s, nil, nil, nil)
		}
		sSrc, hSrc := setup()
		sDst, hDst := setup()
		srcRows := chainsOf(rt, sSrc, "src")
		for i, o := range ops {
			send := func(h http.Handler, p string) (int, any) {
				if o.body == nil {
					return callRouter(rt, h, o.method, o.path+p, nil)
				}
				return callRouter(rt, h, o.method, o.path, o.body(p))
			}
			c1, r1 := send(hSrc, "src")
			c2, r2 := send(hDst, "dst")
			if c1 != c2 || !reflect.DeepEqual(withoutTimes(r1), withoutTimes(r2)) {
				rt.Fatalf("op %d %s %s: naming src gave %d %v, naming dst gave %d %v", i, o.method, o.path, c1, r1, c2, r2)
			}
		}
		strip := func(m map[string][]ExportMemory) map[string][]ExportMemory {
			for _, chain := range m {
				for i := range chain {
					chain[i].CreatedAt = 0
				}
			}
			return m
		}
		if a, b := strip(chainsOf(rt, sSrc, "dst")), strip(chainsOf(rt, sDst, "dst")); !reflect.DeepEqual(a, b) {
			rt.Fatalf("dst differs:\n%v\n%v", a, b)
		}
		if after := chainsOf(rt, sSrc, "src"); !reflect.DeepEqual(after, srcRows) {
			rt.Fatalf("a request for src changed src:\n%v\n%v", srcRows, after)
		}
		if del, err := sSrc.ProjectDeleted("src"); err != nil || !del {
			rt.Fatalf("src was revived: %v %v", del, err)
		}
	})
}

func TestJoinedProjectAlias(t *testing.T) {
	db := filepath.Join(t.TempDir(), "t.db")
	s, err := OpenStore(db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	h := newRouter(s, nil, nil, nil)
	writeOps(t, s, "a", [][2]string{{"notes.a", "from a"}})
	writeOps(t, s, "b", [][2]string{{"notes.b", "from b"}})
	writeOps(t, s, "c", [][2]string{{"notes.c", "from c"}})
	joinAll(t, s, "a", "b")
	joinAll(t, s, "b", "c")

	t.Run("a chain of joins ends at the live project", func(t *testing.T) {
		for _, id := range []string{"a", "b", "c", "other"} {
			want := map[string]string{"a": "c", "b": "c", "c": "c", "other": "other"}[id]
			if got, err := s.ProjectAlias(id); err != nil || got != want {
				t.Errorf("ProjectAlias(%s) = %q, %v; want %q", id, got, err, want)
			}
		}
	})

	t.Run("projects lists each joined id with its project", func(t *testing.T) {
		code, out := callRouter(t, h, "GET", "/projects", nil)
		if code != 200 {
			t.Fatalf("HTTP %d %v", code, out)
		}
		got := map[string]string{}
		for _, p := range out.(map[string]any)["projects"].([]any) {
			m := p.(map[string]any)
			into, _ := m["joined_into"].(string)
			got[m["id"].(string)] = into
		}
		if want := map[string]string{"a": "c", "b": "c", "c": ""}; !reflect.DeepEqual(got, want) {
			t.Fatalf("projects: %v, want %v", got, want)
		}
	})

	t.Run("a delete of the joined id leaves the project of the join", func(t *testing.T) {
		callRouter(t, h, "POST", "/projects/delete", map[string]any{"project_id": "a"})
		if del, err := s.ProjectDeleted("c"); err != nil || del {
			t.Fatalf("c deleted: %v %v", del, err)
		}
		if got := len(chainsOf(t, s, "c")); got != 3 {
			t.Fatalf("c holds %d keypaths, want 3", got)
		}
	})

	t.Run("the CLI reads the project of the join", func(t *testing.T) {
		st, project, err := openCLIStore(cliOpts{db: db}, "a")
		if err != nil {
			t.Fatal(err)
		}
		st.Close()
		if project != "c" {
			t.Fatalf("openCLIStore read %q, want c", project)
		}
	})

	t.Run("a project that an import revived is its own project again", func(t *testing.T) {
		writeOps(t, s, "a", [][2]string{{"notes.new", "imported"}})
		if got, err := s.ProjectAlias("a"); err != nil || got != "a" {
			t.Fatalf("ProjectAlias(a) = %q, %v; want a", got, err)
		}
		_, out := callRouter(t, h, "GET", "/projects", nil)
		for _, p := range out.(map[string]any)["projects"].([]any) {
			m := p.(map[string]any)
			if m["id"] == "a" && m["joined_into"] != nil {
				t.Fatalf("a live project is listed as joined: %v", m)
			}
		}
	})
}
