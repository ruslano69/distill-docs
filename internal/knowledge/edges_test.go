package knowledge

import "testing"

func TestBuildKNNEdges_And_Neighbors(t *testing.T) {
	db := openDB(t)
	// A and B are near-parallel (high cosine); C is orthogonal.
	a, _ := Add(db, "A", "a", "note", "{}", []float32{1, 0, 0})
	b, _ := Add(db, "B", "b", "note", "{}", []float32{0.98, 0.2, 0})
	c, _ := Add(db, "C", "c", "note", "{}", []float32{0, 0, 1})

	n, err := BuildKNNEdges(db, 1)
	if err != nil {
		t.Fatalf("BuildKNNEdges: %v", err)
	}
	if n != 3 { // k=1 per doc, 3 docs
		t.Fatalf("edge count = %d, want 3", n)
	}

	// A's single nearest neighbor must be B (not C).
	nb, err := Neighbors(db, a, "knn", 5)
	if err != nil {
		t.Fatalf("Neighbors: %v", err)
	}
	if len(nb) != 1 || nb[0].Dst != b {
		t.Fatalf("A's nearest = %+v, want B(%d)", nb, b)
	}
	if nb[0].Weight < 0.9 {
		t.Errorf("A→B cosine weight = %.3f, want high (>0.9)", nb[0].Weight)
	}
	_ = c

	// Rebuild is idempotent (replaces, not accumulates).
	n2, _ := BuildKNNEdges(db, 1)
	if n2 != 3 {
		t.Errorf("rebuild edge count = %d, want 3 (no accumulation)", n2)
	}
}

func TestByRoleTopic(t *testing.T) {
	db := openDB(t)
	Add(db, "AuthSpec", "x", "spec", `{"role_tags":"backend","topic":"auth"}`, nil)
	Add(db, "DeployDoc", "y", "runbook", `{"role_tags":"backend","topic":"deploy"}`, nil)
	Add(db, "OpsDoc", "z", "runbook", `{"role_tags":"ops","topic":"deploy"}`, nil)

	// role only
	if docs, _ := ByRole(db, "backend", 10); len(docs) != 2 {
		t.Errorf("ByRole backend: want 2, got %d", len(docs))
	}
	// role + topic
	docs, err := ByRoleTopic(db, "backend", "auth", 10)
	if err != nil {
		t.Fatalf("ByRoleTopic: %v", err)
	}
	if len(docs) != 1 || docs[0].Title != "AuthSpec" {
		t.Errorf("ByRoleTopic backend/auth: want [AuthSpec], got %d docs", len(docs))
	}
}

func TestRelationsView(t *testing.T) {
	db := openDB(t)
	Add(db, "Old spec", "x", "spec", "{}", nil) // 1
	Add(db, "New spec", "y", "spec", "{}", nil) // 2
	tx, _ := db.Begin()
	UpsertTypedEdge(tx, Edge{Src: 2, Dst: 1, Weight: 0.9, Kind: "supersedes", Status: "proposed", Rationale: "newer", Model: "m"})
	tx.Commit()

	doc, views, err := RelationsView(db, 2, 10)
	if err != nil {
		t.Fatalf("RelationsView: %v", err)
	}
	if doc.Slug() != "SPEC-2" {
		t.Errorf("doc = %+v, want SPEC-2", doc)
	}
	if len(views) != 1 {
		t.Fatalf("want 1 relation, got %d", len(views))
	}
	v := views[0]
	if v.Kind != "supersedes" || v.TargetSlug != "SPEC-1" || v.TargetTitle != "Old spec" ||
		v.Status != "proposed" || v.Rationale != "newer" || v.Model != "m" || v.Confidence != 0.9 {
		t.Errorf("view = %+v", v)
	}

	// A doc with no typed relations returns an empty (not nil-error) slice.
	_, none, err := RelationsView(db, 1, 10)
	if err != nil {
		t.Fatalf("RelationsView (no relations): %v", err)
	}
	if len(none) != 0 {
		t.Errorf("want 0 relations for SPEC-1 (only has an incoming edge), got %d", len(none))
	}
}

