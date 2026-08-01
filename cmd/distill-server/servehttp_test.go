package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ruslano69/distill-docs/internal/docmeta"
	"github.com/ruslano69/distill-docs/internal/embed"
	"github.com/ruslano69/distill-docs/internal/knowledge"
	"github.com/ruslano69/distill-docs/internal/truth"
)

// newTestReadServer stands up a store with one published release pointed at by
// stable, and returns an httptest.Server wrapping the HTTP read-server's routes
// (no real listener, no goroutines) so handlers can be exercised directly.
func newTestReadServer(t *testing.T) *httptest.Server {
	t.Helper()
	dir := t.TempDir()
	store, err := truth.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	wl, err := knowledge.Open(store.WriteLogPath())
	if err != nil {
		t.Fatalf("open write-log: %v", err)
	}
	if _, err := knowledge.Add(wl, "Auth spec", "login uses OAuth2 device flow", "spec",
		docmeta.Meta{Author: "ruslan", RoleTags: "backend", SourceVersion: "v1"}.JSON(), nil); err != nil {
		t.Fatalf("add doc: %v", err)
	}
	if _, err := knowledge.Add(wl, "Deploy runbook", "kubectl rollout restart", "spec",
		docmeta.Meta{Author: "ruslan", RoleTags: "ops", SourceVersion: "v1"}.JSON(), nil); err != nil {
		t.Fatalf("add doc: %v", err)
	}
	wl.Close()

	if _, err := store.Publish("2026.07", "first"); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if err := store.SetChannel(truth.ChannelStable, "2026.07"); err != nil {
		t.Fatalf("set channel: %v", err)
	}

	srv := &server{store: store, channel: truth.ChannelStable, poolSize: 4, embc: embed.New("", "")}
	rel, err := srv.openRelease()
	if err != nil {
		t.Fatalf("open release: %v", err)
	}
	srv.cur.Store(rel)
	// Close the release handle so Windows can delete the temp file (an open
	// handle blocks TempDir's RemoveAll cleanup).
	t.Cleanup(func() { rel.db.Close() })

	ts := httptest.NewServer(srv.routes())
	t.Cleanup(ts.Close)
	return ts
}

// getJSON issues a GET and decodes the JSON body into v, returning the status.
func getJSON(t *testing.T, url string, v any) int {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	if v != nil {
		if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
			t.Fatalf("decode %s: %v", url, err)
		}
	}
	return resp.StatusCode
}

func TestHTTPHealthz(t *testing.T) {
	ts := newTestReadServer(t)
	var body map[string]any
	if code := getJSON(t, ts.URL+"/healthz", &body); code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if body["status"] != "ok" {
		t.Errorf("status field = %v, want ok", body["status"])
	}
	if body["release"] != "2026.07" {
		t.Errorf("release = %v, want 2026.07", body["release"])
	}
	if body["channel"] != truth.ChannelStable {
		t.Errorf("channel = %v, want %s", body["channel"], truth.ChannelStable)
	}
}

func TestHTTPSearch(t *testing.T) {
	ts := newTestReadServer(t)
	var results []knowledge.Result
	if code := getJSON(t, ts.URL+"/search?q=OAuth2", &results); code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if len(results) != 1 || results[0].Title != "Auth spec" {
		t.Fatalf("grounding miss: got %d results %+v", len(results), results)
	}
}

