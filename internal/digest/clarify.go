package digest

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ruslano69/distill-docs/internal/knowledge"
	"github.com/ruslano69/distill-docs/internal/llm"
)

// Clarify is the on-demand counterpart to a digest pass: instead of classifying
// every pair in the corpus ahead of any question, it asks about the handful of
// documents a search actually returned, and asks only what is worth the cost.
//
// Two measurements motivate it. First, a full pass buys almost nothing: on a
// 4382-turn transcript corpus 56% of the edges were `same_topic`/`elaborates`,
// and on a novel 98.8% were — hours of GPU to be told the chunks come from the
// same corpus. Second, and worse, **not one pair out of 2538 was ever answered
// "none"**: forced to pick from six labels, the model always picks something,
// so the generic labels are not a finding but an artifact of the question.
//
// So Clarify asks a narrow question with an honest way out: does one of these
// two contradict or supersede the other, or neither? `none` is the expected
// answer, not a failure.
//
// Nothing here is written to the database. A judgement made about two documents
// because they co-occurred in one result set is evidence about that result set,
// not a general fact about the corpus, and storing it as an edge would let it
// be read later as one.

// ConflictKinds are the only relations Clarify asks about — the two that state
// something a reader must act on. The others (elaborates, same_topic,
// duplicates, depends_on) are either obvious from the results themselves or
// were measured to be noise.
var ConflictKinds = []string{"contradicts", "supersedes"}

// Conflict is one clarified pair. Kind is "" when the model found neither
// relation, in which case the pair is dropped before returning.
type Conflict struct {
	A, B       int64   `json:"-"`
	ASlug      string  `json:"a"`
	BSlug      string  `json:"b"`
	Kind       string  `json:"kind"`
	Confidence float64 `json:"confidence"`
	Rationale  string  `json:"rationale"`
}

// ConflictChecker is the narrow classifier behind Clarify — an interface so
// tests drive it without an LLM.
type ConflictChecker interface {
	Enabled() bool
	Check(ctx context.Context, a, b knowledge.Doc) (Conflict, error)
}

// LLMConflictChecker is the production ConflictChecker.
type LLMConflictChecker struct{ Client *llm.Client }

func (l LLMConflictChecker) Enabled() bool { return l.Client.Enabled() }

func (l LLMConflictChecker) Check(ctx context.Context, a, b knowledge.Doc) (Conflict, error) {
	raw, err := l.Client.GenerateJSON(ctx, conflictPrompt, buildPrompt(a, b), conflictSchema)
	if err != nil {
		return Conflict{}, err
	}
	var rr rawRelation
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &rr); err != nil {
		return Conflict{}, fmt.Errorf("parse conflict JSON %q: %w", truncate(raw, 200), err)
	}
	kind := strings.ToLower(strings.TrimSpace(rr.Kind))
	if kind != "contradicts" && kind != "supersedes" {
		return Conflict{}, nil // "none", or anything unrecognised, means no finding
	}
	conf := 0.0
	if rr.Confidence != nil {
		conf = *rr.Confidence
	}
	// b_to_a means B is the subject; report the pair in that order so the
	// rationale and the printed direction cannot disagree.
	c := Conflict{A: a.ID, B: b.ID, Kind: kind, Confidence: conf, Rationale: rr.Rationale}
	if rr.Direction == "b_to_a" {
		c.A, c.B = b.ID, a.ID
	}
	return c, nil
}

// ClarifyOpts bounds the work. MaxDocs caps how many of the top results are
// cross-checked — the pair count is quadratic in it, and the whole point of
// this path is a cost known before it is paid.
type ClarifyOpts struct {
	MaxDocs       int                        // default 5 => at most 10 pairs
	MinConfidence float64                    // findings below this are dropped (default 0.5)
	Progress      func(done, total int)      // optional status line
	Now           func() int64               // unused today; kept for parity with Options
	Slug          func(knowledge.Doc) string // how to label a doc (default Doc.Slug)

	// MinIDGap skips pairs whose ids are closer than this, because the dominant
	// false positive on both corpora measured was adjacency, not disagreement:
	// consecutive chunks of one explanation differ in detail and get called
	// contradictory, and consecutive turns of a conversation ("I will check" /
	// "checked") get called supersession. Ids are assigned in ingest order, so
	// closeness approximates "same passage" for free.
	//
	// Default 2 (immediate neighbours only). 1 disables the guard. The
	// approximation is imperfect on a corpus built from many small ingests,
	// where unrelated documents can land on adjacent ids.
	MinIDGap int64
}

