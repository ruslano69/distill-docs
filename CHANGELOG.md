# Changelog

## v0.5.0 — 2026-08-02

A release shaped almost entirely by asking a corpus real questions and fixing
what broke. Nearly every entry below started as a query that did not work, not
as a feature that was planned — including the ones that removed capability.

**Retrieval learned to answer questions, not just match keywords.** Queries were
AND-ed over their tokens, which is right for a lookup and fatal for a question:
`--match any` took hit@5 from 0.000 to 0.500 on paraphrased questions and to
0.750 on author-coined terms. `--fold-adjacent` collapses a passage returned as
three chunks; `--context` and `distill read` fetch the neighbours a chunk
boundary hid; `--arms` reports what each instrument found instead of fusing them
into one score, because fusion measured *worse* than its better arm.

**The corpus vocabulary became an instrument in its own right.** `suggest`
reached every read surface, `--expand` rewrites a query into the forms the index
actually holds, and `NearTerms` answers "did you mean" from the dictionary
itself — repairing both a misspelling and a declension expansion cannot reach.
Twice during this work the deciding fact came from raw term frequencies before
any search ran.

**The knowledge graph was measured and demoted.** A full digest pass produced
56% generic edges on one corpus and 98.8% on another, and not one pair in 2538
was ever answered "none". `search --clarify` replaces it for the question people
actually ask — "does anything here disagree?" — bounded to the hits returned and
stored nowhere. The batch digester remains, with scoping (`--partition`,
`--exclude-type`, `--min-similarity`), progress, and self-healing edges.

**Measurement arrived, and immediately paid for itself.** `distill eval` now
varies every knob that changes a result, and its first runs found a shipped FTS5
syntax bug, a metric that scored visible answers as misses, and the AND defect
above. The project's first numbers are in these notes, with their bias stated.

Sessions gained real provenance (`repo`, `session_id`, `author`), ingest and
digest gained progress indicators, and `docs/DOMAIN-PROFILES.md` records what
two corpora say about tuning any of this per domain.

### The dictionary knows what you meant

Prefix expansion has two blind spots, and they turned out to be one blind spot:

- **A misspelling is unreachable.** `Арголенда` differs from the book's
  `Арголанда` by an interior vowel, and no prefix crosses it.
- **A declined input reaches only forward.** `Арголанда` expands to
  `арголанда(41)` and stops — `арголанде(24)`, `арголанд(15)`, `арголандец` are
  siblings, not extensions.

Both are one edit away, and the corpus dictionary is small, local and already
built. `NearTerms` compares a missing token against it by edit distance:

```
Арголенда → not in corpus. Did you mean: арголанда(41), арголанде(24), арголанд(15), арголандца(2)
Найди     → not in corpus. Did you mean: найти(11), найду(4)
```

The suggestions are **reported, never applied**. Searching for a word the caller
did not write is the same class of error as silently dropping one they did.

Candidates come from a short prefix (3–4 runes) plus a length window, because
the wrong letter can be anywhere: the first attempt kept six runes of
`арголенда` and so never saw `арголанда`, which differs at the sixth. Distance
is Levenshtein with a ceiling — one edit for short tokens, two from seven runes
up — and ties break on document frequency. Tokens under four runes are skipped
entirely: at that length one edit covers most of a dictionary.

### An empty MATCH is a result, not a crash

Asking a plain question about a place the corpus spells differently —
`Найди описание Арголенда`, where the book has *Арголанда* — dropped every
token (two absent, one misspelt), left an empty MATCH expression, and FTS5
failed the entire search with a syntax error.

Empty is an ordinary outcome once tokens can be dropped, not a caller error.
`searchFTSFiltered` now returns no rows for an empty query, at the single choke
point every caller passes through, and the `--arms` report says which situation
it is: *"no token of this query exists in the corpus (see vocabulary); nothing
to match on"* — different from having searched and found nothing.

The same query exposed the boundary of prefix expansion, worth stating because
it is easy to assume otherwise:

- **A misspelling is unreachable.** `Арголенда` differs from `Арголанда` by one
  interior vowel; no prefix crosses that. The vector arm still retrieved the
  right passages — subword embeddings tolerate a typo where a lexical index
  cannot.
- **A declined input reaches only forward.** `Арголанда` expands to
  `арголанда(41)` and stops: `арголанде(24)`, `арголанд(15)`, `арголандец` are
  siblings, not extensions, so expansion never sees them. Expansion helps most
  from a stem and least from an inflected form — the opposite of how a person
  writes a question.

### Query tokens keep their punctuation no longer

`ExpandQuery` split on whitespace alone, so a written question carried its
punctuation into the tokens. The FTS tokenizer never produces such a term, so
the word arrived as absent from the corpus — and the report said so, confidently
and wrongly.

Observed on `кто спас Снеера, обеспечив номером в отеле`:

```
  Снеера,          → (no such term in this corpus; kept as written)
```

`снеера` appears in **75 documents**. The most valuable token of the query — the
proper name — was announced missing and dropped from the search. After the fix:

```
  Снеера           → снеера(75)
```

