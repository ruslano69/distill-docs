package knowledge

import (
	"database/sql"
	"strings"
	"testing"
)

// seedExpandCorpus builds a small inflected corpus: one root in several forms,
// one term common enough to be a weak key, and one unrelated word sharing a
// prefix with the root — the three cases expansion has to handle differently.
func seedExpandCorpus(t *testing.T) *sql.DB {
	t.Helper()
	db := openDB(t)
	docs := []string{
		"рейзер работает на тесте",
		"рейзера поймали на подмене",
		"рейзеров ищет полиция",
		"рейзерство считается преступлением",
		"машина едет по набережной",
		"машинально повторил он движение",
		"он шел домой",
		"он открыл дверь",
		"он молчал",
		"он думал о времени",
	}
	for i, d := range docs {
		if _, err := Add(db, "d"+string(rune('a'+i)), d, "note", "{}", nil); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

// TestExpandQuery_FindsInflectedForms is the point of the feature: one written
// form reaches every form the corpus actually holds.
func TestExpandQuery_FindsInflectedForms(t *testing.T) {
	db := seedExpandCorpus(t)
	exps, err := ExpandQuery(db, "рейзер", 6)
	if err != nil {
		t.Fatal(err)
	}
	if len(exps) != 1 {
		t.Fatalf("want one expansion, got %d", len(exps))
	}
	got := map[string]bool{}
	for _, f := range exps[0].Forms {
		got[f.Term] = true
	}
	for _, want := range []string{"рейзер", "рейзера", "рейзеров", "рейзерство"} {
		if !got[want] {
			t.Errorf("expansion missed the corpus form %q: %v", want, got)
		}
	}
}

// TestExpandQuery_KeepsTheTypedTermUnderAll pins the invariant, which survived a
// change in how it is reached: a weak term may be moved out of Forms (a flood
// word adds only noise to an OR query), but under MatchAll the token the caller
// typed must still constrain the query. Dropping it there would answer a
// different question — searching "он" would return only "она"/"оно".
func TestExpandQuery_KeepsTheTypedTermUnderAll(t *testing.T) {
	db := seedExpandCorpus(t)
	exps, err := ExpandQuery(db, "он", 6)
	if err != nil {
		t.Fatal(err)
	}
	if len(exps) != 1 {
		t.Fatalf("want one expansion, got %+v", exps)
	}
	if q := ExpandedFTSQueryMode(exps, MatchAll); !strings.Contains(q, `"он"`) {
		t.Errorf("MatchAll query %q dropped the term the caller asked for", q)
	}
	// Under OR the same term is noise and is left out on purpose.
	if q := ExpandedFTSQueryMode(exps, MatchAny); strings.Contains(q, `"он"`) {
		t.Errorf("MatchAny query %q kept a flood term", q)
	}
}

// TestExpandQuery_ReportsDroppedWeakKeys pins that exclusions are reported
// rather than silent: "why didn't it find X" is usually a term left out.
func TestExpandQuery_ReportsDroppedWeakKeys(t *testing.T) {
	db := seedExpandCorpus(t)
	// "рейз" is sharp everywhere; use a prefix whose forms include a flood term.
	exps, err := ExpandQuery(db, "о", 6)
	if err != nil {
		t.Fatal(err)
	}
	var anyDropped bool
	for _, e := range exps {
		if len(e.Dropped) > 0 {
			anyDropped = true
			for _, d := range e.Dropped {
				if !d.Weak() {
					t.Errorf("term %q reported as dropped but is not weak (idf %.2f)", d.Term, d.IDF)
				}
			}
		}
	}
	if !anyDropped {
		t.Skip("fixture produced no weak keys for this prefix")
	}
}

// TestExpandQuery_UnknownTokenFallsBack proves a word absent from the corpus
// still constrains the query. Silently dropping it would widen the search to
// whatever the other tokens matched and return confident, wrong hits.
func TestExpandQuery_UnknownTokenFallsBack(t *testing.T) {
	db := seedExpandCorpus(t)
	exps, err := ExpandQuery(db, "квазистеллар", 6)
	if err != nil {
		t.Fatal(err)
	}
	if len(exps[0].Forms) != 0 {
		t.Fatalf("no such term should yield no forms, got %+v", exps[0].Forms)
	}
	if q := ExpandedFTSQuery(exps); q != `"квазистеллар"` {
		t.Errorf("query = %q, want the token kept verbatim", q)
	}
}

// TestExpandQuery_ExplicitExpressionUntouched: a caller who wrote real FTS5
// syntax meant it, and rewriting it would change their query.
func TestExpandQuery_ExplicitExpressionUntouched(t *testing.T) {
	db := seedExpandCorpus(t)
	for _, q := range []string{`"рейзер поймали"`, `рейзер OR машина`, `(рейзер)`} {
		exps, err := ExpandQuery(db, q, 6)
		if err != nil {
			t.Fatal(err)
		}
		if exps != nil {
			t.Errorf("explicit expression %q was expanded to %+v", q, exps)
		}
	}
}

// TestExpandedFTSQuery_Shape pins the generated MATCH expression: forms of one
// token OR-ed inside a group, groups AND-ed by juxtaposition, everything quoted
// so punctuation in a term cannot become syntax.
func TestExpandedFTSQuery_Shape(t *testing.T) {
	q := ExpandedFTSQuery([]Expansion{
		{Token: "a", Forms: []Term{{Term: "aa"}, {Term: "ab"}}},
		{Token: "b", Forms: []Term{{Term: "bb"}}},
	})
	if q != `("aa" OR "ab") AND "bb"` {
		t.Errorf("query = %q", q)
	}
}

// TestExpandQuery_EndToEnd is the user-visible payoff: a document that holds
// only an inflected form is unreachable by the exact query and reachable after
// expansion.
func TestExpandQuery_EndToEnd(t *testing.T) {
	db := seedExpandCorpus(t)

	exact, err := SearchFTS(db, `"рейзерство"`, 10, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(exact) != 1 {
		t.Fatalf("fixture: exactly one doc should hold 'рейзерство', got %d", len(exact))
	}

	// The written form alone, without wildcards, finds only its own document.
	one, err := SearchFTS(db, `"рейзер"`, 10, false)
	if err != nil {
		t.Fatal(err)
	}
	exps, err := ExpandQuery(db, "рейзер", 6)
	if err != nil {
		t.Fatal(err)
	}
	many, err := SearchFTS(db, ExpandedFTSQuery(exps), 10, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(many) <= len(one) {
		t.Errorf("expansion did not widen recall: %d vs %d", len(many), len(one))
	}
}

// TestExpandedFTSQuery_RunsAgainstSQLite is the test the shape assertion should
// have been: a multi-token expansion has to be accepted by FTS5, not merely look
// right. Its absence let `("a" OR "b") "c"` ship — valid-looking, and a syntax
// error the moment a query had two words.
func TestExpandedFTSQuery_RunsAgainstSQLite(t *testing.T) {
	db := seedExpandCorpus(t)
	exps, err := ExpandQuery(db, "рейзер поймали", 6)
	if err != nil {
		t.Fatal(err)
	}
	q := ExpandedFTSQuery(exps)
	if _, err := SearchFTS(db, q, 10, false); err != nil {
		t.Fatalf("FTS5 rejected the expanded query %q: %v", q, err)
	}
}

// TestMatchAny covers the token-combining rule. MatchAll requires every token in
// one chunk, which is right for a keyword lookup and fatal for a question: the
// measured effect of switching a question set to MatchAny was hit@5 0.000 ->
// 0.500, and on author-coined vocabulary 0.000 -> 0.750. It also restores the
// purpose of BM25, which exists to rank partial matches.
func TestMatchAny(t *testing.T) {
	db := seedExpandCorpus(t)

	// A question whose non-topical words appear in no single chunk.
	const q = "почему рейзер преступление"
	all, err := SearchFTS(db, BuildFTSQueryMode(q, true, MatchAll), 10, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 0 {
		t.Fatalf("fixture: MatchAll should find nothing here, got %d", len(all))
	}
	any, err := SearchFTS(db, BuildFTSQueryMode(q, true, MatchAny), 10, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(any) == 0 {
		t.Error("MatchAny found nothing; the OR join did not take effect")
	}

	// An explicit FTS5 expression is the caller's own; neither mode rewrites it.
	const explicit = `"рейзер" OR "машина"`
	if got := BuildFTSQueryMode(explicit, true, MatchAny); got != explicit {
		t.Errorf("explicit expression rewritten: %q", got)
	}

	// Expansion groups join by the same rule.
	exps, err := ExpandQuery(db, "рейзер машина", 6)
	if err != nil {
		t.Fatal(err)
	}
	if got := ExpandedFTSQueryMode(exps, MatchAny); !strings.Contains(got, ") OR (") {
		t.Errorf("expanded MatchAny query = %q, want OR-joined groups", got)
	}
	if got := ExpandedFTSQueryMode(exps, MatchAll); !strings.Contains(got, ") AND (") {
		t.Errorf("expanded MatchAll query = %q, want AND-joined groups", got)
	}
}

// TestExpandQuery_StripsPunctuation guards a defect that made the report lie.
// A written question carries commas and question marks into its tokens, the FTS
// tokenizer never produces such a term, and so the most valuable word of a query
// was announced as absent from the corpus and dropped from the search. Observed
// on "кто спас Снеера, обеспечив номером в отеле": the proper name arrived as
// "Снеера," and the vocabulary report denied the existence of a name appearing
// in 75 documents.
func TestExpandQuery_StripsPunctuation(t *testing.T) {
	db := seedExpandCorpus(t)
	exps, err := ExpandQuery(db, "рейзера, поймали?", 6)
	if err != nil {
		t.Fatal(err)
	}
	if len(exps) != 2 {
		t.Fatalf("want two tokens, got %+v", exps)
	}
	if exps[0].Token != "рейзера" {
		t.Errorf("token = %q, want the comma stripped", exps[0].Token)
	}
	if len(exps[0].Forms) == 0 {
		t.Errorf("a real corpus term was reported as absent: %+v", exps[0])
	}
	if exps[1].Token != "поймали" {
		t.Errorf("token = %q, want the question mark stripped", exps[1].Token)
	}
}

// TestTrimQueryPunct pins what must survive: interior punctuation belongs to
// real corpus tokens, and a trailing wildcard is the caller's deliberate syntax.
func TestTrimQueryPunct(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"Снеера,", "Снеера"},
		{"«Космос»", "Космос"},
		{"отеле?", "отеле"},
		{"comp-3", "comp-3"},
		{"qwen3-embedding:4b", "qwen3-embedding:4b"},
		{"рейз*", "рейз*"},
		{"...", ""},
		{"слово", "слово"},
	} {
		if got := trimQueryPunct(tc.in); got != tc.want {
			t.Errorf("trimQueryPunct(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