// TestHTTPGraph proves the /graph endpoint returns a doc's typed relations from
// the served release (edge seeded on the write-log, carried in by publish).
func TestHTTPGraph(t *testing.T) {
	dir := t.TempDir()
	store, err := truth.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })

	wl, err := knowledge.Open(store.WriteLogPath())
	if err != nil {
		t.Fatal(err)
	}
	knowledge.Add(wl, "Auth v1", "authentication uses api keys", "spec", "{}", nil)   // SPEC-1
	knowledge.Add(wl, "Auth v2", "authentication uses oauth flow", "spec", "{}", nil) // SPEC-2
	tx, _ := wl.Begin()
	knowledge.UpsertTypedEdge(tx, knowledge.Edge{Src: 2, Dst: 1, Weight: 0.9, Kind: "supersedes", Status: "proposed"})
	tx.Commit()
	wl.Close()

	if _, err := store.Publish("2026.07", "first"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetChannel(truth.ChannelStable, "2026.07"); err != nil {
		t.Fatal(err)
	}
	srv := &server{store: store, channel: truth.ChannelStable, poolSize: 4, embc: embed.New("", "")}
	rel, err := srv.openRelease()
	if err != nil {
		t.Fatal(err)
	}
	srv.cur.Store(rel)
	t.Cleanup(func() { rel.db.Close() })
	ts := httptest.NewServer(srv.routes())
	t.Cleanup(ts.Close)

	var g struct {
		Slug      string `json:"slug"`
		Relations []struct {
			Kind, Target, Status string
		} `json:"relations"`
	}
	if code := getJSON(t, ts.URL+"/graph?slug=SPEC-2", &g); code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if g.Slug != "SPEC-2" || len(g.Relations) != 1 {
		t.Fatalf("want SPEC-2 with 1 relation, got %+v", g)
	}
	if g.Relations[0].Kind != "supersedes" || g.Relations[0].Target != "SPEC-1" {
		t.Errorf("relation = %+v, want supersedes→SPEC-1", g.Relations[0])
	}

	// A bad slug is a 400, not a 500.
	if code := getJSON(t, ts.URL+"/graph?slug=notaslug", nil); code != http.StatusBadRequest {
		t.Errorf("malformed slug status = %d, want 400", code)
	}
}

// newSuggestReadServer publishes a release whose corpus is built for vocabulary
// probing: an EN and a RU partition, a term that saturates one partition, and a
// pure-digit token — so /suggest's filtering and partition-relative IDF are
// exercised against a served release, not a write-log.
func newSuggestReadServer(t *testing.T) *httptest.Server {
	t.Helper()
	dir := t.TempDir()
	store, err := truth.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })

	wl, err := knowledge.Open(store.WriteLogPath())
	if err != nil {
		t.Fatal(err)
	}
	docs := []struct{ title, content, typ string }{
		{"Sorting overview", "sortable records sort ascending 374", "reference_en"},
		{"Sorting keys", "sortable records and keys 374", "reference_en"},
		{"Sorting merge", "sortable merge strategy 374", "reference_en"},
		{"Сортировка", "сортировка данных сортируемого набора", "reference_ru"},
		{"Данные", "структура данных и хранение", "reference_ru"},
	}
	for _, d := range docs {
		if _, err := knowledge.Add(wl, d.title, d.content, d.typ, "{}", nil); err != nil {
			t.Fatalf("add %q: %v", d.title, err)
		}
	}
	wl.Close()

	if _, err := store.Publish("2026.07", "first"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetChannel(truth.ChannelStable, "2026.07"); err != nil {
		t.Fatal(err)
	}
	srv := &server{store: store, channel: truth.ChannelStable, poolSize: 4, embc: embed.New("", "")}
	rel, err := srv.openRelease()
	if err != nil {
		t.Fatal(err)
	}
	srv.cur.Store(rel)
	t.Cleanup(func() { rel.db.Close() })
	ts := httptest.NewServer(srv.routes())
	t.Cleanup(ts.Close)
	return ts
}