Only leading and trailing punctuation goes. Interior marks belong to real corpus
tokens (`comp-3`, `qwen3-embedding:4b`) and a trailing `*` is the caller's
deliberate wildcard.

A second observation from the same query, recorded because it is not obvious: in
a novel the protagonist's name is a **stop word**. `снеер` occurs in 229 of 400
chunks (IDF 0.56) and is dropped as weak — correctly. The more central the
character, the worse their name works as a search key.

### Fetch the neighbourhood, not just fold it

A chunk boundary does not respect meaning, and which side of one a query reaches
depends on which side it happens to resemble. Measured on the same passage of a
novel:

- *"девушка на лодке которая загорала без топа"* → chunk **6**, which describes
  her and never names her;
- *"кто такая Грация"* → chunk **7**, which names her and describes nothing.

Each answer lived in the other chunk. The name occurs exactly once in the whole
book (IDF 5.99), so the keyword arm pins it precisely — and pins the wrong half.

`--fold-adjacent` cannot help here: it collapses a run that was **found**.
`search --context N` does the opposite and fetches the neighbours that were
**not** — N chunks on each side of every hit, after truncation, so the cost is
one query per returned hit rather than per candidate. Off by default.

**`distill read --id N --context K`** closes a parity gap of the same kind
`suggest` had at the start: `knowledge.ReadRange` existed and was reachable from
`distill-server read` and `GET /read`, but the local CLI had no way to look at a
chunk's surroundings at all.

### `search --arms`: report the instruments, not a fused score

The default hybrid mode fuses the keyword and vector arms with RRF into one
number. Measured, that fusion was **worse than the better arm alone** (hit@5
0.667 against 0.833), and it destroys the provenance on the way: a caller sees a
ranked list with no way to tell whether a hit came from an exact term match, a
semantic neighbourhood, or both — or that the keyword arm found nothing because
half the question's words are absent from the corpus.

Which instrument decides also varies by question. Over a session of real queries
the deciding one was, in turn, the **vocabulary** (a frequency ratio — `автомат`
in 31 documents against `робот` in 2 — settled a question before any search
ran), the keyword arm, the chunk ids, and the vector arm. It cannot be chosen in
advance.

`search --arms` therefore runs each arm separately and reports:

- each arm's own ranking, **with the query it actually ran** (not the one typed,
  once match-mode and expansion have rewritten it);
- the corpus vocabulary behind every token;
- an `agreement` section listing documents more than one arm reached — two
  instruments arriving by different routes is the strongest signal here, and it
  is precisely what a fused score averages away;
- a **note instead of silence** when an arm cannot run (no embedding configured).

`--arms` defaults `--match` to `any`, because an AND-ed question scores 0.000.

#### Two reporting defects fixed on the first run

- **Short tokens were prefix-expanded**, so `на` reached `надо`, `нас`, `над`,
  `нам` — neighbours that share spelling and nothing else. Tokens under four
  runes now get an exact-match lookup only.
- **An empty expansion could not be read.** "Absent from the corpus" and "not
  expanded" and "dropped as a flood term" printed identically, so the report
  said `на → (no such term in this corpus)` about a word in 355 documents.
  `Expansion.Note` now distinguishes them: `на → dropped as weak (idf 0.12)`,
  `её → short token: exact match only`.

Under `any`, tokens that match nothing or match everything are now left out of
the query — a term matching nothing contributes nothing, a flood term
contributes noise. Under `all` they are kept, because removing a token there
widens the query to whatever the rest matched.

### Look at the chunk set, not only the distance

Vector retrieval returns a **place**, not a set of occurrences: the cosine
neighbours of a chunk are largely its physical neighbours, because chunks
overlap and a scene shares vocabulary with itself. Measured on a novel, vector
results averaged **1.0 adjacent pair per query against 0.5** for keyword search,
and one query spent five of five slots on two passages.

That blur cuts both ways, and both directions were measured. It is useful — the
neighbour usually carries the same answer, so rescoring the same runs with a ±1
tolerance lifted hit@5 from 0.833 to 0.917 on one set and 0.875 to 1.000 on the
other. It is harmful — a run occupying k slots hides k-1 other passages.

**`--fold-adjacent N`** collapses runs of neighbouring chunks into their
best-scoring member and lists the rest in `Folded`. It needs no graph and no
LLM: ids are assigned in ingest order, so `|a-b| <= N` approximates "same
passage" for free. This is what `--cluster` was meant to do and could not — that
path depends on the digester's `duplicates` edges, of which a whole novel
produced two.

**A metric bug surfaced on the first run.** `Evaluate` scored only the
representative's slug and ignored `Folded`, so an answer the caller can plainly
see was counted as a miss — the metric penalised folding for working. Fixed;
folded members now count.

hit@5 / MRR, vector search over a 400-chunk novel:

| | paraphrased (12) | coined terms (8) |
|---|---|---|
| vec | 0.833 / 0.607 | 0.875 / 0.692 |
| vec + fold 1 | **0.917 / 0.715** | **1.000 / 1.000** |
| vec + fold 2 | 0.833 / 0.674 | 1.000 / 1.000 |
| vec + fold 3 | **0.917 / 0.757** | 1.000 / 1.000 |

