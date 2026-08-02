package knowledge

import (
	"database/sql"
	"math"
	"sort"
	"strings"
)

// idfOf is the discriminating power of a term: ln(N/df).
func idfOf(n, df int) float64 { return math.Log(float64(n) / float64(df)) }

// NearTerms finds vocabulary entries close to a token that the index does not
// contain, by edit distance over the corpus's own dictionary.
//
// It repairs the two failures prefix expansion cannot, and they turned out to be
// the same failure:
//
//   - a misspelling — "Арголенда" against the book's "Арголанда" differs by one
//     interior vowel, and no prefix crosses it;
//   - a declined input — "Арголанда" expands only forward, so "арголанде",
//     "арголанд" and "арголандец" are siblings it never reaches.
//
// Both are one or two edits away, and the dictionary is small, local and already
// built. Candidates come from a shortened prefix (a wrong letter is usually not
// the first), then are ranked by distance and, at equal distance, by document
// frequency.
//
// The result is *reported, not applied*: silently searching for a word the
// caller did not write is the same class of error as silently dropping one.
func NearTerms(db *sql.DB, token string, limit int) ([]Term, error) {
	if limit <= 0 {
		limit = 5
	}
	tok := strings.ToLower(trimQueryPunct(token))
	r := []rune(tok)
	if len(r) < minExpandRunes {
		return nil, nil // too short for a distance to mean anything
	}
	maxDist := 1
	if len(r) >= 7 {
		maxDist = 2
	}

	// The wrong letter can be anywhere, including inside a long prefix — the
	// first attempt kept six runes of "арголенда" and so never saw "арголанда",
	// which differs at the sixth. Keep only a short head and let the length
	// window and the distance do the filtering.
	cut := 3
	if len(r) >= 8 {
		cut = 4
	}
	prefix := string(r[:cut])

	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM docs`).Scan(&n); err != nil {
		return nil, err
	}
	// A length window keeps the candidate set small without another index: a term
	// more than maxDist runes longer or shorter cannot be that close anyway.
	rows, err := db.Query(
		`SELECT term, doc, cnt FROM docs_vocab
		  WHERE term LIKE ?`+numericFilter(false)+`
		    AND LENGTH(term) BETWEEN ? AND ?
		  LIMIT 1000`,
		prefix+"%", len(r)-maxDist, len(r)+maxDist)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()

	type scored struct {
		t    Term
		dist int
	}
	var cands []scored
	for rows.Next() {
		var t Term
		if err := rows.Scan(&t.Term, &t.Docs, &t.Count); err != nil {
			return nil, err
		}
		if t.Term == tok {
			continue // not a near miss: the caller wrote a real term
		}
		d := editDistance([]rune(t.Term), r, maxDist)
		if d > maxDist {
			continue
		}
		if n > 0 && t.Docs > 0 {
			t.IDF = idfOf(n, t.Docs)
		}
		cands = append(cands, scored{t, d})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].dist != cands[j].dist {
			return cands[i].dist < cands[j].dist
		}
		return cands[i].t.Docs > cands[j].t.Docs
	})
	out := make([]Term, 0, limit)
	for _, c := range cands {
		if len(out) == limit {
			break
		}
		out = append(out, c.t)
	}
	return out, nil
}

// editDistance is Levenshtein with a ceiling: it stops as soon as every cell of
// a row exceeds max, since a candidate that far away is discarded anyway.
func editDistance(a, b []rune, max int) int {
	if len(a) > len(b) {
		a, b = b, a
	}
	if len(b)-len(a) > max {
		return max + 1
	}
	prev := make([]int, len(a)+1)
	cur := make([]int, len(a)+1)
	for i := range prev {
		prev[i] = i
	}
	for j := 1; j <= len(b); j++ {
		cur[0] = j
		best := cur[0]
		for i := 1; i <= len(a); i++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[i] = min3(cur[i-1]+1, prev[i]+1, prev[i-1]+cost)
			if cur[i] < best {
				best = cur[i]
			}
		}
		if best > max {
			return max + 1
		}
		prev, cur = cur, prev
	}
	return prev[len(a)]
}

func min3(a, b, c int) int {
	if b < a {
		a = b
	}
	if c < a {
		a = c
	}
	return a
}
