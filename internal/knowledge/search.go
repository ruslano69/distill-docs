package knowledge

import (
	"database/sql"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Filter scopes a search to a subset of the corpus before ranking: an exact
// doc type, a role (whole-tag membership in role_tags), and/or a topic facet.
// Empty fields impose no constraint. Pushed into SQL so scoping happens on the
// candidate set, not by dropping an over-fetched pool.
type Filter struct{ Type, Role, Topic string }

// where builds the extra WHERE conditions for f over columns qualified by
// prefix (e.g. "d." when docs is aliased, "" otherwise).
func (f Filter) where(prefix string) (string, []any) {
	var conds []string
	var args []any
	if f.Type != "" {
		conds = append(conds, prefix+"type = ?")
		args = append(args, f.Type)
	}
	if f.Topic != "" {
		conds = append(conds, prefix+"topic = ?")
		args = append(args, f.Topic)
	}
	if f.Role != "" {
		conds = append(conds, "(',' || "+prefix+"role_tags || ',') LIKE ('%,' || ? || ',%')")
		args = append(args, f.Role)
	}
	return strings.Join(conds, " AND "), args
}

// Metric selects the distance function used for vector search.
type Metric string

const (
	MetricCosine Metric = "cosine"
	MetricL2     Metric = "l2"
)

func (m Metric) sqlFunc() string {
	if m == MetricL2 {
		return "vec_distance_l2"
	}
	return "vec_distance_cosine"
}

// Preview returns a keyword-in-context excerpt for displaying a search result:
// the FTS Snippet when the result came from a keyword match (already centered
// on the match, token-safe), or else a rune-safe truncation of Content — never
// a byte-index slice, which can split a multi-byte rune (Cyrillic/CJK/etc) and
// print U+FFFD. maxRunes bounds the fallback path only; the FTS snippet's own
// length is controlled by ftsSnippetTokens at query time.
func (r Result) Preview(maxRunes int) string {
	if r.Snippet != "" {
		return strings.ReplaceAll(r.Snippet, "\n", " ")
	}
	flat := strings.ReplaceAll(r.Content, "\n", " ")
	runes := []rune(flat)
	if len(runes) <= maxRunes {
		return flat
	}
	return string(runes[:maxRunes]) + "..."
}

// BuildFTSQuery transforms a plain query string into an FTS5 MATCH expression.
//
// Rules:
//   - Tokens that look like raw FTS5 operators (AND, OR, NOT, quoted phrases,
//     existing prefix wildcards) are passed through unchanged so callers can
//     write explicit boolean queries.
//   - All other plain tokens get a trailing "*" (prefix match) when prefix=true,
//     so "call graph" → "call* graph*" and matches callgraph, callback, etc.
//   - Special FTS5 characters inside plain tokens are escaped with double-quotes
//     so they don't corrupt the MATCH syntax.
func BuildFTSQuery(query string, prefix bool) string {
	// If the query looks like an explicit FTS5 expression, return it as-is:
	// starts with a phrase quote, contains grouping parens, or uses boolean operators.
	trimmed := strings.TrimSpace(query)
	if looksLikeFTSExpr(trimmed) {
		return trimmed
	}

	if !prefix {
		return trimmed
	}

	tokens := strings.Fields(trimmed)
	out := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		// Already has wildcard or is a bare operator word — keep as-is.
		if strings.HasSuffix(tok, "*") || tok == "AND" || tok == "OR" || tok == "NOT" {
			out = append(out, tok)
			continue
		}
		// Escape any FTS5-special characters by wrapping in double quotes,
		// then append the prefix wildcard outside the quotes.
		safe := `"` + strings.ReplaceAll(tok, `"`, `""`) + `"` + "*"
		out = append(out, safe)
	}
	return strings.Join(out, " ")
}

// ftsSnippetTokens is the number of tokens SQLite's snippet() includes around
// the match — enough context to see why a chunk matched without dumping the
// whole (possibly 800-rune) chunk.
const ftsSnippetTokens = 16

