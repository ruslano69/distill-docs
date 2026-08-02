package knowledge

import (
	"strings"
	"testing"
)

// TestSearchArms_ReportsEachArmSeparately is the contract: no fusion, and each
// arm carries the query it actually ran, so a caller can tell an exact term
// match from a semantic neighbourhood.
func TestSearchArms_ReportsEachArmSeparately(t *testing.T) {
	db := seedExpandCorpus(t)
	res, err := SearchArms(db, ArmsOpts{Query: "рейзер", Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Arms) != 2 {
		t.Fatalf("want fts and vec arms, got %d", len(res.Arms))
	}
	fts, vec := res.Arms[0], res.Arms[1]
	if fts.Name != "fts" || len(fts.Hits) == 0 {
		t.Errorf("fts arm empty: %+v", fts)
	}
	if fts.Query == "" {
		t.Error("the arm must report the query it actually ran, not the one typed")
	}
	// No embedding: the arm is present with a reason, not silently missing.
	if vec.Name != "vec" || vec.Note == "" || len(vec.Hits) != 0 {
		t.Errorf("vec arm without an embedding should be noted and empty: %+v", vec)
	}
}

// TestSearchArms_Agreement: a document two arms reached by different routes is
// the strongest signal available, and it is exactly what a fused score hides.
func TestSearchArms_Agreement(t *testing.T) {
	db := seedExpandCorpus(t)
	// Give the vector arm something to rank so both arms return the same doc.
	if _, err := Add(db, "vecdoc", "рейзер работает на тесте", "note", "{}", []float32{1, 0}); err != nil {
		t.Fatal(err)
	}
	res, err := SearchArms(db, ArmsOpts{Query: "рейзер", Embedding: []float32{1, 0}, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Agreement) == 0 {
		t.Fatal("both arms returned the seeded doc; agreement should not be empty")
	}
	for _, ag := range res.Agreement {
		if len(ag.Arms) < 2 || len(ag.Ranks) < 2 {
			t.Errorf("agreement entry names fewer than two arms: %+v", ag)
		}
	}
}

// TestExpandQuery_ShortTokensNotExpanded pins the fix for a misleading report:
// prefix-expanding a function word reaches neighbours that share only spelling
// ("на" -> "надо", "нас", "над"), and an empty Forms with no explanation reads
// as "absent from the corpus" when the word is in fact everywhere.
func TestExpandQuery_ShortTokensNotExpanded(t *testing.T) {
	db := seedExpandCorpus(t)
	exps, err := ExpandQuery(db, "он рейзер", 6)
	if err != nil {
		t.Fatal(err)
	}
	if exps[0].Token != "он" || exps[0].Note == "" {
		t.Errorf("short token must carry an explanation, got %+v", exps[0])
	}
	for _, f := range append(exps[0].Forms, exps[0].Dropped...) {
		if f.Term != "он" {
			t.Errorf("short token expanded to %q; only its exact match belongs", f.Term)
		}
	}
	if len(exps[1].Forms) < 2 {
		t.Errorf("the long token should still expand: %+v", exps[1])
	}
}

// TestExpandedFTSQueryMode_DropsNoiseUnderOr: under OR a term matching nothing
// contributes nothing and a flood term contributes noise, so neither is emitted.
// Under AND the token must stay, or removing it widens the query to whatever the
// rest matched.
func TestExpandedFTSQueryMode_DropsNoiseUnderOr(t *testing.T) {
	exps := []Expansion{
		{Token: "рейзер", Forms: []Term{{Term: "рейзер"}}},
		{Token: "квазистеллар"}, // absent from the corpus: no forms
	}
	any := ExpandedFTSQueryMode(exps, MatchAny)
	if strings.Contains(any, "квазистеллар") {
		t.Errorf("MatchAny query kept a term that can match nothing: %q", any)
	}
	all := ExpandedFTSQueryMode(exps, MatchAll)
	if !strings.Contains(all, "квазистеллар") {
		t.Errorf("MatchAll query dropped the constraining token: %q", all)
	}
}

// TestSearchArms_EmptyQueryAfterDropping covers a crash found by asking a plain
// question about a place the corpus spells differently. Every token was dropped
// — absent from the corpus, or too common to OR — the MATCH expression came out
// empty, and FTS5 failed the whole search with a syntax error rather than
// finding nothing. An empty query is an ordinary outcome, not a caller error.
func TestSearchArms_EmptyQueryAfterDropping(t *testing.T) {
	db := seedExpandCorpus(t)
	res, err := SearchArms(db, ArmsOpts{Query: "квазистеллар зурбаган", Limit: 5, Expand: 6})
	if err != nil {
		t.Fatalf("an all-absent query must not fail the search: %v", err)
	}
	fts := res.Arms[0]
	if len(fts.Hits) != 0 {
		t.Errorf("nothing should match, got %+v", fts.Hits)
	}
	if fts.Note == "" {
		t.Error("the arm must say why it is empty; silence reads as 'searched and found nothing'")
	}
}

// TestSearchFTS_EmptyQueryReturnsNothing pins the same guard at the single choke
// point every caller goes through.
func TestSearchFTS_EmptyQueryReturnsNothing(t *testing.T) {
	db := seedExpandCorpus(t)
	for _, q := range []string{"", "   "} {
		got, err := SearchFTS(db, q, 5, false)
		if err != nil {
			t.Errorf("SearchFTS(%q) errored: %v", q, err)
		}
		if len(got) != 0 {
			t.Errorf("SearchFTS(%q) returned %d hits", q, len(got))
		}
	}
}