Caveats: the fold-2 dip on the first set is non-monotonic and reads as noise at
n=12 rather than an effect. MRR 1.000 means the answer's passage is always the
first result, which is a strong claim on n=8 — and it partly reflects that
folding credits rank 1 for a run containing the answer anywhere in it. That is
semantically right (the caller sees the passage first) but it is not the same
statement as "the exact chunk ranked first".

### Eval measures the shipped configuration, and found two bugs

`distill eval` could only vary `--mode`. Every other knob that changes what a
search returns — `--expand`, `--cluster`, the ranking weights — was absent, so
the harness measured a configuration nobody runs, and the question it exists to
settle could not be expressed in it. It now takes `--expand`, `--cluster`,
`--match`, `--recency-window/-weight` and `--priority-weight`.

Running it found two defects in shipped code.

**FTS5 syntax.** `ExpandedFTSQuery` emitted `("a" OR "b") "c"`; FTS5 accepts
juxtaposition only between bare phrases, so any expanded query longer than one
token failed outright. Seven unit tests passed because they asserted the shape
of the string and never sent it to SQLite. Fixed to an explicit `AND`, with a
test that runs a multi-token expansion through FTS5.

**Token combining — the largest measured effect of the session.** Every query
was AND-ed: all tokens had to occur in one chunk. That is right for a keyword
lookup and fatal for a question, and it discards the purpose of BM25, which
exists to rank *partial* matches. `--match any` ORs the tokens instead:

| set | fts `all` | fts `any` |
|---|---|---|
| paraphrased questions (12) | 0.000 | **0.500** |
| author-coined terms (8) | 0.000 | **0.750** |

Keyword search did not fail because a corpus lacks the words. `чем занимаются
обдиралы` returned nothing while `обдиралы` alone found the defining chunk —
the coined word was indexed; `чем` and `занимаются` simply were not in that
chunk.

#### Measured numbers

Two golden sets over a 400-chunk Russian novel, answers verified by reading
(`testdata/golden-*.example.json`), hit@5 / MRR:

| configuration | paraphrased (12) | coined terms (8) |
|---|---|---|
| fts `all` | 0.000 / 0.000 | 0.000 / 0.000 |
| fts `any` | 0.500 / 0.253 | 0.750 / 0.542 |
| fts `any` + expand | 0.333 / 0.181 | 0.500 / 0.354 |
| vec | **0.833 / 0.607** | 0.875 / 0.692 |
| hybrid `any` | 0.667 / 0.514 | 0.750 / 0.562 |
| hybrid `any` + expand | — | **0.875** / 0.546 |

Three results worth stating plainly:

- **Coined vocabulary favours lexical search, as expected but now measured.**
  Against vectors, keyword search closes from 0.500-vs-0.833 on paraphrases to
  0.750-vs-0.875 on words the author invented — where an embedder has no learned
  representation and the index has the term exactly.
- **Expansion actively hurts under `any`** (0.500 → 0.333; 0.750 → 0.500). OR
  plus many inflected forms lets documents matching several low-value variants
  outrank the one that matters. `--expand` is a diagnostic, not a retrieval
  improvement — it explains *why* a query missed, and should not be combined
  with `--match any`.
- **Hybrid can be worse than its best arm** (0.667 against vec's 0.833 on
  paraphrases). RRF fusion of a weak arm drags the result down, and `hybrid` is
  the default mode.

Read with their bias: n=12 and n=8, one corpus, one language, prose, and the
first set was deliberately phrased away from the corpus's wording. Indications,
not a benchmark — but the project's first numbers, and they did not come out the
way `DIFFERENTIATION.md` assumes.

### Clarify on demand instead of digesting the corpus

`search --clarify N` cross-checks the top N hits for contradiction and
supersession, using an LLM, over the pairs a search actually returned. Nothing
is written to the database: a judgement made about two documents because they
co-occurred in one result set is evidence about that result set, not a general
fact about the corpus, and an edge would let it be read later as one.

This exists because a full digest pass was measured to buy almost nothing. On
the transcript corpus 56% of the edges were `same_topic`/`elaborates`; on a
novel, **98.8%** were. Worse, across 2538 classified pairs on two corpora,
**not one was ever answered `none`** — forced to pick from six labels the model
always picks something, so the generic edges are an artefact of the question
rather than a finding.

So the question is narrowed and given an honest way out: contradicts,
supersedes, or none — with `none` stated as the expected answer, and the schema
enum restricted to those three. Measured on the novel: a descriptive query
("описание озера и прогулки на лодке") now returns **no findings at all**,
which the full pass never did for any pair.

Cost is bounded before it is paid: 5 hits → 10 pairs → ~30s on gemma4:12b
(RTX 3080 Ti 12 GB), against ~30 minutes for the same corpus digested whole.

`--clarify-gap` (default 2) skips pairs whose ids are close. The dominant false
positive on **both** corpora was adjacency rather than disagreement:
consecutive chunks of one explanation differ in detail and get called
contradictory, and consecutive turns of a conversation ("I will check" /
"checked") get called supersession. Ids are assigned in ingest order, so
closeness approximates "same passage" for free.

Honest limits, both measured:

- The guard helps but does not solve it. A five-chunk explanatory passage spans
  id gaps of 1–4, so the default only removes the immediate neighbours; raising
  `--clarify-gap` to 6 cleared that query entirely, but the right value is
  corpus-dependent. The real fix needs a source-document id, which the schema
  does not carry for file ingest.
- Confidence remains uninformative: every finding, true or false, arrives at
  0.95. As on both digest runs, it cannot be used as a filter.

`distill digest` is unchanged and still available, but it is no longer the
recommended path for answering "does anything here disagree".

### Vocabulary-driven query expansion

`search --expand N` rewrites the keyword arm of a query into the forms the
corpus actually holds. In an inflected language one written form reaches a
fraction of the documents: "рейзер" is seven distinct index tokens (рейзер,
рейзера, рейзеров, рейзеры, рейзерство, рейзинг, рейзинга). Nothing is
invented — only terms present in this index are added, each with its document
frequency and IDF.

The expansion is **computed and shown, not applied silently**:

```
# query expanded to the corpus's own vocabulary
  он               -> он(304), она(60), оно(14)
                      dropped as weak: они(idf 0.95)
```

Prefix matching is a crude stemmer — probing "машин" surfaces "машинально" —
so a wrong expansion has to be visible rather than suspected. The same data is
returned under `--json` (`{"expansion": [...], "results": [...]}`); without the
flag the output stays the bare array it was, so existing consumers are
unaffected.

Two rules the implementation exists to enforce:

- **The typed term is never dropped, however weak.** Weak-key filtering narrows
  what is *added*; it may not overrule the question. Caught in testing: a search
  for "он" was returning only "она"/"оно" because the term itself fell below the
  IDF floor.
- **An unknown token falls back to itself.** A word absent from the corpus still
  constrains the query, rather than vanishing from it and widening the search to
  whatever the remaining tokens matched.

Explicit FTS5 expressions (quoted phrases, `OR`, parentheses) pass through
untouched.

Honest scope: against the existing `--prefix` wildcard this does **not** widen
recall — `рейзер*` already matches the same documents. What it adds is
visibility of what was matched, exclusion of flood terms, and exact index terms
instead of an open-ended wildcard.

Also fixes the CLI usage text, which advertised `--type` for `search`; the flag
is `--filter-type` and passing `--type` aborts.

### Similarity floor for digest candidates

`KNNOpts.MinSimilarity` / `digest --min-similarity` drops candidate pairs below
a cosine floor. kNN returns k neighbours however far away they are, so in a
sparse region a document's "nearest" three can all be unrelated — and a relation
asserted over an unrelated pair says nothing about meaning.

This started as a cost lever and turned into a quality finding. The digester's
own rationales for `supersedes` below 0.70 similarity, on a transcript corpus:

- "Document B is a request for an action that Document A provides the
  completion of"
- "Document B states the old database is removed, which acts upon the action
  suggested in Document A"

That is request/response adjacency, not supersession. The classifier is reading
conversational order as an ordering claim about knowledge, and the prompt's
requirement of explicit deprecation language is not holding. The floor removes
the band where this dominates.

Measured at k=3 with `--partition repo --exclude-type thinking`:

| floor | pairs | est. run |
|---|---|---|
| off | 5783 | ~3.1 h |
| 0.65 | 4113 | ~2.2 h |
| 0.70 | 2926 | ~1.5 h |
| 0.75 | 1662 | ~0.9 h |

Applied after ranking, so it removes distant neighbours rather than letting them
occupy the k slots a nearer neighbour could have used. Default 0 (off) — the
right floor is corpus-dependent.

Run estimates above assume **~1.9 s per pair, measured on `gemma4:12b` served by
Ollama on an RTX 3080 Ti (12 GB)**. The rate is a property of that hardware and
model, not of the corpus: two independent samples agreed (57 s over 30 pairs;
15 min over 500), and a third at 3.3 s/pair was discarded — the GPU was busy
with something else at the time. Quote the hardware whenever quoting the rate.

Caveat worth recording: mislabelled `supersedes` was also observed at 0.82, so
the floor reduces the noise without making the relation trustworthy on
conversational data.

### Digest scope: excluded types and self-healing edges

Two follow-ups to partition-scoped candidates, both measured on the same
4382-turn transcript corpus.

**`--exclude-type`** keeps whole doc types out of the geometry (`--exclude-type
thinking`). This is the lever that actually cuts cost, which partitioning was
not: candidates are k per *participating* document, so removing the 1796
`thinking` turns removed 41% of the pairs — 9738 → **5783**, about three hours
instead of five (~1.9 s/pair on gemma4:12b, RTX 3080 Ti 12 GB). The kNN build
itself dropped from 33s to 11s, the quadratic term shrinking with the count.

**Narrowing the scope now heals the graph instead of orphaning it.** A typed
edge from an earlier, wider run belongs to a pair that is no longer a candidate,
so no later pass would ever revisit it: a "supersedes" between two unrelated
projects would outlive the rule that forbids it. `PruneEdgesOutsideGeometry`
drops typed edges whose pair the current geometry no longer connects, together
with their `digest_state` stamps (so the pair is re-asked if it returns to
scope). `Run` calls it whenever it rebuilds the geometry, and reports the count
— a run that silently deletes previously asserted relations is indistinguishable
from one that never wrote them. On the real corpus: **651 typed edges → 96, 555
pruned**, i.e. 85% of what earlier unscoped runs had asserted was out of scope.