// TestHTTPSuggest proves the vocabulary survives publish (docs_vocab rides into
// the release via VACUUM INTO) and that the endpoint returns the corpus's real
// terms with document frequency and IDF.
func TestHTTPSuggest(t *testing.T) {
	ts := newSuggestReadServer(t)
	var terms []knowledge.Term
	if code := getJSON(t, ts.URL+"/suggest?prefix=sort", &terms); code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	byTerm := map[string]knowledge.Term{}
	for _, tm := range terms {
		byTerm[tm.Term] = tm
	}
	sortable, ok := byTerm["sortable"]
	if !ok {
		t.Fatalf("released vocabulary lost 'sortable': %+v", terms)
	}
	if sortable.Docs != 3 || !sortable.Weak() {
		t.Errorf("sortable = %+v, want docs=3 and weak (3 of 5 docs)", sortable)
	}
	if asc, ok := byTerm["ascending"]; ok && asc.Weak() {
		t.Errorf("ascending (1 of 5 docs) should be a sharp key, idf=%.2f", asc.IDF)
	}
	// Frequency-ordered, most common first.
	if len(terms) > 1 && terms[0].Count < terms[len(terms)-1].Count {
		t.Errorf("terms are not frequency-ordered: %+v", terms)
	}
}

// TestHTTPSuggestNumbers pins the pure-digit filter: off by default, opt-in via
// ?numbers=true for value lookups.
func TestHTTPSuggestNumbers(t *testing.T) {
	ts := newSuggestReadServer(t)
	var filtered []knowledge.Term
	if code := getJSON(t, ts.URL+"/suggest?prefix=37", &filtered); code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if len(filtered) != 0 {
		t.Errorf("pure-digit tokens should be filtered by default, got %+v", filtered)
	}

	var included []knowledge.Term
	getJSON(t, ts.URL+"/suggest?prefix=37&numbers=true", &included)
	if len(included) != 1 || included[0].Term != "374" {
		t.Errorf("numbers=true should surface 374, got %+v", included)
	}
}

// TestHTTPSuggestRelativeTo proves ?relative_to= recomputes IDF against one
// partition, correcting the dilution a mixed-language release causes.
func TestHTTPSuggestRelativeTo(t *testing.T) {
	ts := newSuggestReadServer(t)
	var global, part []knowledge.Term
	getJSON(t, ts.URL+"/suggest?prefix=данн", &global)
	if code := getJSON(t, ts.URL+"/suggest?prefix=данн&relative_to=reference_ru", &part); code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if len(global) == 0 || len(part) == 0 {
		t.Fatalf("suggest lost 'данных': global=%+v partition=%+v", global, part)
	}
	if part[0].IDF >= global[0].IDF {
		t.Errorf("partition IDF %.2f should be below global %.2f (dilution corrected)", part[0].IDF, global[0].IDF)
	}
	if !part[0].Weak() {
		t.Errorf("данных saturates the RU partition and should read weak there, idf=%.2f", part[0].IDF)
	}

	// An unknown partition is a real error, not a silent empty list.
	if code := getJSON(t, ts.URL+"/suggest?prefix=данн&relative_to=nosuchtype", nil); code == http.StatusOK {
		t.Errorf("unknown partition status = %d, want non-200", code)
	}
}

func TestHTTPSuggestValidation(t *testing.T) {
	ts := newSuggestReadServer(t)
	cases := []struct {
		url  string
		want int
	}{
		{"/suggest", http.StatusBadRequest}, // no prefix
		{"/suggest?prefix=sort&limit=abc", http.StatusBadRequest},
		{"/suggest?prefix=sort&limit=0", http.StatusBadRequest},
		{"/suggest?prefix=sort&limit=99999", http.StatusOK}, // clamped, not rejected
	}
	for _, c := range cases {
		if code := getJSON(t, ts.URL+c.url, nil); code != c.want {
			t.Errorf("GET %s: status = %d, want %d", c.url, code, c.want)
		}
	}
}

func TestHTTPSearchModes(t *testing.T) {
	ts := newTestReadServer(t)
	// fts mode works without an embedder; hybrid degrades to FTS the same way.
	for _, mode := range []string{"fts", "hybrid"} {
		var results []knowledge.Result
		code := getJSON(t, ts.URL+"/search?q=kubectl&mode="+mode, &results)
		if code != http.StatusOK {
			t.Fatalf("mode %s: status = %d, want 200", mode, code)
		}
		if len(results) != 1 || results[0].Title != "Deploy runbook" {
			t.Fatalf("mode %s: grounding miss: %+v", mode, results)
		}
	}
}

