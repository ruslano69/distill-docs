package knowledge

import (
	"database/sql"
	"strings"
	"unicode"
)

// Expansion is one query token and the corpus forms it resolved to.
//
// Dropped is kept separate rather than discarded so a caller can show what was
// left out. An expansion that silently widens a query is the mirror of a
// threshold that silently narrows one: both decide something invisible to the
// person asking.
type Expansion struct {
	Token   string `json:"token"`
	Forms   []Term `json:"forms"`
	Dropped []Term `json:"dropped,omitempty"`
	// Note explains an empty Forms, which a reader would otherwise have to guess
	// at: a token absent from the corpus and a token deliberately not expanded
	// look identical without it.
	Note string `json:"note,omitempty"`
	// Near holds vocabulary entries within an edit or two of a token the corpus
	// does not contain — a misspelling, or a declension expansion cannot reach.
	// Reported, never applied: searching for a word the caller did not write is
	// the same class of error as silently dropping one they did.
	Near []Term `json:"near,omitempty"`
}

// ExpandQuery rewrites a query into the vocabulary the corpus actually uses.
//
// For each token it reads the FTS dictionary for terms starting with that token
// and keeps the most frequent ones, so a single query form reaches every
// inflected form that exists: in a Russian corpus "рейзер" is seven distinct
// index tokens (рейзер, рейзера, рейзеров, рейзеры, рейзерство, рейзинг,
// рейзинга), and a query written in one of them finds a fraction of the
// documents.
//
// This is not thesaurus expansion: nothing is invented. Only forms present in
// this index are added, and each arrives with its document frequency and IDF.
// Weak keys (IDF below WeakKeyIDF) are moved to Dropped rather than added —
// they match so much of the corpus that including them would flood the result.
//
// The expansion is deliberately returned rather than applied: prefix matching is
// a crude stemmer (probing "машин" surfaces "машинально"), so the caller is
// expected to show what happened. A wrong expansion should be visible, not
// suspected.
//
// perToken caps the forms added per token (0 = 6). An explicit FTS5 expression
// is returned unexpanded — the caller wrote the query they meant.
func ExpandQuery(db *sql.DB, query string, perToken int) ([]Expansion, error) {
	if perToken <= 0 {
		perToken = 6
	}
	trimmed := strings.TrimSpace(query)
	if looksLikeFTSExpr(trimmed) {
		return nil, nil
	}

	var out []Expansion
	for _, raw := range strings.Fields(trimmed) {
		tok := trimQueryPunct(raw)
		if tok == "" {
			continue
		}
		if tok == "AND" || tok == "OR" || tok == "NOT" || strings.HasSuffix(tok, "*") {
			out = append(out, Expansion{Token: tok})
			continue
		}
		// Short tokens are not expanded: prefix matching on a function word
		// produces neighbours that share only spelling — "на" reaches "надо",
		// "нас", "над", "нам" — which is noise in the query and noise in the
		// report a caller reads to judge it.
		if len([]rune(tok)) < minExpandRunes {
			// Look the token up anyway: the caller still needs to know whether it
			// exists and how common it is, even though its prefix is not worth
			// following.
			e := Expansion{Token: tok, Note: "short token: exact match only, not expanded"}
			if terms, err := Suggest(db, tok, 4, true); err == nil {
				for _, t := range terms {
					if t.Term != strings.ToLower(tok) {
						continue
					}
					if t.Weak() {
						e.Dropped = append(e.Dropped, t)
					} else {
						e.Forms = append(e.Forms, t)
					}
				}
			}
			out = append(out, e)
			continue
		}
		// Ask for more than needed: weak forms are filtered after, and asking
		// for exactly perToken would let a couple of weak keys crowd out the
		// sharp forms that survive.
		terms, err := Suggest(db, tok, perToken*2, false)
		if err != nil {
			return nil, err
		}
		e := Expansion{Token: tok}
		lower := strings.ToLower(tok)
		if len(terms) == 0 {
			// Nothing in the index starts with this token. Before reporting it
			// absent, look for what the corpus does have nearby: the answer is
			// usually one letter away, and the dictionary is right here.
			near, err := NearTerms(db, tok, 5)
			if err != nil {
				return nil, err
			}
			e.Near = near
		}
		for _, t := range terms {
			// The term the caller actually typed is never dropped, however weak:
			// the filter exists to keep *added* forms from flooding the result,
			// not to overrule the question. Dropping it would silently answer a
			// different query — searching "он" would return only "она"/"оно".
			if t.Term == lower {
				e.Forms = append([]Term{t}, e.Forms...)
				continue
			}
			if t.Weak() {
				e.Dropped = append(e.Dropped, t)
				continue
			}
			if len(e.Forms) < perToken {
				e.Forms = append(e.Forms, t)
			}
		}
		out = append(out, e)
	}
	return out, nil
}