`BuildKNNEdgesPartitioned` is folded into `BuildKNNEdgesWith(db, KNNOpts{...})`
now that scoping has more than one axis.

### Partition-scoped kNN candidates

`BuildKNNEdgesPartitioned(db, k, field)` restricts the L1 geometry to pairs
sharing a metadata field, exposed as `digest --partition repo` on both binaries.

This is a **correctness** fix, not an optimization. Measured on a transcript
corpus holding two unrelated projects, the digester classified 159 cross-repo
pairs as `supersedes` against 45 within a repo — an ordering claim between
projects that never knew about each other, which cannot be true and would
demote correct documents at query time. With `--partition repo` the same corpus
produced **zero** cross-repo candidate edges.

It does **not** meaningfully reduce cost, contrary to the expectation that
prompted it: candidates are k per document, so restricting the neighbor pool
changes which neighbors get chosen, not how many pairs exist. Measured 9738
pairs partitioned against 9764 unpartitioned — 0.3%. Cutting digest cost means
fewer documents or a smaller k.

Documents whose metadata lacks the field fall into one shared partition rather
than being dropped, so an un-annotated corpus still gets a geometry.

### Digest progress

A digest pass is the longest-running operation in the tool — thousands of LLM
round-trips, measured at ~1.9s each (gemma4:12b via Ollama, RTX 3080 Ti 12 GB),
so a 9764-pair corpus is roughly five hours — and it printed nothing at all until it finished. A running pass was
indistinguishable from a hung one.

`digest.Options` gains a `Progress` callback, reported once per examined pair,
**skips included**: a resumed pass is nearly all skips, and a counter that only
moved on LLM calls would sit at zero through minutes of real work.

The status-line printer moved to `cliutil.ProgressLine` now that both binaries
digest — a progress indicator on only one of them is the same parity gap this
package exists to close. `embedProgress` is now a thin label over it.

### Session provenance

A session doc recorded `git_branch` but not which project it came from, so a
corpus built from several projects' transcripts merged them into one
indistinguishable pile: every repo has a `main`. Measured on a real corpus,
3112 of 4314 turns carried branch `main` across two different repositories with
nothing to tell them apart.

`SessionTurn` now carries `SessionID`, read from the transcript's `sessionId`,
so a single conversation is addressable; `Metadata` emits `session_id`, `cwd`,
`repo` (via the new `RepoFromCwd`, which splits on either separator because a
transcript is written on whatever machine ran the session and read anywhere),
and `author`. `cwd` was already parsed and then silently dropped.

Authorship has no source in the file — a transcript knows the machine
(`userType: external`), not the person — so `distill add --session` applies
`--author`, resolved through corpus settings exactly like a file ingest. Absent
fields stay absent rather than landing as empty strings that a filter would
match on.

Known limitation: `repo` is derived from the working directory *of that turn*,
so turns recorded while the session had `cd`'d into a subdirectory carry that
subdirectory's name. The full `cwd` is stored alongside for exact filtering.

### Embedding progress

`embedChunks` takes a progress callback and prints `embedding [N/M chunks]` as a
redrawn status line, following the convention the web crawler already used.
Embedding is the slow half of a large ingest — a 9k-line transcript is minutes
of silence otherwise — and the command was indistinguishable from a hang. The
counter advances on failed batches too, so a degraded run does not read as
stuck, and the batch-failure warning breaks the line first instead of smearing
over the counter. `--json` disables the printer entirely, keeping
machine-readable output clean. Wired into all three `add` paths: file, `--url`,
and `--session`.

### Vocabulary parity across all read surfaces

`suggest` — the FTS-vocabulary front-door (which terms *actually* exist to
search for, with IDF marking the ones too common to be useful keys) — existed
in `internal/knowledge` and was reachable from the `distill-server` CLI and the
MCP `suggest_terms` tool, but was missing from the other two ways in. The
capability is now uniform:

- **`distill suggest`** — the local knowledge base gains the command it never
  had, with the same flags as the server side (`--prefix`, `--relative-to`,
  `--numbers`, `--limit`, `--json`). No schema change was needed: `docs_vocab`
  is created by the shared schema, so every existing local corpus already
  carries its vocabulary.
- **`GET /suggest`** — the HTTP read-server gains the endpoint
  (`?prefix=&limit=&relative_to=&numbers=`), so a plain HTTP client can take
  the cheap probing step *before* `/search`, as MCP callers already could.
  Readonly like every other route.
- **`cliutil.PrintTerms`** — the suggestion table (frequencies, IDF, and the
  `← weak key` marker) now has exactly one implementation, shared by both
  CLIs, continuing the anti-duplication work from the CLI/graph collapse.

Tests cover both new surfaces against a mixed EN/RU fixture: frequency
ordering, weak-key flagging, the pure-digit filter (off by default, opt-in),
partition-relative IDF correcting cross-language dilution, limit clamping and
validation, and the readonly contract for the new route. `/suggest` is
exercised against a *published release*, which also pins that `docs_vocab`
survives `VACUUM INTO`.