func TestHTTPSearchValidation(t *testing.T) {
	ts := newTestReadServer(t)
	cases := []struct {
		url  string
		want int
	}{
		{"/search", http.StatusBadRequest},                // no q
		{"/search?q=x&limit=abc", http.StatusBadRequest},  // bad limit
		{"/search?q=x&limit=0", http.StatusBadRequest},    // limit < 1
		{"/search?q=x&mode=bogus", http.StatusBadRequest}, // unknown mode
		{"/search?q=x&mode=vec", http.StatusBadRequest},   // vec with no embedding/embedder
	}
	for _, c := range cases {
		if code := getJSON(t, ts.URL+c.url, nil); code != c.want {
			t.Errorf("GET %s: status = %d, want %d", c.url, code, c.want)
		}
	}
}

func TestHTTPSearchLimitClamped(t *testing.T) {
	ts := newTestReadServer(t)
	// An over-cap limit must be accepted (clamped), not rejected.
	if code := getJSON(t, ts.URL+"/search?q=spec&limit=99999", nil); code != http.StatusOK {
		t.Fatalf("over-cap limit: status = %d, want 200 (clamped)", code)
	}
}

func TestHTTPRead(t *testing.T) {
	ts := newTestReadServer(t)
	var docs []knowledge.Doc
	if code := getJSON(t, ts.URL+"/read?id=1&context=0", &docs); code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if len(docs) != 1 || docs[0].ID != 1 {
		t.Fatalf("want exactly doc id=1, got %+v", docs)
	}

	if code := getJSON(t, ts.URL+"/read", nil); code != http.StatusBadRequest {
		t.Errorf("read without id: status = %d, want 400", code)
	}
	if code := getJSON(t, ts.URL+"/read?id=notanint", nil); code != http.StatusBadRequest {
		t.Errorf("read with bad id: status = %d, want 400", code)
	}
}

func TestHTTPContext(t *testing.T) {
	ts := newTestReadServer(t)
	var docs []knowledge.Doc
	if code := getJSON(t, ts.URL+"/context?role=ops", &docs); code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if len(docs) != 1 || docs[0].Title != "Deploy runbook" {
		t.Fatalf("role filter miss: got %+v", docs)
	}
	if code := getJSON(t, ts.URL+"/context", nil); code != http.StatusBadRequest {
		t.Errorf("context without role: status = %d, want 400", code)
	}
}

func TestHTTPReleasesAndChannels(t *testing.T) {
	ts := newTestReadServer(t)
	var rels []truth.Release
	if code := getJSON(t, ts.URL+"/releases", &rels); code != http.StatusOK {
		t.Fatalf("releases status = %d, want 200", code)
	}
	if len(rels) != 1 || rels[0].Version != "2026.07" {
		t.Fatalf("want 1 release 2026.07, got %+v", rels)
	}

	var chans []truth.Channel
	if code := getJSON(t, ts.URL+"/channels", &chans); code != http.StatusOK {
		t.Fatalf("channels status = %d, want 200", code)
	}
	if len(chans) == 0 {
		t.Fatal("want at least one channel")
	}
}

// TestHTTPReadonlyContract pins the CQRS guarantee: a read node answers no
// write verb on any route. Every mutation lives on the writer/CLI/MCP side.
func TestHTTPReadonlyContract(t *testing.T) {
	ts := newTestReadServer(t)
	for _, path := range []string{"/search", "/suggest", "/read", "/context", "/releases", "/channels", "/healthz"} {
		resp, err := http.Post(ts.URL+path, "application/json", nil)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("POST %s: status = %d, want 405", path, resp.StatusCode)
		}
	}
}