// SearchFTS performs full-text keyword search via FTS5 / BM25.
// Set prefix=true to automatically append wildcard "*" to each plain token.
//
// Each result carries a Snippet: a keyword-in-context excerpt built by
// SQLite's snippet() function, which operates on the tokenizer's token
// boundaries (never mid-word, never mid-UTF-8-rune — Cyrillic/CJK/etc are
// safe). Column -1 lets FTS5 pick whichever indexed column (title or content)
// actually contains the match, so the excerpt centers on it instead of always
// showing the start of the chunk.
func SearchFTS(db *sql.DB, query string, limit int, prefix bool) ([]Result, error) {
	return searchFTSFiltered(db, query, limit, prefix, Filter{})
}

// searchFTSFiltered is SearchFTS plus an optional facet Filter pushed into the
// WHERE clause, and it loads the ranking columns (topic/priority/pinned/
// supersedes) the Search re-scoring layer needs.
func searchFTSFiltered(db *sql.DB, query string, limit int, prefix bool, f Filter) ([]Result, error) {
	ftsQuery := BuildFTSQuery(query, prefix)
	// An empty MATCH is a syntax error, not an empty result. It is reachable
	// whenever every token of a question is dropped — absent from the corpus, or
	// too common to be worth OR-ing — which is an ordinary outcome, not a bug in
	// the caller. Observed on a query naming a place the corpus spells
	// differently: nothing was left to search for, and FTS5 failed the whole
	// search instead of finding nothing.
	if strings.TrimSpace(ftsQuery) == "" {
		return nil, nil
	}
	q := `
		SELECT d.id, d.title, d.content, d.type, d.created_at, d.metadata,
		       COALESCE(d.author,''), COALESCE(d.role_tags,''), COALESCE(d.source_version,''),
		       COALESCE(d.topic,''), COALESCE(d.priority,0), COALESCE(d.pinned,0), COALESCE(d.supersedes,0),
		       bm25(docs_fts) AS rank,
		       snippet(docs_fts, -1, '**', '**', '...', ?) AS snip
		FROM docs_fts
		JOIN docs d ON docs_fts.rowid = d.id
		WHERE docs_fts MATCH ?`
	args := []any{ftsSnippetTokens, ftsQuery}
	if cond, fargs := f.where("d."); cond != "" {
		q += " AND " + cond
		args = append(args, fargs...)
	}
	q += " ORDER BY rank LIMIT ?"
	args = append(args, limit)

	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []Result
	for rows.Next() {
		var r Result
		var pinned int
		if err = rows.Scan(
			&r.ID, &r.Title, &r.Content, &r.Type, &r.CreatedAt, &r.Metadata,
			&r.Author, &r.RoleTags, &r.SourceVersion,
			&r.Topic, &r.Priority, &pinned, &r.Supersedes,
			&r.FTSRank, &r.Snippet,
		); err != nil {
			return nil, err
		}
		r.Pinned = pinned != 0
		results = append(results, r)
	}
	return results, rows.Err()
}

// SearchVec performs vector similarity search. The distance function runs
// inside SQLite via a registered custom function — no bulk BLOB loading into Go.
// Pass docType="" to search all types; pass a non-empty string to pre-filter.
func SearchVec(db *sql.DB, embedding []float32, limit int, metric Metric, docType string) ([]Result, error) {
	return searchVecFiltered(db, embedding, limit, metric, Filter{Type: docType})
}

// searchVecFiltered is SearchVec with a full facet Filter and the ranking
// columns loaded (topic/priority/pinned/supersedes).
func searchVecFiltered(db *sql.DB, embedding []float32, limit int, metric Metric, f Filter) ([]Result, error) {
	blob := float32SliceToBlob(embedding)
	fn := metric.sqlFunc()

	q := `SELECT d.id, d.title, d.content, d.type, d.created_at, d.metadata,
	       COALESCE(d.author,''), COALESCE(d.role_tags,''), COALESCE(d.source_version,''),
	       COALESCE(d.topic,''), COALESCE(d.priority,0), COALESCE(d.pinned,0), COALESCE(d.supersedes,0),
	       ` + fn + `(v.embedding, ?) AS dist
	FROM docs d
	JOIN docs_vec v ON v.doc_id = d.id`
	args := []any{blob}
	if cond, fargs := f.where("d."); cond != "" {
		q += " WHERE " + cond
		args = append(args, fargs...)
	}
	q += " ORDER BY dist LIMIT ?"
	args = append(args, limit)

	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []Result
	for rows.Next() {
		var r Result
		var pinned int
		if err = rows.Scan(
			&r.ID, &r.Title, &r.Content, &r.Type, &r.CreatedAt, &r.Metadata,
			&r.Author, &r.RoleTags, &r.SourceVersion,
			&r.Topic, &r.Priority, &pinned, &r.Supersedes,
			&r.VecDist,
		); err != nil {
			return nil, err
		}
		r.Pinned = pinned != 0
		results = append(results, r)
	}
	return results, rows.Err()
}