### Code review fixes (security, correctness, performance)

A code review flagged 9 findings; verified each against the actual code
before fixing (2 turned out to be false positives — see the PR for the
verification detail). Fixed the 7 confirmed ones:

- **Path traversal (critical, security)** — `truth.Store.Publish`'s release
  `version` reached `VACUUM INTO` unvalidated; empirically confirmed
  `version="../../../../../../etc/passwd"` resolves clean out of the store
  root via `filepath.Join`/`Clean`, letting a crafted version write a SQLite
  file to an arbitrary filesystem path. Added `truth.ValidVersion` (a strict
  `[A-Za-z0-9._-]+` allowlist — no path separators, so no traversal is
  possible regardless of dot-runs) and apply it at both the write boundary
  (`Publish`) and the read fallback (`Resolve`'s "treat as a release version"
  branch, equally reachable via an untrusted `--channel`/MCP `channel` arg).
- **Resource leak** — `migrateMetadataColumns` (db.go) returned on the
  `rows.Err()` path before `rows.Close()` ran; switched to `defer` right
  after the query, closing on every exit path.
- **N+1 queries** — `ViewRelations` (the shared render-ready-relations
  fetch behind `distill graph`, the MCP `graph` tool, and the HTTP `/graph`
  endpoint) called `DocByID` once per edge; now batch-fetches every distinct
  target in a single `WHERE id IN (...)` query.
- **Unneeded allocation** — `fetchPage` (web.go) converted a downloaded
  page's `[]byte` body to a `string` purely to wrap it in `strings.NewReader`
  for `html.Parse`; now uses `bytes.NewReader` directly, no copy.
- **Search correctness** — `SearchHybrid` filtered its vector arm by
  `docType` but not its FTS arm, so an FTS hit of the wrong type could still
  be fused into filtered results via RRF, silently defeating the filter. Both
  arms now route through the same `Filter{Type: docType}`. (The actively-used
  unified `Search(SearchOpts)` entry point already filtered both arms
  correctly — this bug was isolated to the older `SearchHybrid` convenience
  wrapper, which has exactly one caller and was never exercised with a
  non-empty docType in practice.)