// TestViewRelations_BatchResolvesDistinctAndDuplicateTargets covers the
// batched fetch directly: multiple edges (including two pointing at the same
// target, and one pointing at a nonexistent doc) resolved in one call.
func TestViewRelations_BatchResolvesDistinctAndDuplicateTargets(t *testing.T) {
	db := openDB(t)
	Add(db, "Source", "x", "spec", "{}", nil)  // 1
	Add(db, "TargetA", "y", "spec", "{}", nil) // 2
	Add(db, "TargetB", "z", "spec", "{}", nil) // 3

	edges := []Edge{
		{Src: 1, Dst: 2, Kind: "elaborates", Weight: 0.9},
		{Src: 1, Dst: 3, Kind: "same_topic", Weight: 0.8},
		{Src: 1, Dst: 2, Kind: "duplicates", Weight: 0.7},   // second edge to the SAME target
		{Src: 1, Dst: 999, Kind: "same_topic", Weight: 0.5}, // target doesn't exist
	}
	views := ViewRelations(db, edges)
	if len(views) != 4 {
		t.Fatalf("want 4 views (one per edge), got %d", len(views))
	}
	if views[0].TargetSlug != "SPEC-2" || views[0].TargetTitle != "TargetA" {
		t.Errorf("views[0] = %+v", views[0])
	}
	if views[1].TargetSlug != "SPEC-3" || views[1].TargetTitle != "TargetB" {
		t.Errorf("views[1] = %+v", views[1])
	}
	// Same target resolved consistently for both edges pointing at it.
	if views[2].TargetSlug != "SPEC-2" || views[2].TargetTitle != "TargetA" {
		t.Errorf("views[2] (duplicate target) = %+v", views[2])
	}
	// Nonexistent target falls back to the id-N label, empty title.
	if views[3].TargetSlug != "id-999" || views[3].TargetTitle != "" {
		t.Errorf("views[3] (missing target) = %+v", views[3])
	}

	// Empty input is a no-op, not a query.
	if got := ViewRelations(db, nil); len(got) != 0 {
		t.Errorf("ViewRelations(nil) = %v, want empty", got)
	}
}

