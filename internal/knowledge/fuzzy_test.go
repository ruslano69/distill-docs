package knowledge

import (
	"database/sql"
	"testing"
)

func seedPlaceCorpus(t *testing.T) *sql.DB {
	t.Helper()
	db := openDB(t)
	docs := []string{
		"жители Арголанда живут по разрядам",
		"в Арголанде каждый носит Ключ",
		"Арголанд стоит на берегу озера",
		"арголандец не задаёт лишних вопросов",
		"совсем другой текст про лодки и озеро",
	}
	for i, d := range docs {
		if _, err := Add(db, "d"+string(rune('a'+i)), d, "note", "{}", nil); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

// TestNearTerms_Misspelling is the case prefix expansion cannot reach: one wrong
// vowel in the middle of a proper name. No prefix crosses it, and the corpus
// dictionary is right there to be asked.
func TestNearTerms_Misspelling(t *testing.T) {
	db := seedPlaceCorpus(t)
	near, err := NearTerms(db, "Арголенда", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(near) == 0 {
		t.Fatal("a name one edit away was not found")
	}
	if near[0].Term != "арголанда" {
		t.Errorf("best match = %q, want арголанда (closest, and most frequent)", near[0].Term)
	}
}

// TestNearTerms_SiblingDeclensions covers the other half of the same failure:
// expansion only reaches forward, so a declined input never sees its siblings.
// They are also one edit away.
func TestNearTerms_SiblingDeclensions(t *testing.T) {
	db := seedPlaceCorpus(t)
	near, err := NearTerms(db, "арголанду", 5)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, n := range near {
		got[n.Term] = true
	}
	if !got["арголанда"] || !got["арголанде"] {
		t.Errorf("sibling declensions missing from %v", got)
	}
}

// TestNearTerms_ExactTermIsNotANearMiss: a word the corpus has is not a
// suggestion, it is an answer, and offering alternatives to it would be noise.
func TestNearTerms_ExactTermIsNotANearMiss(t *testing.T) {
	db := seedPlaceCorpus(t)
	near, err := NearTerms(db, "арголанда", 5)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range near {
		if n.Term == "арголанда" {
			t.Error("the exact term was offered as a near miss")
		}
	}
}

// TestNearTerms_ShortTokenSkipped: below four runes an edit distance of one
// covers most of the dictionary, so the suggestion would be noise.
func TestNearTerms_ShortTokenSkipped(t *testing.T) {
	db := seedPlaceCorpus(t)
	near, err := NearTerms(db, "на", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(near) != 0 {
		t.Errorf("short token produced suggestions: %v", near)
	}
}

// TestEditDistance pins the ceiling behaviour: a candidate past the limit is
// rejected without finishing the computation.
func TestEditDistance(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		max  int
		want int
	}{
		{"арголанда", "арголенда", 2, 1},
		{"арголанда", "арголанде", 2, 1},
		{"арголанда", "арголанд", 2, 1},
		{"кот", "кот", 1, 0},
		{"кот", "собака", 2, 3}, // past the ceiling: any value > max is acceptable
	} {
		got := editDistance([]rune(tc.a), []rune(tc.b), tc.max)
		if tc.want > tc.max {
			if got <= tc.max {
				t.Errorf("editDistance(%q,%q) = %d, want > %d", tc.a, tc.b, got, tc.max)
			}
			continue
		}
		if got != tc.want {
			t.Errorf("editDistance(%q,%q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}