// ExpandedFTSQuery renders expansions as an FTS5 MATCH expression: the forms of
// one token are OR-ed together inside a group, and the groups are joined with an
// explicit AND. The AND cannot be left implicit: FTS5 accepts juxtaposition only
// between bare phrases, and `("a" OR "b") "c"` is a syntax error — found by
// running the evaluation harness, after unit tests that checked the string's
// shape but never sent it to SQLite. A
// token that matched no vocabulary falls back to itself, so a typo or a word
// genuinely absent from the corpus still produces the same zero-hit answer it
// would have without expansion — rather than silently vanishing from the query
// and widening it to whatever remains.
// MatchMode selects how the query's tokens are combined.
//
// MatchAll (FTS5's default, and the historical behaviour) requires every token
// in the same chunk. That is right for a keyword query and fatal for a
// question: "чем занимаются обдиралы" returns nothing, not because the corpus
// lacks the coined word — it has it — but because "чем" and "занимаются" are
// not in that chunk. Requiring all tokens also discards the purpose of BM25,
// which exists to rank *partial* matches.
//
// MatchAny ORs the tokens and lets BM25 rank. It is the right default for
// natural-language input and the wrong one for a precise lookup.
// minExpandRunes is the shortest token worth expanding by prefix. Below it the
// prefix carries no morphology, only spelling.
const minExpandRunes = 4

type MatchMode string

const (
	MatchAll MatchMode = "all"
	MatchAny MatchMode = "any"
)

func ExpandedFTSQuery(exps []Expansion) string {
	return ExpandedFTSQueryMode(exps, MatchAll)
}

// ExpandedFTSQueryMode is ExpandedFTSQuery with the token-combining rule chosen
// explicitly.
func ExpandedFTSQueryMode(exps []Expansion, mode MatchMode) string {
	groups := make([]string, 0, len(exps))
	for _, e := range exps {
		if e.Token == "AND" || e.Token == "OR" || e.Token == "NOT" || strings.HasSuffix(e.Token, "*") {
			groups = append(groups, e.Token)
			continue
		}
		if len(e.Forms) == 0 {
			// Under OR a term that matches nothing contributes nothing, and a term
			// dropped for being too common contributes noise — so neither is worth
			// emitting. Under AND the token must stay: removing it would widen the
			// query to whatever the remaining tokens matched.
			if mode == MatchAny {
				continue
			}
			groups = append(groups, quoteFTS(e.Token))
			continue
		}
		parts := make([]string, 0, len(e.Forms))
		for _, f := range e.Forms {
			parts = append(parts, quoteFTS(f.Term))
		}
		if len(parts) == 1 {
			groups = append(groups, parts[0])
			continue
		}
		groups = append(groups, "("+strings.Join(parts, " OR ")+")")
	}
	join := " AND "
	if mode == MatchAny {
		join = " OR "
	}
	return strings.Join(groups, join)
}

// BuildFTSQueryMode is BuildFTSQuery with the token-combining rule chosen
// explicitly; see MatchMode for why "all" is a poor default for questions.
func BuildFTSQueryMode(query string, prefix bool, mode MatchMode) string {
	built := BuildFTSQuery(query, prefix)
	if mode != MatchAny || looksLikeFTSExpr(strings.TrimSpace(query)) {
		return built
	}
	toks := strings.Fields(built)
	if len(toks) < 2 {
		return built
	}
	return strings.Join(toks, " OR ")
}

// quoteFTS wraps a term as an FTS5 string literal so punctuation in it cannot
// be read as query syntax.
func quoteFTS(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// looksLikeFTSExpr reports whether the query is already an explicit FTS5
// expression that must be passed through untouched.
func looksLikeFTSExpr(trimmed string) bool {
	return strings.HasPrefix(trimmed, `"`) ||
		strings.ContainsAny(trimmed, `()`) ||
		strings.Contains(trimmed, " AND ") ||
		strings.Contains(trimmed, " OR ") ||
		strings.Contains(trimmed, " NOT ")
}

// trimQueryPunct strips the punctuation a written question carries into its
// tokens. Splitting on whitespace alone leaves it attached, and the FTS
// tokenizer never produces such a term — so the most valuable word of a query
// can be reported as absent from the corpus and dropped from the search.
// Observed on "кто спас Снеера, обеспечив номером в отеле": the proper name
// arrived as "Снеера," and the vocabulary report announced, of a name in 75
// documents, that there was no such term.
//
// Only leading and trailing punctuation goes. Interior marks are part of real
// corpus tokens (comp-3, qwen3-embedding:4b), and an FTS wildcard is deliberate.
func trimQueryPunct(tok string) string {
	return strings.TrimFunc(tok, func(r rune) bool {
		if r == '*' {
			return false
		}
		return unicode.IsPunct(r) || unicode.IsSpace(r) || unicode.IsSymbol(r)
	})
}
