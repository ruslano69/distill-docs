package knowledge

import "testing"

// TestSearch_ContextFetchesNeighbours covers the case a chunk boundary creates:
// the text that answers a question and the text that resembles it are routinely
// on opposite sides of one. Measured on a novel — a query about the girl's
// behaviour reached chunk 6, a query about her name reached chunk 7, and each
// answer lived in the other.
//
// This is the opposite operation to folding: folding collapses a run that was
// found, this fetches neighbours that were not.
func TestSearch_ContextFetchesNeighbours(t *testing.T) {
	db := openDB(t)
	for _, c := range []string{"первый кусок", "нужное слово грация", "третий кусок"} {
		if _, err := Add(db, "t", c, "note", "{}", nil); err != nil {
			t.Fatal(err)
		}
	}
	res, err := Search(db, SearchOpts{Query: "грация", Mode: "fts", Limit: 5, Prefix: true, Context: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 {
		t.Fatalf("fixture: one hit expected, got %d", len(res))
	}
	if len(res[0].Context) != 2 {
		t.Fatalf("want both neighbours, got %+v", res[0].Context)
	}
	if res[0].Context[0].ID != 1 || res[0].Context[1].ID != 3 {
		t.Errorf("neighbours = %d,%d; want 1 and 3", res[0].Context[0].ID, res[0].Context[1].ID)
	}
	for _, c := range res[0].Context {
		if c.ID == res[0].ID {
			t.Error("the hit itself must not appear in its own context")
		}
	}
}

// TestSearch_ContextOffByDefault: the neighbourhood costs a query per hit and
// doubles the payload, so it stays opt-in.
func TestSearch_ContextOffByDefault(t *testing.T) {
	db := openDB(t)
	if _, err := Add(db, "t", "грация", "note", "{}", nil); err != nil {
		t.Fatal(err)
	}
	res, err := Search(db, SearchOpts{Query: "грация", Mode: "fts", Limit: 5, Prefix: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].Context != nil {
		t.Errorf("context should be nil unless asked for, got %+v", res[0].Context)
	}
}
