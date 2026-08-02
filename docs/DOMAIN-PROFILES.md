# Domain profiles — design draft

**Status: draft.** Nothing here is implemented. Every number comes from two
corpora measured in one session, and two corpora is exactly the weakness this
document is about.

The premise changed while the evidence came in. The draft began as "the relation
taxonomy should be tuned per domain". It is now narrower and harder: **a
precomputed graph over a whole corpus buys almost nothing on either domain
measured, so a profile's job is not to improve that graph but to decide what to
ask when clarifying on demand.**

### Measurement conditions

`gemma4:12b` served by Ollama on an **RTX 3080 Ti (12 GB)**, at **~1.9 s per
classified pair**. The rate is a property of the model and the card, not of the
corpus, so any future profile comparison has to be normalised against it. Two
independent samples agreed (57 s over 30 pairs; 15 min over 500); a third at
3.3 s/pair was discarded because the GPU was under other load.

## What the full pass actually produced

|  | transcripts (4382 docs) | novel (400 docs) |
|---|---|---|
| pairs / time | 1662 / ~1 h | 876 / 30 min |
| `same_topic` + `elaborates` | 56% | **98.8%** |
| `supersedes` | 27%, roughly half of them wrong | 4 edges, 2 of them chunker artefacts |
| `depends_on` | **0** | **1** |
| pairs answered `none` | **0** | **0** |
| confidence | 0.95 across every kind | 0.95 across every kind |

Three findings, in order of how much they cost to learn:

1. **Zero `none` across 2538 pairs.** Forced to pick among six labels, the model
   always picks one. The generic edges are therefore an artefact of the
   question, not a property of the documents — the graph reports that the chunks
   come from the same corpus, which was known before the GPU started.
2. **The taxonomy is domain-shaped and it shows.** It is built for documents that
   make *claims*: a spec, a note, a changelog, where supersession and dependency
   are real. A novel makes no claims, it narrates events, so everything maps onto
   the nearest available label. `depends_on` — the relation a mathematical corpus
   would rest on entirely — appeared once in 2538 pairs, and that once was two
   chunks split mid-sentence.
3. **Confidence carries no signal.** Every kind, on both corpora, arrives at 0.95.
   It cannot be used as a filter, so `--min-confidence` is decoration.

## Three domains, three meanings of "time"

|  | Software work | Mathematics | Narrative fiction |
|---|---|---|---|
| Temporal prior | later is truer | irrelevant | **two independent orders** |
| Relations that matter | `supersedes`, `contradicts` | `depends_on`, `generalizes` | `causes`, `enables`, `precedes` |
| What `contradicts` means | we changed our minds | one side is **wrong** | a continuity error |
| Revocation | constant | never | impossible inside the world |

**Software work.** Recency ranking is a strong and usually correct prior — which
is precisely why the graph struggles to earn its cost here: the question it
answers best ("is this still true?") is already answered by ordering documents
in time.

**Mathematics.** A theorem proved in 1931 is not superseded by a 2024 paper.
Recency as a default is not merely useless, it demotes the older and more
fundamental result. `supersedes` should be near-empty; what gets superseded is a
proof *technique* or a *formulation*, never the fact. The taxonomy cannot say
`generalizes` / `special_case_of` at all.

**Narrative fiction.** Consistency is causal, and there are **two orders at
once** — narrative order (chapter 12 follows chapter 3) and story order (chapter
12 may be a flashback). Continuity checking runs on the second; `created_at`
records the first. This breaks an assumption baked into the schema: one time
axis per document.

## The general failure mode

When the true relation is **directional but not obsoleting**, the classifier
reaches for `supersedes`. Measured as "request → completion" on transcripts; a
mathematical corpus would produce it as "lemma → theorem" (really `depends_on`),
a novel as "cause → consequence" (really `causes`).