// SearchRegex scans all documents and returns those whose title or content
// matches the Go regular expression pattern. Results are ordered by title.
// docType="" matches all types.
func SearchRegex(db *sql.DB, pattern string, limit int, docType string) ([]Result, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}

	var sb strings.Builder
	sb.WriteString(`SELECT id, title, content, type, created_at, metadata,
		COALESCE(author,''), COALESCE(role_tags,''), COALESCE(source_version,'') FROM docs`)
	args := []any{}
	if docType != "" {
		sb.WriteString(" WHERE type = ?")
		args = append(args, docType)
	}
	sb.WriteString(" ORDER BY id")

	rows, err := db.Query(sb.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []Result
	for rows.Next() {
		var r Result
		if err = rows.Scan(&r.ID, &r.Title, &r.Content, &r.Type, &r.CreatedAt, &r.Metadata,
			&r.Author, &r.RoleTags, &r.SourceVersion); err != nil {
			return nil, err
		}
		if re.MatchString(r.Title) || re.MatchString(r.Content) {
			results = append(results, r)
			if limit > 0 && len(results) >= limit {
				break
			}
		}
	}
	return results, rows.Err()
}

// Match is one distinct regex match found across the corpus by Enumerate: the
// matched text, how many documents contain it, and how many times it occurs
// in total.
type Match struct {
	Value string `json:"value"`
	Docs  int    `json:"docs"`
	Count int    `json:"count"`
}

