package knowledge

import (
	"database/sql"
	"sort"
	"strings"
)

// Arms retrieval answers a question the fused ranking cannot: *which* instrument
// found a document, and why.
//
// The default hybrid mode fuses the keyword and vector arms with RRF into one
// score. Measured on two golden sets, that fusion was worse than the better arm
// alone (hit@5 0.667 against 0.833), and it destroys the provenance along the
// way: a caller sees a ranked list with no way to tell that a hit came from an
// exact term match rather than a semantic neighbourhood, or that the keyword arm
// found nothing because a word of the query is absent from the corpus.
//
// Which arm decides also varies by question — across a session of real queries
// the deciding instrument was, in turn, the vocabulary (a frequency ratio
// settled a question before any search ran), the keyword arm, chunk ids, and the
// vector arm. It cannot be chosen in advance, so this reports all of them and
// leaves the judgement to the caller — which, for this tool, is a model well
// able to make it.

// ArmHit is one document as one arm ranked it.
type ArmHit struct {
	Slug    string   `json:"slug"`
	ID      int64    `json:"id"`
	Rank    int      `json:"rank"`
	Score   float64  `json:"score"`
	Preview string   `json:"preview,omitempty"`
	Folded  []string `json:"folded,omitempty"`
}

// Arm is one retrieval instrument's own answer, with the query it actually ran
// (which is not the query the caller typed once expansion or match-mode
// rewriting has been applied) and a note when it could not run at all.
type Arm struct {
	Name  string   `json:"name"`
	Query string   `json:"query,omitempty"`
	Note  string   `json:"note,omitempty"`
	Hits  []ArmHit `json:"hits"`
}

// Agreement is a document more than one arm returned. Two instruments reaching
// the same chunk by different routes is the strongest signal available here, and
// it is exactly what fusion hides by averaging it into a score.
type Agreement struct {
	Slug  string         `json:"slug"`
	ID    int64          `json:"id"`
	Arms  []string       `json:"arms"`
	Ranks map[string]int `json:"ranks"`
}

// ArmsResult is the whole report: per-arm answers, the corpus vocabulary behind
// the query, and where the arms agreed.
type ArmsResult struct {
	Query      string      `json:"query"`
	Arms       []Arm       `json:"arms"`
	Vocabulary []Expansion `json:"vocabulary,omitempty"`
	Agreement  []Agreement `json:"agreement,omitempty"`
}

// ArmsOpts configures a split search. Embedding empty disables the vector arm
// (with a note saying so, rather than silently returning fewer arms).
type ArmsOpts struct {
	Query        string
	Embedding    []float32
	Limit        int
	Metric       Metric
	Match        MatchMode
	Expand       int   // 0 = no vocabulary probe
	FoldAdjacent int64 // applied per arm
	PreviewRunes int   // 0 = no previews
}

// SearchArms runs each retrieval instrument separately and reports what each
// found, instead of fusing them into one ranking.
func SearchArms(db *sql.DB, o ArmsOpts) (ArmsResult, error) {
	if o.Limit <= 0 {
		o.Limit = 10
	}
	if o.Metric == "" {
		o.Metric = MetricCosine
	}
	if o.Match == "" {
		o.Match = MatchAny // arms are for questions; see MatchMode
	}
	out := ArmsResult{Query: o.Query}

	ftsQuery := BuildFTSQueryMode(o.Query, true, o.Match)
	if o.Expand > 0 && o.Query != "" {
		exps, err := ExpandQuery(db, o.Query, o.Expand)
		if err != nil {
			return out, err
		}
		out.Vocabulary = exps
		if len(exps) > 0 {
			ftsQuery = ExpandedFTSQueryMode(exps, o.Match)
		}
	}

	if o.Query != "" {
		arm := Arm{Name: "fts", Query: ftsQuery}
		if strings.TrimSpace(ftsQuery) == "" {
			// Every token was dropped. Saying so is the useful answer: it tells the
			// caller the corpus does not contain the words they used, which is a
			// different situation from "searched and found nothing".
			arm.Note = "no token of this query exists in the corpus (see vocabulary); nothing to match on"
		} else {
			hits, err := SearchFTS(db, ftsQuery, o.Limit, false)
			if err != nil {
				return out, err
			}
			arm.Hits = toArmHits(foldAdjacent(hits, o.FoldAdjacent), o.PreviewRunes, func(r Result) float64 { return r.FTSRank })
		}
		out.Arms = append(out.Arms, arm)
	}

	vec := Arm{Name: "vec"}
	if len(o.Embedding) == 0 {
		vec.Note = "no query embedding: pass --embed-model or --embedding to run this arm"
	} else {
		hits, err := SearchVec(db, o.Embedding, o.Limit, o.Metric, "")
		if err != nil {
			return out, err
		}
		vec.Hits = toArmHits(foldAdjacent(hits, o.FoldAdjacent), o.PreviewRunes, func(r Result) float64 { return r.VecDist })
	}
	out.Arms = append(out.Arms, vec)

	out.Agreement = agreementOf(out.Arms)
	return out, nil
}

func toArmHits(rs []Result, preview int, score func(Result) float64) []ArmHit {
	hits := make([]ArmHit, 0, len(rs))
	for i, r := range rs {
		h := ArmHit{Slug: r.Slug(), ID: r.ID, Rank: i + 1, Score: score(r), Folded: r.Folded}
		if preview > 0 {
			h.Preview = r.Preview(preview)
		}
		hits = append(hits, h)
	}
	return hits
}

// agreementOf collects documents returned by more than one arm, best (lowest)
// rank first, so the caller reads the corroborated hits before the single-arm
// ones.
func agreementOf(arms []Arm) []Agreement {
	seen := map[int64]*Agreement{}
	for _, a := range arms {
		for _, h := range a.Hits {
			ag, ok := seen[h.ID]
			if !ok {
				ag = &Agreement{Slug: h.Slug, ID: h.ID, Ranks: map[string]int{}}
				seen[h.ID] = ag
			}
			ag.Arms = append(ag.Arms, a.Name)
			ag.Ranks[a.Name] = h.Rank
		}
	}
	var out []Agreement
	for _, ag := range seen {
		if len(ag.Arms) > 1 {
			out = append(out, *ag)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return best(out[i].Ranks) < best(out[j].Ranks)
	})
	return out
}

func best(ranks map[string]int) int {
	b := 1 << 30
	for _, r := range ranks {
		if r < b {
			b = r
		}
	}
	return b
}