// Clarify cross-checks the given documents pairwise and returns only the pairs
// where the model found a contradiction or a supersession.
func Clarify(ctx context.Context, c ConflictChecker, docs []knowledge.Doc, opts ClarifyOpts) ([]Conflict, error) {
	if !c.Enabled() {
		return nil, errDisabled
	}
	if opts.MaxDocs <= 0 {
		opts.MaxDocs = 5
	}
	if opts.MinConfidence == 0 {
		opts.MinConfidence = 0.5
	}
	slug := opts.Slug
	if slug == nil {
		slug = func(d knowledge.Doc) string { return d.Slug() }
	}
	if len(docs) > opts.MaxDocs {
		docs = docs[:opts.MaxDocs]
	}
	if opts.MinIDGap == 0 {
		opts.MinIDGap = 2
	}
	if len(docs) < 2 {
		return nil, nil
	}

	// Pairs are enumerated once, up front, so the progress total is the work
	// actually planned rather than the work before the guard removed some of it.
	type pair struct{ i, j int }
	var pairs []pair
	for i := 0; i < len(docs); i++ {
		for j := i + 1; j < len(docs); j++ {
			if gap := docs[i].ID - docs[j].ID; gap < opts.MinIDGap && -gap < opts.MinIDGap {
				continue
			}
			pairs = append(pairs, pair{i, j})
		}
	}

	total := len(pairs)
	done := 0
	var out []Conflict
	{
		for _, pr := range pairs {
			i, j := pr.i, pr.j
			done++
			if opts.Progress != nil {
				opts.Progress(done, total)
			}
			f, err := c.Check(ctx, docs[i], docs[j])
			if err != nil {
				// One bad answer must not lose the findings already made: this
				// runs inside a user's search, not a batch job that can resume.
				continue
			}
			if f.Kind == "" || f.Confidence < opts.MinConfidence {
				continue
			}
			byID := map[int64]knowledge.Doc{docs[i].ID: docs[i], docs[j].ID: docs[j]}
			f.ASlug, f.BSlug = slug(byID[f.A]), slug(byID[f.B])
			out = append(out, f)
		}
	}
	return out, nil
}

const conflictPrompt = `You are checking whether two documents, both returned by the same search, disagree in a way the reader must know about. Answer with exactly one of:

- contradicts: they make claims that cannot both be true
- supersedes: one explicitly replaces or obsoletes the other — the subject must CONTAIN the replacement language ("deprecated", "no longer used", "replaces X", "use Y instead"). A later date alone is NOT evidence. A question followed by its answer, an announced action followed by its completion, or a plan followed by its result are NOT supersession: they are the normal order of a conversation.
- none: neither. Documents that merely share a subject, elaborate on each other, repeat each other, or follow one another in sequence are "none".

"none" is the expected answer for most pairs. Only report a finding you can justify by quoting the specific words that create the conflict.

Respond with STRICT JSON only, in exactly this field order:
{"rationale":"<one sentence naming the subject document and the specific wording that creates the conflict>","kind":"contradicts"|"supersedes"|"none","direction":"a_to_b"|"b_to_a","confidence":<0..1>}

"direction" names the subject→object order (a_to_b means "A <kind> B") and MUST match the document you named as the subject in your rationale. For contradicts, use a_to_b.`

var conflictSchema = buildConflictSchema()

func buildConflictSchema() json.RawMessage {
	kinds := append(append([]string{}, ConflictKinds...), KindNone)
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"rationale":  map[string]any{"type": "string"},
			"kind":       map[string]any{"type": "string", "enum": kinds},
			"direction":  map[string]any{"type": "string", "enum": []string{"a_to_b", "b_to_a"}},
			"confidence": map[string]any{"type": "number"},
		},
		"required": []string{"rationale", "kind", "direction", "confidence"},
	}
	b, err := json.Marshal(schema)
	if err != nil {
		panic("digest: conflictSchema must marshal: " + err.Error()) // unreachable: static input
	}
	return b
}
