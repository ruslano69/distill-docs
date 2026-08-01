package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ruslano69/distill-docs/internal/knowledge"
)

// seedSuggestCorpus builds a small heterogeneous corpus: one term that occurs in
// every document (a weak key), one that occurs in a single document (a sharp
// key), a pure-digit token, and an EN/RU partition split, so one fixture can
// exercise every branch of `distill suggest`.
func seedSuggestCorpus(t *testing.T, dbPath string) {
	t.Helper()
	runInit(dbPath)
	db, err := knowledge.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	docs := []struct{ title, content, typ string }{
		{"Sorting overview", "sortable records sort ascending 374", "reference_en"},
		{"Sorting keys", "sortable records and keys 374", "reference_en"},
		{"Sorting merge", "sortable merge strategy 374", "reference_en"},
		{"Сортировка", "сортировка данных сортируемого набора", "reference_ru"},
		{"Данные", "структура данных и хранение", "reference_ru"},
	}
	for _, d := range docs {
		if _, err := knowledge.Add(db, d.title, d.content, d.typ, "{}", nil); err != nil {
			t.Fatalf("add %q: %v", d.title, err)
		}
	}
}

// TestSuggest_JSONRanksAndFlagsWeakKeys proves the local CLI reads the FTS
// vocabulary: terms come back most-frequent-first with IDF, and a term present
// in every document is flagged weak while a rare one is not.
func TestSuggest_JSONRanksAndFlagsWeakKeys(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "docs.sqlite")
	seedSuggestCorpus(t, dbPath)

	out := captureStdout(t, func() {
		runSuggest(dbPath, []string{"--prefix", "sort", "--json"})
	})
	var terms []knowledge.Term
	if err := json.Unmarshal([]byte(out), &terms); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	if len(terms) < 2 {
		t.Fatalf("want the sort* forms from the corpus, got %+v", terms)
	}
	byTerm := map[string]knowledge.Term{}
	for _, tm := range terms {
		byTerm[tm.Term] = tm
	}
	// "sortable" is in 3 of 5 docs (>25%) → weak; "ascending" is in 1 → sharp.
	sortable, ok := byTerm["sortable"]
	if !ok {
		t.Fatalf("vocabulary lost the inflected form 'sortable': %+v", terms)
	}
	if !sortable.Weak() {
		t.Errorf("sortable (3/5 docs) should be a weak key, idf=%.2f", sortable.IDF)
	}
	if sortable.Docs != 3 {
		t.Errorf("sortable docs = %d, want 3", sortable.Docs)
	}
	// Frequency ordering: the first term is the most common one.
	if terms[0].Count < terms[len(terms)-1].Count {
		t.Errorf("terms are not frequency-ordered: %+v", terms)
	}

	asc := captureStdout(t, func() {
		runSuggest(dbPath, []string{"--prefix", "ascend", "--json"})
	})
	var sharp []knowledge.Term
	json.Unmarshal([]byte(asc), &sharp)
	if len(sharp) != 1 || sharp[0].Weak() {
		t.Errorf("ascending (1/5 docs) should be one sharp key, got %+v", sharp)
	}
}

// TestSuggest_NumbersFilteredByDefault proves pure-digit tokens stay out of the
// suggestion list unless asked for — they dominate scanned corpora but are
// useless as keys, while remaining searchable in the index.
func TestSuggest_NumbersFilteredByDefault(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "docs.sqlite")
	seedSuggestCorpus(t, dbPath)

	def := captureStdout(t, func() {
		runSuggest(dbPath, []string{"--prefix", "37", "--json"})
	})
	var filtered []knowledge.Term
	json.Unmarshal([]byte(def), &filtered)
	if len(filtered) != 0 {
		t.Errorf("pure-digit tokens should be filtered by default, got %+v", filtered)
	}

	with := captureStdout(t, func() {
		runSuggest(dbPath, []string{"--prefix", "37", "--numbers", "--json"})
	})
	var included []knowledge.Term
	json.Unmarshal([]byte(with), &included)
	if len(included) != 1 || included[0].Term != "374" {
		t.Errorf("--numbers should surface 374, got %+v", included)
	}
}

// TestSuggest_RelativeToPartition proves --relative-to recomputes IDF against
// one partition of a mixed corpus, so a term diluted by the other half is
// judged on the documents where it could actually appear.
func TestSuggest_RelativeToPartition(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "docs.sqlite")
	seedSuggestCorpus(t, dbPath)

	global := captureStdout(t, func() {
		runSuggest(dbPath, []string{"--prefix", "данн", "--json"})
	})
	var g []knowledge.Term
	json.Unmarshal([]byte(global), &g)
	if len(g) == 0 {
		t.Fatalf("global suggest lost 'данных': %q", global)
	}

	part := captureStdout(t, func() {
		runSuggest(dbPath, []string{"--prefix", "данн", "--relative-to", "reference_ru", "--json"})
	})
	var p []knowledge.Term
	json.Unmarshal([]byte(part), &p)
	if len(p) == 0 {
		t.Fatalf("partition suggest lost 'данных': %q", part)
	}
	// "данных" is in 2 of 2 RU docs but 2 of 5 overall: partition-relative IDF
	// must be lower (weaker key) than the globally diluted one.
	if p[0].IDF >= g[0].IDF {
		t.Errorf("partition IDF %.2f should be below global %.2f (dilution corrected)", p[0].IDF, g[0].IDF)
	}
	if !p[0].Weak() {
		t.Errorf("данных covers the whole RU partition and should read weak there, idf=%.2f", p[0].IDF)
	}
}

// TestSuggest_PlainOutputMarksWeak covers the human-readable path: the shared
// table renders the weak-key marker only for the low-IDF term.
func TestSuggest_PlainOutputMarksWeak(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "docs.sqlite")
	seedSuggestCorpus(t, dbPath)

	out := captureStdout(t, func() {
		runSuggest(dbPath, []string{"--prefix", "sort"})
	})
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.Contains(line, "sortable") && !strings.Contains(line, "weak key") {
			t.Errorf("expected weak-key marker on sortable: %q", line)
		}
		if strings.Contains(line, " sort ") && strings.Contains(line, "weak key") {
			t.Errorf("sort (1/5 docs) should not be marked weak: %q", line)
		}
	}
	if !strings.Contains(out, "idf=") {
		t.Errorf("plain output should carry IDF: %q", out)
	}
}