// TestBuildKNNEdgesWith_NeverCrossesPartitions is the correctness guard
// the option exists for: on a corpus holding two unrelated projects, geometry
// that pairs across them lets the digester assert relations — "supersedes"
// above all — between documents that never knew about each other.
func TestBuildKNNEdgesWith_NeverCrossesPartitions(t *testing.T) {
	db := openDB(t)
	// Two projects, deliberately with near-identical text so cosine alone would
	// happily pair them across the boundary.
	add := func(title, repo string, vec []float32) int64 {
		id, err := Add(db, title, "the same shared wording about indexing", "note",
			`{"repo":"`+repo+`"}`, vec)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	a1 := add("a1", "alpha", []float32{1, 0, 0})
	a2 := add("a2", "alpha", []float32{0.99, 0.1, 0})
	b1 := add("b1", "beta", []float32{1, 0.01, 0})
	b2 := add("b2", "beta", []float32{0.98, 0.05, 0})

	repoOf := map[int64]string{a1: "alpha", a2: "alpha", b1: "beta", b2: "beta"}

	if _, err := BuildKNNEdgesWith(db, KNNOpts{K: 3, Partition: "repo"}); err != nil {
		t.Fatalf("partitioned build: %v", err)
	}
	rows, err := db.Query(`SELECT src, dst FROM edges WHERE kind='knn'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var s, d int64
		rows.Scan(&s, &d)
		n++
		if repoOf[s] != repoOf[d] {
			t.Errorf("edge %d->%d crosses repos (%s -> %s)", s, d, repoOf[s], repoOf[d])
		}
	}
	if n == 0 {
		t.Fatal("partitioning removed every edge; want neighbors within each repo")
	}

	// Without partitioning the same corpus does pair across, confirming the test
	// is measuring the option and not an artifact of the vectors.
	if _, err := BuildKNNEdges(db, 3); err != nil {
		t.Fatal(err)
	}
	var cross int
	db.QueryRow(`SELECT COUNT(*) FROM edges e
	               JOIN docs a ON a.id=e.src JOIN docs b ON b.id=e.dst
	              WHERE e.kind='knn'
	                AND json_extract(a.metadata,'$.repo') != json_extract(b.metadata,'$.repo')`).Scan(&cross)
	if cross == 0 {
		t.Error("unpartitioned build produced no cross-repo edges; fixture proves nothing")
	}
}

// TestBuildKNNEdgesWith_MissingFieldSharesOnePartition proves an
// un-annotated corpus still gets a geometry instead of silently losing it.
func TestBuildKNNEdgesWith_MissingFieldSharesOnePartition(t *testing.T) {
	db := openDB(t)
	if _, err := Add(db, "x", "one", "note", "{}", []float32{1, 0}); err != nil {
		t.Fatal(err)
	}
	if _, err := Add(db, "y", "two", "note", "{}", []float32{0.9, 0.1}); err != nil {
		t.Fatal(err)
	}
	n, err := BuildKNNEdgesWith(db, KNNOpts{K: 3, Partition: "repo"})
	if err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Error("docs without the field should still pair with each other, got no edges")
	}
}

// TestBuildKNNEdgesWith_ExcludeTypes proves an excluded type takes no part in
// the geometry at all — neither as subject nor as neighbor. This is the lever
// that actually cuts digest cost, since candidates are k per participating
// document.
func TestBuildKNNEdgesWith_ExcludeTypes(t *testing.T) {
	db := openDB(t)
	mk := func(title, typ string, v []float32) int64 {
		id, err := Add(db, title, "shared wording about indexing", typ, "{}", v)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	a := mk("a", "assistant", []float32{1, 0})
	b := mk("b", "assistant", []float32{0.99, 0.1})
	th := mk("t", "thinking", []float32{1, 0.01})

	if _, err := BuildKNNEdgesWith(db, KNNOpts{K: 5, ExcludeTypes: []string{"thinking"}}); err != nil {
		t.Fatal(err)
	}
	var touching int
	db.QueryRow(`SELECT COUNT(*) FROM edges WHERE kind='knn' AND (src=? OR dst=?)`, th, th).Scan(&touching)
	if touching != 0 {
		t.Errorf("excluded doc appears in %d edges, want none", touching)
	}
	var between int
	db.QueryRow(`SELECT COUNT(*) FROM edges WHERE kind='knn' AND src=? AND dst=?`, a, b).Scan(&between)
	if between == 0 {
		t.Error("the remaining docs should still be neighbors")
	}
}

// TestPruneEdgesOutsideGeometry covers the self-healing step: when a narrower
// scope stops producing a pair, the typed edge an earlier wider run wrote must
// go, along with its digest_state stamp — otherwise a claim the current rules
// forbid lives in the base forever, unreachable by any later pass.
func TestPruneEdgesOutsideGeometry(t *testing.T) {
	db := openDB(t)
	mk := func(title, repo string, v []float32) int64 {
		id, err := Add(db, title, "text", "note", `{"repo":"`+repo+`"}`, v)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	a := mk("a", "alpha", []float32{1, 0})
	b := mk("b", "beta", []float32{0.99, 0.05})

	// A typed edge from a previous, unpartitioned run, plus its stamp.
	tx, _ := db.Begin()
	if err := UpsertTypedEdge(tx, Edge{Src: a, Dst: b, Weight: 0.9, Kind: "supersedes", Status: "proposed"}); err != nil {
		t.Fatal(err)
	}
	if err := MarkDigested(tx, a, b, "fp", 1); err != nil {
		t.Fatal(err)
	}
	tx.Commit()

	// Re-scope: partitioned geometry can no longer connect the two repos.
	if _, err := BuildKNNEdgesWith(db, KNNOpts{K: 5, Partition: "repo"}); err != nil {
		t.Fatal(err)
	}
	n, err := PruneEdgesOutsideGeometry(db)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("pruned %d edges, want 1", n)
	}
	var typed, stamps int
	db.QueryRow(`SELECT COUNT(*) FROM edges WHERE kind!='knn'`).Scan(&typed)
	db.QueryRow(`SELECT COUNT(*) FROM digest_state`).Scan(&stamps)
	if typed != 0 {
		t.Errorf("%d out-of-scope typed edges survived", typed)
	}
	if stamps != 0 {
		t.Errorf("%d stamps survived; the pair could never be re-asked", stamps)
	}
}

// TestPruneEdgesOutsideGeometry_KeepsInScope guards the other direction: a
// typed edge whose pair the geometry still connects must survive, or every
// digest pass would erase the previous one's work.
func TestPruneEdgesOutsideGeometry_KeepsInScope(t *testing.T) {
	db := openDB(t)
	a, err := Add(db, "a", "text", "note", `{"repo":"alpha"}`, []float32{1, 0})
	if err != nil {
		t.Fatal(err)
	}
	b, err := Add(db, "b", "text", "note", `{"repo":"alpha"}`, []float32{0.99, 0.05})
	if err != nil {
		t.Fatal(err)
	}
	tx, _ := db.Begin()
	UpsertTypedEdge(tx, Edge{Src: a, Dst: b, Weight: 0.9, Kind: "elaborates", Status: "proposed"})
	MarkDigested(tx, a, b, "fp", 1)
	tx.Commit()

	if _, err := BuildKNNEdgesWith(db, KNNOpts{K: 5, Partition: "repo"}); err != nil {
		t.Fatal(err)
	}
	n, err := PruneEdgesOutsideGeometry(db)
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("pruned %d in-scope edges, want 0", n)
	}
	var typed, stamps int
	db.QueryRow(`SELECT COUNT(*) FROM edges WHERE kind!='knn'`).Scan(&typed)
	db.QueryRow(`SELECT COUNT(*) FROM digest_state`).Scan(&stamps)
	if typed != 1 || stamps != 1 {
		t.Errorf("in-scope edge/stamp lost: edges=%d stamps=%d", typed, stamps)
	}
}

// TestBuildKNNEdgesWith_MinSimilarity proves the floor removes distant
// neighbors that kNN would otherwise supply just to fill its k slots. A pair
// that far apart carries no information about meaning, and the digester was
// observed labelling such pairs "supersedes" on the strength of conversational
// adjacency alone.
func TestBuildKNNEdgesWith_MinSimilarity(t *testing.T) {
	db := openDB(t)
	mk := func(title string, v []float32) int64 {
		id, err := Add(db, title, "text", "note", "{}", v)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	a := mk("a", []float32{1, 0})
	near := mk("near", []float32{0.98, 0.2}) // cosine ~0.98
	far := mk("far", []float32{0, 1})        // cosine ~0

	// Without a floor, k=2 hands `a` both neighbors including the useless one.
	if _, err := BuildKNNEdgesWith(db, KNNOpts{K: 2}); err != nil {
		t.Fatal(err)
	}
	var withFar int
	db.QueryRow(`SELECT COUNT(*) FROM edges WHERE kind='knn' AND src=? AND dst=?`, a, far).Scan(&withFar)
	if withFar == 0 {
		t.Fatal("fixture proves nothing: the far doc was not a neighbor even unfiltered")
	}

	if _, err := BuildKNNEdgesWith(db, KNNOpts{K: 2, MinSimilarity: 0.7}); err != nil {
		t.Fatal(err)
	}
	db.QueryRow(`SELECT COUNT(*) FROM edges WHERE kind='knn' AND src=? AND dst=?`, a, far).Scan(&withFar)
	if withFar != 0 {
		t.Error("the below-floor neighbor survived")
	}
	var withNear int
	db.QueryRow(`SELECT COUNT(*) FROM edges WHERE kind='knn' AND src=? AND dst=?`, a, near).Scan(&withNear)
	if withNear != 1 {
		t.Error("the above-floor neighbor should remain")
	}
}