// Enumerate is the completeness-audit primitive from
// docs/distill-server/HOW_TO_USE.md step 4: "did I miss a category" —
// distinct from SearchRegex, which returns whole matching *documents*.
// Enumerate extracts every distinct substring the pattern matches across the
// whole corpus (title+content) and tallies it, so a question like "which
// PB_Cipher_* constants actually exist in this corpus" is answered directly
// instead of by guessing a candidate list and checking each one. This is the
// first-class replacement for `search --json | grep -o <pattern> | sort -u`.
//
// Results are sorted by Count descending, then Value ascending, and capped at
// limit (0 or negative = no cap). A pattern that matches empty strings (e.g.
// unanchored `.*`) will produce one match per position and is the caller's
// own responsibility — Enumerate does not special-case it.
func Enumerate(db *sql.DB, pattern string, limit int) ([]Match, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}

	rows, err := db.Query(`SELECT title, content FROM docs`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	counts := map[string]int{}
	docFreq := map[string]int{}
	for rows.Next() {
		var title, content string
		if err := rows.Scan(&title, &content); err != nil {
			return nil, err
		}
		matches := re.FindAllString(title+"\n"+content, -1)
		seenInDoc := map[string]bool{}
		for _, m := range matches {
			counts[m]++
			if !seenInDoc[m] {
				docFreq[m]++
				seenInDoc[m] = true
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]Match, 0, len(counts))
	for v, c := range counts {
		out = append(out, Match{Value: v, Docs: docFreq[v], Count: c})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Value < out[j].Value
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// SearchHybrid combines FTS5 and vector results via Reciprocal Rank Fusion.
// Pass query="" to skip FTS; pass nil/empty embedding to skip vector.
// prefix controls whether plain FTS tokens get auto-wildcard expansion.
func SearchHybrid(db *sql.DB, query string, embedding []float32, limit int, metric Metric, docType string, prefix bool) ([]Result, error) {
	const rrfK = 60
	fetch := limit * 3
	if fetch < 30 {
		fetch = 30
	}

	scores := map[int64]float64{}
	byID := map[int64]Result{}

	if query != "" {
		// searchFTSFiltered, not the unfiltered SearchFTS: the vec arm below
		// filters by docType, and this arm must match — an unfiltered FTS side
		// let RRF fuse in documents of any type, defeating a caller-requested
		// docType even when the vec side correctly honored it.
		fts, err := searchFTSFiltered(db, query, fetch, prefix, Filter{Type: docType})
		if err != nil {
			return nil, err
		}
		for i, r := range fts {
			scores[r.ID] += 1.0 / float64(rrfK+i+1)
			byID[r.ID] = r
		}
	}

	if len(embedding) > 0 {
		vec, err := SearchVec(db, embedding, fetch, metric, docType)
		if err != nil {
			return nil, err
		}
		for i, r := range vec {
			scores[r.ID] += 1.0 / float64(rrfK+i+1)
			if _, exists := byID[r.ID]; !exists {
				byID[r.ID] = r
			}
		}
	}

	results := make([]Result, 0, len(scores))
	for id, score := range scores {
		r := byID[id]
		r.HybridScore = score
		results = append(results, r)
	}
	sort.Slice(results, func(i, j int) bool {
		return results[i].HybridScore > results[j].HybridScore
	})
	if limit > 0 && len(results) > limit {
		results = results[:limit]
	}
	return results, nil
}

// RankOpts are the re-scoring signals applied over the retrieved candidate set
// (Stage 1). All-zero (the default) leaves ordering identical to plain
// retrieval, so callers opt into ranking rather than having it imposed.
type RankOpts struct {
	RecencyWindow     time.Duration      // linear window; 0 = recency off
	RecencyWeight     float64            // weight on the recency term
	PriorityWeight    float64            // weight on the numeric priority attribute
	TypePriority      map[string]float64 // additive per-type boost
	PinnedBoost       float64            // additive boost when a doc is pinned
	RoleAffinity      float64            // additive boost when role_tags ∋ Filter.Role
	ExcludeSuperseded bool               // drop docs another doc supersedes
}

// term is the multiplicative boost Σ folded onto one result's base score.
func (rk RankOpts) term(r Result, role string, now int64) float64 {
	var t float64
	if rk.RecencyWindow > 0 && rk.RecencyWeight != 0 {
		// linear window: full weight at age 0, zero at/after the window.
		w := 1 - float64(now-r.CreatedAt)/rk.RecencyWindow.Seconds()
		if w < 0 {
			w = 0
		} else if w > 1 {
			w = 1
		}
		t += rk.RecencyWeight * w
	}
	if rk.PriorityWeight != 0 {
		t += rk.PriorityWeight * r.Priority
	}
	if b, ok := rk.TypePriority[r.Type]; ok {
		t += b
	}
	if rk.PinnedBoost != 0 && r.Pinned {
		t += rk.PinnedBoost
	}
	if rk.RoleAffinity != 0 && role != "" && strings.Contains(","+r.RoleTags+",", ","+role+",") {
		t += rk.RoleAffinity
	}
	return t
}

// SearchOpts configures the unified Search entry point.
type SearchOpts struct {
	Query     string
	Embedding []float32
	Mode      string // "fts" | "vec" | "hybrid" (default "hybrid")
	Metric    Metric
	Limit     int
	Prefix    bool
	Filter    Filter
	Rank      RankOpts
	Now       int64 // 0 => time.Now().Unix(); injectable for deterministic tests
	// GraphExpand > 0 turns on Stage-3 graph-aware retrieval: after ranking,
	// each returned Result is annotated with up to this many typed L2 relations
	// (supersedes/contradicts/elaborates/...) incident to it, oriented relative
	// to the hit. 0 (default) leaves Result.Relations nil — identical to today.
	GraphExpand int
	// Cluster collapses results the graph marks as `duplicates` of a
	// higher-ranked result, folding the lower one away (recorded in
	// Result.Folded) so the top-N isn't several copies of one fact. Off by
	// default — the result list is then exactly the ranked order.
	Cluster bool

	// Context, when > 0, attaches that many chunks on each side of every returned
	// hit. See Result.Context: retrieval finds the chunk that resembles the
	// query, which is not always the chunk holding the answer.
	Context int

	// FoldAdjacent collapses runs of neighbouring chunks (ids within this gap)
	// into their best-scoring member before truncation, so k slots hold k
	// distinct passages instead of one passage repeated. 0 (default) leaves the
	// ranked list untouched. See foldAdjacent for the measurements behind it.
	FoldAdjacent int64
}

// Search is the unified re-scoring entry point (Stage 1). It retrieves a
// candidate pool via the FTS/vector primitives (scoped by Filter), fuses
// multi-arm results with position-based RRF, drops superseded docs, then folds
// the recency/priority/type/pinned/role signals onto each candidate's base
// score. A zero RankOpts leaves the order identical to plain retrieval.
// clusterByDuplicates collapses results linked by a `duplicates` edge into
// their highest-ranked member. Ranked input is walked in order; the first time a
// document is seen it survives and absorbs any of its duplicate peers that are
// also in the result set and not yet absorbed (recording their slugs in
// Folded). A higher-ranked duplicate always absorbs a lower one, because the
// higher is processed first and marks the lower absorbed before it is reached.
// Only duplicates that both appear in the candidate pool are folded — the goal
// is de-crowding the result list, not chasing edges out to unretrieved docs.
func clusterByDuplicates(db *sql.DB, ranked []Result) ([]Result, error) {
	if len(ranked) < 2 {
		return ranked, nil
	}
	inPool := make(map[int64]bool, len(ranked))
	slug := make(map[int64]string, len(ranked))
	for _, r := range ranked {
		inPool[r.ID] = true
		slug[r.ID] = r.Slug()
	}

	rows, err := db.Query(`SELECT src, dst FROM edges WHERE kind='duplicates'`)
	if err != nil {
		return nil, err
	}
	adj := map[int64][]int64{}
	for rows.Next() {
		var s, d int64
		if err := rows.Scan(&s, &d); err != nil {
			rows.Close()
			return nil, err
		}
		if inPool[s] && inPool[d] && s != d {
			adj[s] = append(adj[s], d)
			adj[d] = append(adj[d], s) // duplicates is semantically symmetric
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(adj) == 0 {
		return ranked, nil
	}

	absorbed := map[int64]bool{}
	out := make([]Result, 0, len(ranked))
	for _, r := range ranked {
		if absorbed[r.ID] {
			continue
		}
		for _, dup := range adj[r.ID] {
			if !absorbed[dup] {
				absorbed[dup] = true
				r.Folded = append(r.Folded, slug[dup])
			}
		}
		out = append(out, r)
	}
	return out, nil
}

func Search(db *sql.DB, o SearchOpts) ([]Result, error) {
	const rrfK = 60
	limit := o.Limit
	if limit <= 0 {
		limit = 10
	}
	fetch := limit * 5 // over-fetch so re-ranking has room to reorder
	if fetch < 50 {
		fetch = 50
	}
	now := o.Now
	if now == 0 {
		now = time.Now().Unix()
	}

	base := map[int64]float64{}
	byID := map[int64]Result{}
	addArm := func(rs []Result) {
		for i, r := range rs {
			base[r.ID] += 1.0 / float64(rrfK+i+1)
			if _, ok := byID[r.ID]; !ok {
				byID[r.ID] = r
			}
		}
	}

	mode := o.Mode
	if mode == "" {
		mode = "hybrid"
	}
	switch mode {
	case "fts":
		rs, err := searchFTSFiltered(db, o.Query, fetch, o.Prefix, o.Filter)
		if err != nil {
			return nil, err
		}
		addArm(rs)
	case "vec":
		if len(o.Embedding) == 0 {
			return nil, fmt.Errorf("vec mode requires an embedding")
		}
		rs, err := searchVecFiltered(db, o.Embedding, fetch, o.Metric, o.Filter)
		if err != nil {
			return nil, err
		}
		addArm(rs)
	default: // hybrid
		if o.Query != "" {
			rs, err := searchFTSFiltered(db, o.Query, fetch, o.Prefix, o.Filter)
			if err != nil {
				return nil, err
			}
			addArm(rs)
		}
		if len(o.Embedding) > 0 {
			rs, err := searchVecFiltered(db, o.Embedding, fetch, o.Metric, o.Filter)
			if err != nil {
				return nil, err
			}
			addArm(rs)
		}
	}

	var superseded map[int64]bool
	if o.Rank.ExcludeSuperseded {
		superseded = map[int64]bool{}
		rows, err := db.Query(`SELECT supersedes FROM docs WHERE supersedes IS NOT NULL AND supersedes != 0`)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			superseded[id] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	results := make([]Result, 0, len(base))
	for id, b := range base {
		if superseded[id] {
			continue
		}
		r := byID[id]
		r.Score = b * (1 + o.Rank.term(r, o.Filter.Role, now))
		results = append(results, r)
	}
	sort.Slice(results, func(i, j int) bool { return results[i].Score > results[j].Score })

	// Stage-3 clustering: fold duplicate hits into their highest-ranked
	// representative before truncating, so a cluster of near-identical docs
	// occupies one slot in the top-N instead of crowding it out.
	if o.Cluster {
		clustered, err := clusterByDuplicates(db, results)
		if err != nil {
			return nil, err
		}
		results = clustered
	}

	// Deterministic folding runs after the graph-based one: where the digester
	// found real duplicates it has already spoken, and this catches the far more
	// common case it never sees — the same passage returned as three chunks.
	results = foldAdjacent(results, o.FoldAdjacent)

	if len(results) > limit {
		results = results[:limit]
	}

	// Stage-3 graph-aware retrieval: annotate the (already truncated) top hits
	// with their typed L2 relations. Done after truncation so we expand only the
	// docs we return — O(limit) edge lookups, not the whole candidate pool.
	if o.GraphExpand > 0 {
		for i := range results {
			rels, err := relationsFor(db, results[i].ID, o.GraphExpand)
			if err != nil {
				return nil, err
			}
			results[i].Relations = rels
		}
	}

	// Neighbourhood fetch, also after truncation: only the hits actually returned
	// are expanded, so the cost is O(limit) and not O(candidate pool).
	if o.Context > 0 {
		for i := range results {
			around, err := ReadRange(db, results[i].ID, o.Context)
			if err != nil {
				return nil, err
			}
			ctx := make([]Doc, 0, len(around))
			for _, d := range around {
				if d.ID != results[i].ID {
					ctx = append(ctx, d)
				}
			}
			results[i].Context = ctx
		}
	}
	return results, nil
}

// foldAdjacent collapses runs of neighbouring chunks in a ranked result list
// into their best-scoring member, recording the folded slugs on it.
//
// Vector retrieval returns a *place*, not a set of occurrences: the cosine
// neighbours of a chunk are largely its physical neighbours, because chunks
// overlap and a scene shares its vocabulary with itself. Measured on a novel,
// vector results averaged 1.0 adjacent pair per query against 0.5 for keyword
// search, and one query spent five of five slots on two passages.
//
// That blur is not simply waste — the neighbour usually carries the same answer,
// which is why scoring the same runs with a ±1 tolerance lifted hit@5 from 0.833
// to 0.917 on one set and from 0.875 to 1.000 on another. The cost is variety:
// a run occupying k slots hides k-1 other passages. Folding keeps the answer and
// returns the slots.
//
// Unlike clusterByDuplicates this needs no graph and no LLM: ids are assigned in
// ingest order, so |a-b| <= gap approximates "same passage" for free. The same
// approximation (and the same limitation on corpora built from many small
// ingests) as digest's --clarify-gap.
func foldAdjacent(ranked []Result, gap int64) []Result {
	if gap <= 0 || len(ranked) < 2 {
		return ranked
	}
	kept := make([]Result, 0, len(ranked))
	// ranked is in score order; the first member of a run seen here is its
	// best-scoring one, so later neighbours fold into it rather than the reverse.
	for _, r := range ranked {
		folded := false
		for i := range kept {
			if d := kept[i].ID - r.ID; d <= gap && -d <= gap {
				kept[i].Folded = append(kept[i].Folded, r.Slug())
				folded = true
				break
			}
		}
		if !folded {
			kept = append(kept, r)
		}
	}
	return kept
}
