package knowledge

import "testing"

func res(ids ...int64) []Result {
	out := make([]Result, len(ids))
	for i, id := range ids {
		out[i] = Result{Doc: Doc{ID: id, Type: "note"}}
	}
	return out
}

// TestFoldAdjacent_CollapsesRuns is the behaviour the feature exists for:
// vector retrieval returns a place, so a run of neighbouring chunks can occupy
// every slot. Folding keeps the best-scoring member — the list is in score
// order, so the first one seen — and returns the slots.
func TestFoldAdjacent_CollapsesRuns(t *testing.T) {
	// Ranked order 340, 346, 341, 345, 339 — two passages, five slots.
	got := foldAdjacent(res(340, 346, 341, 345, 339), 1)
	if len(got) != 2 {
		t.Fatalf("want 2 representatives, got %d: %+v", len(got), got)
	}
	if got[0].ID != 340 || got[1].ID != 346 {
		t.Errorf("representatives = %d,%d; want the best-scoring of each run (340,346)", got[0].ID, got[1].ID)
	}
	if len(got[0].Folded) != 2 || len(got[1].Folded) != 1 {
		t.Errorf("folded members lost: %v / %v", got[0].Folded, got[1].Folded)
	}
}

// TestFoldAdjacent_RecordsFoldedSlugs: the folded members must be reported, or
// the caller cannot tell that the answer they wanted is inside the run — and
// Evaluate, which now credits them, would score a visible hit as a miss.
func TestFoldAdjacent_RecordsFoldedSlugs(t *testing.T) {
	got := foldAdjacent(res(10, 11), 1)
	if len(got) != 1 || len(got[0].Folded) != 1 || got[0].Folded[0] != "NOTE-11" {
		t.Fatalf("want NOTE-11 recorded as folded, got %+v", got)
	}
}

// TestFoldAdjacent_GapAndOff pins the knob: 0 disables it entirely, and the gap
// bounds what counts as "the same passage".
func TestFoldAdjacent_GapAndOff(t *testing.T) {
	if got := foldAdjacent(res(1, 2, 3), 0); len(got) != 3 {
		t.Errorf("gap 0 must leave the list untouched, got %d", len(got))
	}
	if got := foldAdjacent(res(1, 4), 1); len(got) != 2 {
		t.Errorf("ids 3 apart are not one passage at gap 1, got %d", len(got))
	}
	if got := foldAdjacent(res(1, 4), 3); len(got) != 1 {
		t.Errorf("ids 3 apart should fold at gap 3, got %d", len(got))
	}
}

// TestEvaluate_CreditsFoldedMembers guards the metric fix. Scoring only the
// representative marked a visible answer as a miss and penalised folding for
// doing its job: measured, the same runs scored 0.833 before the fix and 0.917
// after.
func TestEvaluate_CreditsFoldedMembers(t *testing.T) {
	set := EvalSet{K: 5, Queries: []EvalCase{{Query: "q", Expect: []string{"NOTE-11"}}}}
	run := func(string, int) ([]Result, error) {
		return foldAdjacent(res(10, 11), 1), nil
	}
	rep, err := Evaluate(set, run)
	if err != nil {
		t.Fatal(err)
	}
	if rep.HitAtK != 1 || rep.MRR != 1 {
		t.Errorf("hit@k=%.2f mrr=%.2f; a folded expected slug must count as a hit", rep.HitAtK, rep.MRR)
	}
}
