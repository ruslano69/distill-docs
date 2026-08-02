package digest

import (
	"context"
	"errors"
	"testing"

	"github.com/ruslano69/distill-docs/internal/knowledge"
)

type stubChecker struct {
	calls int
	fn    func(a, b knowledge.Doc) (Conflict, error)
}

func (s *stubChecker) Enabled() bool { return true }
func (s *stubChecker) Check(_ context.Context, a, b knowledge.Doc) (Conflict, error) {
	s.calls++
	return s.fn(a, b)
}

func docs(n int) []knowledge.Doc {
	out := make([]knowledge.Doc, n)
	for i := range out {
		out[i] = knowledge.Doc{ID: int64(i + 1), Type: "note", Title: "d", Content: "c"}
	}
	return out
}

// TestClarify_OnlyReportsFindings is the whole point of the narrow question:
// "none" is the expected answer and must produce no output, unlike the full
// digest pass where every pair was forced into a label.
func TestClarify_OnlyReportsFindings(t *testing.T) {
	s := &stubChecker{fn: func(a, b knowledge.Doc) (Conflict, error) {
		if a.ID == 1 && b.ID == 2 {
			return Conflict{A: a.ID, B: b.ID, Kind: "contradicts", Confidence: 0.9, Rationale: "why"}, nil
		}
		return Conflict{}, nil // none
	}}
	got, err := Clarify(context.Background(), s, docs(4), ClarifyOpts{MinIDGap: 1})
	if err != nil {
		t.Fatal(err)
	}
	if s.calls != 6 {
		t.Errorf("checked %d pairs, want 6 (4 docs)", s.calls)
	}
	if len(got) != 1 || got[0].Kind != "contradicts" {
		t.Fatalf("want exactly the one finding, got %+v", got)
	}
	if got[0].ASlug != "NOTE-1" || got[0].BSlug != "NOTE-2" {
		t.Errorf("slugs = %s/%s, want NOTE-1/NOTE-2", got[0].ASlug, got[0].BSlug)
	}
}

// TestClarify_MaxDocsBoundsCost pins the bound the feature exists for: the pair
// count is quadratic, so the cap must apply to the documents, not the pairs.
func TestClarify_MaxDocsBoundsCost(t *testing.T) {
	s := &stubChecker{fn: func(a, b knowledge.Doc) (Conflict, error) { return Conflict{}, nil }}
	if _, err := Clarify(context.Background(), s, docs(20), ClarifyOpts{MaxDocs: 4, MinIDGap: 1}); err != nil {
		t.Fatal(err)
	}
	if s.calls != 6 {
		t.Errorf("checked %d pairs, want 6 — the cap was not applied", s.calls)
	}
}

// TestClarify_DefaultCap covers the unset case: 5 docs => 10 pairs, roughly
// twenty seconds on a local model, which is what makes this affordable inside
// an interactive search.
func TestClarify_DefaultCap(t *testing.T) {
	s := &stubChecker{fn: func(a, b knowledge.Doc) (Conflict, error) { return Conflict{}, nil }}
	if _, err := Clarify(context.Background(), s, docs(50), ClarifyOpts{MinIDGap: 1}); err != nil {
		t.Fatal(err)
	}
	if s.calls != 10 {
		t.Errorf("checked %d pairs, want 10 (default 5 docs)", s.calls)
	}
}