- **`time.Tick` → `time.NewTicker` + `Stop()`** — both timer loops in
  `distill-server serve` (channel-watch hot-swap, throughput logger) now use
  the idiomatic pattern. No functional difference today (both loops run for
  the server's lifetime with no exit path), but this is the correct shape and
  is forward-compatible if graceful shutdown is added later.
- **Silently-swallowed marshal error** — `jsonString` (the MCP tool-result
  JSON helper) now returns `(string, error)` instead of discarding
  `json.Marshal`'s error; a future unmarshalable field surfaces as a real
  tool error (`isError`) instead of a misleading empty `"{}"`.

All fixes are covered by new or extended tests (path-traversal attack
strings, N+1 batch-resolution edge cases, the FTS/vec filter-symmetry
regression, `jsonString`'s error path). `go build/vet/test ./...` green.

### CLI/graph duplication cleanup

A funcfinder-driven duplication audit of `cmd/distill` vs `cmd/distill-server`
found four near-identical function pairs (~330 lines, half of it copy-pasted)
plus a fourth and fifth copy of the same relation-rendering logic in the MCP
`graph` tool and HTTP `/graph` handler. Consolidated into shared packages so a
fix or feature now lands once instead of being replicated per call site:

- **New `internal/cliutil`** — `SplitPositionalFlag` (the "accept a bare
  positional before flag-parsing" trick used by both `graph` subcommands),
  `ParseEmbedding` (now error-returning instead of calling `fatalf` inline),
  `Truncate`.
- **`digest.PrintReport`** — the JSON/text digest-report renderer, shared by
  `distill digest` and `distill-server digest` (previously two ~50-line copies).
- **`knowledge.ApplySettingFlags` / `PrintSettings`** — the `config`
  write/print logic, shared by both `config` subcommands.
- **`knowledge.RelationsView` / `ViewRelations`** — load-doc-and-resolve-typed-
  relations, now shared by `distill graph`, `distill-server graph`, the MCP
  `graph` tool, and the HTTP `/graph` endpoint (previously **four** separate
  copies of the same DocByID-per-edge loop). `ViewRelations` is split out
  separately so the HTTP handler can still return 404 vs 500 for "doc not
  found" vs "edge query failed", which the unified fetch can't distinguish.
- **Fixed a discrepancy the audit surfaced**: `distill-server graph`'s text
  output never truncated a long target title or rationale (`distill graph`
  did); both now truncate consistently (title 40 chars, rationale 100).
- `cmd/distill/main.go` and `cmd/distill-server/main.go` shrink by ~150 net
  lines; behavior is unchanged (all existing tests pass, including the
  graph/digest/config end-to-end CLI, MCP, and HTTP tests) aside from the
  truncation fix above.

## v0.4.1 — 2026-07-19

### Digester direction/confidence fix

- **Fixed two related digester correctness bugs** found live against
  `gemma4:12b` on a real supersedes case: (1) the classify prompt could invert
  the `supersedes` direction (asserting the older doc replaces the newer one,
  so the `⚠ superseded` banner landed on the current spec instead of the
  obsolete one); (2) under loose `"json"` mode the model sometimes produced
  syntactically valid JSON that omitted `confidence` entirely — silently
  decoded as `0`, this discarded an otherwise-correct classification below any
  confidence threshold and permanently marked the pair digested.
- **Direction:** the classify prompt now requires content evidence for
  `supersedes` (explicit deprecation/replacement language), a worked example of
  correct direction encoding, and reasoning (`rationale`) ordered before
  `kind`/`direction` so the model commits to its evidence first. Each
  document's added-date is now included as a secondary (never primary) signal.
- **Confidence:** `internal/llm.Client.GenerateJSON` gained a `schema` param —
  passing a JSON Schema with a `required` list (Ollama's structured-output
  mode) grammar-constrains generation to include every required field, instead
  of the bare `"json"` string that only guarantees syntactic validity.
  `digest.Classify` now also treats a missing `confidence` on an asserted
  relation as an error (pair retried next pass), not a silent 0.
- Re-verified live on the exact scenario that surfaced the bug: the digester
  now correctly identifies the newer OAuth spec as superseding the older
  static-key spec, with confidence populated, and `search --graph` renders the
  `⚠ superseded` banner on the right document.

### Shared metadata binder + per-corpus settings

- **`internal/docmeta`** — one home for a document's provenance + Stage-1 ranking
  metadata (`Meta`, `JSON`, `Merge`, `RegisterRankFlags`). Both binaries now bind
  it from a single place instead of hand-rolling per command/tool.
- **`distill add` gains the structured flags** `--author`/`--topic`/`--priority`/
  `--pinned`/`--supersedes` (previously only reachable via a hand-written
  `--meta '{...}'`). `--meta` remains a raw base that the structured flags overlay
  (`--meta '{"source":"manual"}' --topic go` → `{"source":"manual","topic":"go"}`),
  so single-file `distill` and `distill-server` now share one metadata contract.
- **Per-corpus ingest settings** — a `settings` table in the knowledge DB stores
  ingest defaults so corpus invariants (`chunk-size`/`chunk-overlap`/`strip-runes`)
  and batch defaults (`type`/`role-tags`/`author`/`source-version`) are set once
  instead of repeated on every ingest — keeping the index homogeneous. New
  `distill config` / `distill-server config` set or print them; an explicit
  `add`/`ingest` flag still overrides per call (flag > setting > default, via
  `knowledge.FlagResolver`). Settings ride into releases through VACUUM INTO as
  provenance. Single-file `distill` file/web/single ingest now also applies
  index-time normalization (`--strip-runes`), matching `distill-server`.

## v0.4.0 — 2026-07-19 · Stage 3 + server parity (the graph, everywhere)

Wire the L2 knowledge graph into retrieval, and bring the whole graph surface
(build + read) to the agent-facing `distill-server` — until now it existed only
in the single-file `distill` CLI.

### Graph-aware retrieval (Stage 3)

- **`SearchOpts.GraphExpand N`** — annotate each returned `Result` with up to N
  typed relations incident to it (`Result.Relations`), oriented relative to the
  hit (`Relation.Outgoing`). `Result.Superseded()`/`Contradicted()` derive a
  "don't ground on this" signal from incoming supersedes/contradicts edges.
  Default 0 leaves output byte-identical to before (regression-safe).
- **`SearchOpts.Cluster`** — fold hits the graph marks `duplicates` of a
  higher-ranked result into that result (`Result.Folded`), de-crowding the top-N.
- **`distill search --graph N [--cluster]`** renders relation chains
  (`→ supersedes → SPEC-2`), a `⚠ superseded`/`⚠ contradicted` banner, and
  `⊕ folds SPEC-X (duplicates)`; JSON gains `relations`/`superseded`/
  `contradicted`/`folded`. Only returned docs are expanded (O(limit) lookups).

### distill-server parity

- **Read:** MCP `search` / HTTP `/search` gain `graph`/`cluster` params (inputs
  advertised in the tool schema); new `graph` MCP tool and `/graph?slug=` HTTP
  endpoint return a doc's typed relations from a release — mirror of `distill
  graph`. A typed edge seeded on the write-log survives `publish` (VACUUM INTO)
  into the immutable release and surfaces through all three interfaces.
- **Build:** `distill-server digest --model <ollama>` runs the L2 digester over
  the write-log, so `publish` bakes the graph into the release; `distill-server
  graph <SLUG>` inspects it. tools/list count 14 → 15.

- Refreshed `internal/knowledge/AGENTS.md` to the current package surface.

## v0.3.0 — 2026-07-18

The knowledge graph goes live, and any conversation becomes a knowledge base.
This release folds in Stage 1 (ranking + L1 geometry, first cut here) — no
`v0.2.0` was published separately.

### L2 typed knowledge graph (Stage 2)

Turn the anonymous L1 geometry into *knowledge*: a local LLM classifies which
near-neighbor pairs are actually related, and how. "Doc 42 is near doc 12"
becomes "SPEC-42 supersedes SPEC-12" — a typed, weighted, provenance-stamped
edge you can rank and reason over.

- **`internal/digest` — the L2 digester.** A tight relation taxonomy (~6, the
  Episteme lesson — not 201): `supersedes`, `contradicts`, `elaborates`,
  `depends_on`, `duplicates`, `same_topic`, plus first-class `none`.
  `Classify(a,b)` runs a temperature-0 JSON prompt and returns a validated kind,
  direction, clamped confidence, and one-line rationale. A pass draws candidates
  **only from the kNN geometry** (O(n·k) LLM calls, not O(n²)), collapses them to
  undirected pairs, and is **incremental and resumable**: a per-pair content
  fingerprint in `digest_state` means unchanged pairs are skipped, edited docs
  re-dirty their pairs, and transient LLM failures retry next pass. Edges land as
  `proposed` (policy/human confirms the irreversible ones); stale relations are
  cleared on re-digest.
- **`internal/llm`** — provider-agnostic Ollama `/api/generate` JSON client,
  disabled-when-unconfigured like `internal/embed`.
- **Edge provenance** — `edges` gains `status`/`rationale`/`model`/`updated_at`
  (migration backfills old tables); `weight` carries LLM confidence.
- **`distill digest --model <ollama>`** — one-shot pass (build kNN, classify,
  report per-kind tally). **`distill graph <SLUG>`** — graph-response view: a
  doc's typed relations as chains (`→ supersedes → SPEC-1 [proposed, conf 0.88]`),
  text or `--json`. **`distilld`** — background daemon looping the digester on an
  interval with graceful shutdown, sharing the engine with `distill digest`.

### Session transcript ingest

- **`distill add --session <transcript.jsonl>`** — ingest a Claude Code session
  transcript as durable, queryable memory. Each turn becomes one or more docs
  (long turns chunked), typed by **role** (`user`/`assistant`/`thinking`) so a
  single conversation yields three separable *slices of knowledge*: search only
  answers (`--filter-type assistant`), isolate reasoning (`--filter-type
  thinking`), or drop thinking entirely. `tool_use`/`tool_result` blocks and the
  opaque base64 thinking `signature` are excluded (actions/crypto, not content).
- **Historical timestamps** — new `knowledge.AddAt` inserts with an explicit
  `created_at`, so each turn's doc carries its **real** conversation time, not
  import time; recency ranking and chronology stay honest. Provenance (uuid, git
  branch, model) is stored in metadata; the branch doubles as a `topic` facet.
- `internal/knowledge/session.go` — transcript parser (`ParseSession`,
  polymorphic string/blocks content), per-turn chunking, and metadata rendering.

### Stage 1 — ranking + L1 graph (first published here)

The knowledge-layer foundation: turn retrieval into a re-scorable, filterable
index with a deterministic connectivity graph — the substrate the L2 digester
(distilld) will later enrich.

- **Ranking signals** — new indexed generated columns `priority`/`topic`/
  `pinned`/`supersedes`. A unified `Search(SearchOpts)` re-scores retrieval with
  a facet `Filter` (type/role/topic) and `RankOpts`: linear-window recency,
  numeric priority, per-type priority, pinned boost, role-affinity, and
  supersession drop. Zero options ⇒ order identical to plain retrieval (opt-in).
  Wired through every read surface: `distill`/`distill-server` CLI `search`, the
  MCP `search` tool, and the HTTP `/search` endpoint. `context` gained a topic
  facet.
- **Write side** — `ingest`/`record` (CLI + MCP) accept `--topic`/`--priority`/
  `--pinned`/`--supersedes`; structured JSON records carry them too.
- **Dense IDs** — every doc has a stable, legible slug (`SPEC-42`) for
  structured/graph responses.
- **L1 connectivity graph** — `BuildKNNEdges` compiles a deterministic
  cosine-kNN graph into an `edges` table (`Neighbors()` reads it); typed L2
  edges will layer on later.
- **`distill eval`** — score a golden query set (hit@k + MRR): the retrieval
  regression net to run before shipping an index and after any ranking change.

## v0.1.0 - 2026-07-18

Initial release. distill-docs is extracted from the
[funcfinder](https://github.com/ruslano69/funcfinder) monorepo (through v1.10.1)
into its own product, keeping full commit history for the moved code. Version
resets to 0.1.0 to avoid confusing users with the funcfinder version line.

- **`distill`** — knowledge-base CLI: SQLite FTS5 + vector hybrid search, regex,
  file/PDF/web (crawler) ingest, and auto-embedding via Ollama (`--embed-model`).
- **`distill-server`** — versioned truth server: immutable `truth-YYYY.MM`
  releases + `stable`/`testing`/`unstable` channels, provenance, retention,
  structured JSON ingest, funcfinder code-ingest, and three interfaces
  (MCP over stdio, HTTP/JSON, TCP), with zero-downtime channel hot-swap.
- Depends on `github.com/ruslano69/funcfinder` for code mapping via its public
  `analyze` API (funcfinder core stays out of this module's `internal`).

Feature history predating the split is preserved in the commit log (inherited
from funcfinder through v1.10.1).