Its cheap cousin, found while building `--clarify`: **adjacency read as
disagreement**. Consecutive chunks of one explanation differ in detail and get
called contradictory. Both are the same error — the model is asked to name a
relation between two things that are merely *near*, and near has many reasons.

The fix is not a better prompt. The prompt already demanded explicit deprecation
language before asserting `supersedes`, and was measured ignoring it. What held
in every run was the JSON Schema: `buildRelationSchema` emits an `enum`, and
Ollama's structured-output mode grammar-constrains generation to it.

**A profile that narrows the enum makes a wrong relation unsayable rather than
discouraged.** That is the mechanism to build on, and `--clarify` is its first
use: three labels instead of six, with `none` among them.

## What a profile contains

1. **The question to ask on demand** — which relations are worth an LLM call for
   this kind of document. Compiled into the schema enum, not into prose. Software
   work: contradicts, supersedes. Mathematics: contradicts, depends_on,
   generalizes. Fiction: contradicts (as continuity), causes.
2. **Temporal semantics** — `none` (mathematics), `recency` (software work), or a
   named field holding story order (fiction). Supplies ranking defaults.
3. **Thresholds** — `min-similarity`, `clarify-gap`. Both were measured to be
   corpus-dependent, and not mildly: a 0.75 similarity floor tuned on transcripts
   discards **89%** of a novel's pairs, because prose sits lower on the cosine
   scale (max 0.863 against 0.996). A default carried across domains would have
   looked like "the graph does not work on prose".
4. **A golden eval set** — the part that makes a profile a claim rather than an
   opinion.

Storage fits the existing shape: `settings` already holds per-corpus invariants
and rides into releases via `VACUUM INTO`. A corpus names its profile there;
profiles live as files, so they can be shared, reviewed and versioned
independently of any knowledge base.

## Why the eval set is not optional

A profile asserts that this vocabulary and these thresholds produce correct
findings for this kind of document. Without a golden set it is a YAML file of
opinions, trivially copied and impossible to check. `distill eval` (hit@k, MRR)
already exists as the instrument.

## What is left of precomputation

Not much, and the burden of proof has moved.

- **Retrieval-shaped questions** — "is this hit still true?", "what conflicts
  with this?" — are answered better on demand: the pair is conditioned on the
  query, the cost is bounded by the result set, and no parameter had to be chosen
  before the question existed. This is what `search --clarify` does.
- **Structure-shaped questions** — "which threads are never closed?", "where are
  the continuity errors?" — have no query to condition on, and the answer is the
  *absence* of an edge, which a ten-chunk slice cannot show. This is the one case
  that still argues for a complete graph.

But the novel undercuts even that: the complete graph we built cannot answer
those questions either, because `causes` is not in the vocabulary and 98.8% of
its edges are generic. **The structural case is therefore hypothetical** — it
requires a profile that produces informative edges, and no such profile has been
demonstrated.

A parameter chosen before the question is a decision made without knowing what it
excludes. Today's tally, all measured: a 0.75 similarity floor removed 89% of a
novel's pairs; `--exclude-type thinking` removed 41% of the transcript corpus,
including the only layer that records *why* a decision was made; narrowing the
scope orphaned 555 already-computed edges. Each was defensible on average and
wrong for some specific question.

## What breaks in the current model

- **One time axis per document.** Fiction needs two. The deepest change.
- **Six fixed relation kinds**, global to the binary rather than per corpus.
- **No source-document id.** `--clarify-gap` approximates "same passage" from
  ingest order because nothing better exists; the real fix is for ingest to
  record which file a chunk came from.
- **Ranking defaults that assume recency is meaningful** — opt-in today, which is
  the right default only by accident.

## Recommended order

Finish one profile before designing three, and let it be the software-work
profile: it is the only one with a corpus, a known failure mode, and a rival
worth measuring against (plain recency ranking). Taking it to a number will also
show how much of the list above has to be rebuilt.

One proven profile is worth three asserted ones — and if the number says recency
wins, that is the most valuable result available, because it retires an expensive
subsystem.