// TestClarify_LowConfidenceDropped: a finding the model is unsure of is worse
// than none, because it is presented to a reader as a reason to distrust a hit.
func TestClarify_LowConfidenceDropped(t *testing.T) {
	s := &stubChecker{fn: func(a, b knowledge.Doc) (Conflict, error) {
		return Conflict{A: a.ID, B: b.ID, Kind: "supersedes", Confidence: 0.3}, nil
	}}
	got, err := Clarify(context.Background(), s, docs(2), ClarifyOpts{MinIDGap: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("below-threshold finding survived: %+v", got)
	}
}

// TestClarify_ErrorDoesNotLoseEarlierFindings: this runs inside a user's
// search, not a resumable batch, so one bad answer must not discard the work
// already done.
func TestClarify_ErrorDoesNotLoseEarlierFindings(t *testing.T) {
	s := &stubChecker{fn: func(a, b knowledge.Doc) (Conflict, error) {
		if a.ID == 1 && b.ID == 2 {
			return Conflict{A: a.ID, B: b.ID, Kind: "contradicts", Confidence: 0.9}, nil
		}
		return Conflict{}, errors.New("model hiccup")
	}}
	got, err := Clarify(context.Background(), s, docs(3), ClarifyOpts{MinIDGap: 1})
	if err != nil {
		t.Fatalf("a per-pair error must not fail the run: %v", err)
	}
	if len(got) != 1 {
		t.Errorf("want the finding made before the error, got %+v", got)
	}
}

// TestClarify_TooFewDocs: one hit cannot conflict with itself, and the LLM must
// not be called at all.
func TestClarify_TooFewDocs(t *testing.T) {
	s := &stubChecker{fn: func(a, b knowledge.Doc) (Conflict, error) { return Conflict{}, nil }}
	got, err := Clarify(context.Background(), s, docs(1), ClarifyOpts{})
	if err != nil || got != nil {
		t.Fatalf("got %+v, %v", got, err)
	}
	if s.calls != 0 {
		t.Errorf("called the model %d times for a single document", s.calls)
	}
}

// TestClarify_ProgressCoversEveryPair mirrors the digest contract: one report
// per pair, ending at the total.
func TestClarify_ProgressCoversEveryPair(t *testing.T) {
	s := &stubChecker{fn: func(a, b knowledge.Doc) (Conflict, error) { return Conflict{}, nil }}
	var seen []int
	var total int
	_, err := Clarify(context.Background(), s, docs(4), ClarifyOpts{
		MinIDGap: 1,
		Progress: func(done, tot int) { seen = append(seen, done); total = tot },
	})
	if err != nil {
		t.Fatal(err)
	}
	if total != 6 || len(seen) != 6 || seen[5] != 6 {
		t.Errorf("progress = %v (total %d), want 1..6 of 6", seen, total)
	}
}

// TestClarify_DisabledClient errors rather than silently returning no findings:
// "no conflicts" and "nothing was checked" must not look the same.
func TestClarify_DisabledClient(t *testing.T) {
	if _, err := Clarify(context.Background(), stubDisabledChecker{}, docs(3), ClarifyOpts{}); err == nil {
		t.Error("want an error when no model is configured")
	}
}

type stubDisabledChecker struct{}

func (stubDisabledChecker) Enabled() bool { return false }
func (stubDisabledChecker) Check(context.Context, knowledge.Doc, knowledge.Doc) (Conflict, error) {
	return Conflict{}, nil
}

// TestClarify_SkipsAdjacentIDs pins the guard against the dominant false
// positive measured on both corpora: consecutive chunks of one explanation, and
// consecutive turns of one exchange, are continuation rather than conflict.
func TestClarify_SkipsAdjacentIDs(t *testing.T) {
	s := &stubChecker{fn: func(a, b knowledge.Doc) (Conflict, error) { return Conflict{}, nil }}
	// ids 1,2,3 — every pair is adjacent except 1↔3.
	if _, err := Clarify(context.Background(), s, docs(3), ClarifyOpts{}); err != nil {
		t.Fatal(err)
	}
	if s.calls != 1 {
		t.Errorf("checked %d pairs, want 1 (only the non-adjacent 1↔3)", s.calls)
	}
}

// TestClarify_MinIDGapOne disables the guard, for a corpus where ingest order
// carries no adjacency meaning.
func TestClarify_MinIDGapOne(t *testing.T) {
	s := &stubChecker{fn: func(a, b knowledge.Doc) (Conflict, error) { return Conflict{}, nil }}
	if _, err := Clarify(context.Background(), s, docs(3), ClarifyOpts{MinIDGap: 1}); err != nil {
		t.Fatal(err)
	}
	if s.calls != 3 {
		t.Errorf("checked %d pairs, want all 3 with the guard off", s.calls)
	}
}

// TestClarify_ProgressTotalExcludesSkipped: the counter must describe the work
// planned, not the work before the guard trimmed it, or it would stop short of
// its own total.
func TestClarify_ProgressTotalExcludesSkipped(t *testing.T) {
	s := &stubChecker{fn: func(a, b knowledge.Doc) (Conflict, error) { return Conflict{}, nil }}
	var last, total int
	if _, err := Clarify(context.Background(), s, docs(4), ClarifyOpts{
		Progress: func(done, tot int) { last, total = done, tot },
	}); err != nil {
		t.Fatal(err)
	}
	// 4 docs => 6 pairs, minus 3 adjacent (1-2, 2-3, 3-4) => 3.
	if total != 3 || last != 3 {
		t.Errorf("progress ended at %d/%d, want 3/3", last, total)
	}
}
