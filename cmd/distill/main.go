package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ruslano69/distill-docs/internal/cliutil"
	"github.com/ruslano69/distill-docs/internal/digest"
	"github.com/ruslano69/distill-docs/internal/docmeta"
	"github.com/ruslano69/distill-docs/internal/embed"
	"github.com/ruslano69/distill-docs/internal/knowledge"
	"github.com/ruslano69/distill-docs/internal/llm"
	"github.com/ruslano69/distill-docs/internal/version"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	// Global --db flag before the action.
	globalFS := flag.NewFlagSet("distill", flag.ContinueOnError)
	dbPath := globalFS.String("db", ".knowledge/docs.sqlite", "path to SQLite knowledge base")
	globalFS.Usage = printUsage

	// Handle --version before action parsing.
	for _, a := range os.Args[1:] {
		if a == "--version" || a == "-version" {
			version.PrintVersion("distill")
			return
		}
	}

	// Collect args up to (not including) the action word.
	var preAction, postAction []string
	foundAction := false
	actions := map[string]bool{"init": true, "add": true, "search": true, "suggest": true, "read": true, "count": true, "eval": true, "digest": true, "graph": true, "config": true}
	for i, a := range os.Args[1:] {
		if actions[a] {
			preAction = os.Args[1 : i+1]
			postAction = os.Args[i+2:]
			foundAction = true
			break
		}
	}
	if !foundAction {
		printUsage()
		os.Exit(1)
	}
	action := os.Args[len(preAction)+1]

	if err := globalFS.Parse(preAction); err != nil {
		os.Exit(1)
	}

	switch action {
	case "init":
		runInit(*dbPath)
	case "add":
		runAdd(*dbPath, postAction)
	case "search":
		runSearch(*dbPath, postAction)
	case "suggest":
		runSuggest(*dbPath, postAction)
	case "read":
		runRead(*dbPath, postAction)
	case "count":
		runCount(*dbPath, postAction)
	case "eval":
		runEval(*dbPath, postAction)
	case "digest":
		runDigest(*dbPath, postAction)
	case "graph":
		runGraph(*dbPath, postAction)
	case "config":
		runConfig(*dbPath, postAction)
	default:
		fatalf("unknown action %q", action)
	}
}

// runConfig sets or prints the per-corpus ingest defaults stored in the
// knowledge DB's settings table (chunk-size/overlap/strip-runes are corpus
// invariants; type/author are batch defaults). Only the flags actually passed
// are written; with no flags it prints the current settings. An explicit flag
// on `add` still overrides these. Shares the settings table with distill-server.
func runConfig(dbPath string, args []string) {
	fs := flag.NewFlagSet("config", flag.ExitOnError)
	chunkSize := fs.Int("chunk-size", 0, "default max chunk runes for file ingest")
	chunkOverlap := fs.Int("chunk-overlap", 0, "default chunk overlap runes")
	stripRunes := fs.String("strip-runes", "", "default junk runes to strip at index time (e.g. an OCR glyph)")
	docType := fs.String("type", "", "default document type")
	author := fs.String("author", "", "default author (provenance)")
	jsonOut := fs.Bool("json", false, "output JSON")
	fs.Parse(args)

	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		fatalf("mkdir: %v", err)
	}
	db, err := knowledge.Open(dbPath)
	if err != nil {
		fatalf("open db: %v", err)
	}
	defer db.Close()

	pairs := []knowledge.SettingFlag{
		{FlagName: "chunk-size", Key: knowledge.SettingChunkSize, Value: strconv.Itoa(*chunkSize)},
		{FlagName: "chunk-overlap", Key: knowledge.SettingChunkOverlap, Value: strconv.Itoa(*chunkOverlap)},
		{FlagName: "strip-runes", Key: knowledge.SettingStripRunes, Value: *stripRunes},
		{FlagName: "type", Key: knowledge.SettingType, Value: *docType},
		{FlagName: "author", Key: knowledge.SettingAuthor, Value: *author},
	}
	changed, err := knowledge.ApplySettingFlags(db, fs, pairs)
	if err != nil {
		fatalf("%v", err)
	}
	if !*jsonOut && changed > 0 {
		fmt.Fprintf(os.Stderr, "updated %d setting(s)\n", changed)
	}
	if err := knowledge.PrintSettings(os.Stdout, db, *jsonOut); err != nil {
		fatalf("read settings: %v", err)
	}
}

// runEval scores a golden query set (JSON: {"k":N,"queries":[{"query":...,
// "expect":["SPEC-3",...]}]}) against the knowledge base — the retrieval
// regression net. Run it before shipping an index and after any ranking/graph
// change; a drop in hit@k / MRR is the alarm.
func runEval(dbPath string, args []string) {
	fs := flag.NewFlagSet("eval", flag.ExitOnError)
	golden := fs.String("golden", "", "path to the golden eval set (JSON, required)")
	mode := fs.String("mode", "hybrid", "search mode to evaluate: fts|vec|hybrid")
	match := fs.String("match", "all", "how query tokens combine: all | any (OR, ranked by BM25)")
	expand := fs.Int("expand", 0, "expand each query into the corpus's vocabulary forms, N per token (0 = off)")
	cluster := fs.Bool("cluster", false, "fold duplicate hits via the L2 graph before truncating")
	fold := fs.Int64("fold-adjacent", 0, "collapse neighbouring chunks (ids within N) into one hit")
	recencyWindow := fs.Duration("recency-window", 0, "linear recency window, e.g. 720h (0 = off)")
	recencyWeight := fs.Float64("recency-weight", 0, "recency boost weight")
	priorityWeight := fs.Float64("priority-weight", 0, "weight on the numeric priority attribute")
	embedModel := fs.String("embed-model", "", "auto-embed queries via an Ollama model (for vec/hybrid)")
	embedURL := fs.String("embed-url", embed.DefaultURL, "embeddings endpoint")
	jsonOut := fs.Bool("json", false, "output JSON")
	fs.Parse(args)

	if *golden == "" {
		fatalf("--golden required")
	}
	set, err := knowledge.LoadEvalSet(*golden)
	if err != nil {
		fatalf("%v", err)
	}
	db, err := knowledge.Open(dbPath)
	if err != nil {
		fatalf("open db: %v", err)
	}
	defer db.Close()

	ec := embed.New(*embedURL, *embedModel)
	// The evaluated configuration must be the shipped one: whatever knob a
	// caller would pass to `search` is passed here too, or the number measures a
	// configuration nobody runs.
	run := func(q string, k int) ([]knowledge.Result, error) {
		var emb []float32
		if *mode == "vec" || *mode == "hybrid" {
			emb = embedOne(ec, q)
		}
		ftsQuery, ftsPrefix := q, true
		mm := knowledge.MatchMode(*match)
		if mm == knowledge.MatchAny {
			ftsQuery, ftsPrefix = knowledge.BuildFTSQueryMode(q, true, mm), false
		}
		if *expand > 0 {
			exps, err := knowledge.ExpandQuery(db, q, *expand)
			if err != nil {
				return nil, err
			}
			if len(exps) > 0 {
				ftsQuery, ftsPrefix = knowledge.ExpandedFTSQueryMode(exps, mm), false
			}
		}
		return knowledge.Search(db, knowledge.SearchOpts{
			Query: ftsQuery, Embedding: emb, Mode: *mode, Metric: knowledge.MetricCosine,
			Limit: k, Prefix: ftsPrefix, Cluster: *cluster, FoldAdjacent: *fold,
			Rank: knowledge.RankOpts{
				RecencyWindow: *recencyWindow, RecencyWeight: *recencyWeight,
				PriorityWeight: *priorityWeight,
			},
		})
	}
	rep, err := knowledge.Evaluate(set, run)
	if err != nil {
		fatalf("evaluate: %v", err)
	}

	if *jsonOut {
		json.NewEncoder(os.Stdout).Encode(map[string]any{
			"queries": rep.N, "k": set.K, "hit_at_k": rep.HitAtK, "mrr": rep.MRR})
		return
	}
	fmt.Printf("eval: %d queries @k=%d  hit@k=%.4f  MRR=%.4f  (mode=%s)\n",
		rep.N, set.K, rep.HitAtK, rep.MRR, *mode)
	for _, qs := range rep.Per {
		mark := "miss"
		if qs.Hit {
			mark = fmt.Sprintf("hit rr=%.3f", qs.ReciprocalRk)
		}
		fmt.Printf("  [%-4s] %s\n", mark, qs.Query)
	}
}

// runDigest runs the L2 knowledge-graph digester: (re)build the kNN geometry,
// then ask a local LLM to classify each candidate pair into a typed relation
// (supersedes/contradicts/...). Incremental and resumable — a pair whose
// content is unchanged since last digest is skipped. Requires --model (the
// Ollama generate model). Vectors must already be stored (digest reads the kNN
// geometry, which comes from docs_vec); if none exist there are no candidates.
func runDigest(dbPath string, args []string) {
	fs := flag.NewFlagSet("digest", flag.ExitOnError)
	model := fs.String("model", "", "Ollama generate model for classification (e.g. gemma4:12b) — required")
	llmURL := fs.String("llm-url", llm.DefaultURL, "generate endpoint")
	k := fs.Int("k", 5, "neighbors per doc considered as relation candidates")
	minConf := fs.Float64("min-confidence", 0.5, "drop proposed edges below this confidence")
	limit := fs.Int("limit", 0, "stop after classifying this many pairs (0 = all)")
	rebuildKNN := fs.Bool("rebuild-knn", true, "rebuild the kNN geometry before digesting")
	partition := fs.String("partition", "", "only pair documents sharing this metadata field (e.g. repo) — keeps a mixed corpus from relating unrelated projects")
	excludeTypes := fs.String("exclude-type", "", "comma-separated doc types kept out of the graph entirely (e.g. thinking) — the only lever that actually cuts cost")
	minSim := fs.Float64("min-similarity", 0, "drop candidate pairs below this cosine similarity (e.g. 0.7); a relation over an unrelated pair says nothing")
	jsonOut := fs.Bool("json", false, "output JSON")
	fs.Parse(args)

	if *model == "" {
		fatalf("--model required (e.g. --model gemma4:12b)")
	}

	db, err := knowledge.Open(dbPath)
	if err != nil {
		fatalf("open db: %v", err)
	}
	defer db.Close()

	client := digest.LLMClassifier{Client: llm.New(*llmURL, *model)}
	if !*jsonOut {
		fmt.Fprintf(os.Stderr, "digesting with %s (k=%d, min-confidence=%.2f)…\n", *model, *k, *minConf)
	}
	rep, err := digest.Run(context.Background(), db, client, digest.Options{
		K: *k, MinConfidence: *minConf, EnsureKNN: *rebuildKNN, Limit: *limit,
		Partition: *partition, ExcludeTypes: cliutil.SplitCSV(*excludeTypes), MinSimilarity: *minSim,
		Progress: cliutil.ProgressLine(os.Stderr, "digesting", "pairs", *jsonOut),
	})
	if err != nil {
		fatalf("digest: %v", err)
	}

	digest.PrintReport(os.Stdout, rep, *jsonOut)
	if !*jsonOut && rep.Candidates == 0 {
		fmt.Fprintln(os.Stderr, "note: no candidates — the kNN geometry is empty (ingest with --embed-model to store vectors)")
	}
}

// runGraph prints one doc's typed L2 relations as legible chains — the
// graph-response view that trades prose for structure. Resolve a doc by slug
// (SPEC-42) and show its outgoing typed edges (supersedes/elaborates/...) with
// confidence, status, and the digester's rationale.
func runGraph(dbPath string, args []string) {
	fs := flag.NewFlagSet("graph", flag.ExitOnError)
	slug := fs.String("slug", "", "doc slug to inspect, e.g. SPEC-42 (or pass as a bare arg)")
	limit := fs.Int("limit", 20, "max relations to show")
	jsonOut := fs.Bool("json", false, "output JSON")

	// Accept the slug as a bare positional in any position — otherwise Go's
	// flag package would silently drop --json on `graph SPEC-42 --json`.
	positional, rest := cliutil.SplitPositionalFlag(args)
	fs.Parse(rest)

	target := *slug
	if target == "" {
		target = positional
	}
	if target == "" {
		fatalf("--slug required (e.g. distill graph SPEC-42)")
	}
	id, err := knowledge.ParseSlugID(target)
	if err != nil {
		fatalf("%v", err)
	}

	db, err := knowledge.Open(dbPath)
	if err != nil {
		fatalf("open db: %v", err)
	}
	defer db.Close()

	doc, views, err := knowledge.RelationsView(db, id, *limit)
	if err != nil {
		fatalf("graph: %v", err)
	}

	if *jsonOut {
		type rel struct {
			Kind       string  `json:"kind"`
			Status     string  `json:"status"`
			Target     string  `json:"target"`
			Rationale  string  `json:"rationale,omitempty"`
			Model      string  `json:"model,omitempty"`
			Confidence float64 `json:"confidence"`
		}
		rels := make([]rel, len(views))
		for i, v := range views {
			rels[i] = rel{v.Kind, v.Status, v.TargetSlug, v.Rationale, v.Model, v.Confidence}
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		enc.Encode(map[string]any{"slug": doc.Slug(), "title": doc.Title, "relations": rels})
		return
	}

	fmt.Printf("%s  %s\n", doc.Slug(), doc.Title)
	if len(views) == 0 {
		fmt.Println("  (no typed relations — run `distill digest --model <m>` to build the L2 graph)")
		return
	}
	for _, v := range views {
		dstLabel := v.TargetSlug
		if v.TargetTitle != "" {
			dstLabel += " " + cliutil.Truncate(v.TargetTitle, 40)
		}
		fmt.Printf("  → %-12s → %s  [%s, conf %.2f]\n", v.Kind, dstLabel, v.Status, v.Confidence)
		if v.Rationale != "" {
			fmt.Printf("      %q\n", cliutil.Truncate(v.Rationale, 100))
		}
	}
}

func runInit(dbPath string) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		fatalf("mkdir: %v", err)
	}
	db, err := knowledge.Open(dbPath)
	if err != nil {
		fatalf("open: %v", err)
	}
	db.Close()
	fmt.Fprintf(os.Stderr, "knowledge base ready: %s\n", dbPath)
}

func runAdd(dbPath string, args []string) {
	fs := flag.NewFlagSet("add", flag.ExitOnError)
	title := fs.String("title", "", "document title (required without --file)")
	content := fs.String("content", "", "document content (required without --file)")
	file := fs.String("file", "", "ingest a .txt/.md/.pdf file (splits into chunks)")
	session := fs.String("session", "", "ingest a Claude Code transcript .jsonl (per-turn, historical timestamps)")
	urlFlag := fs.String("url", "", "crawl a documentation website and ingest all pages")
	maxPages := fs.Int("max-pages", 200, "max pages to crawl (with --url)")
	chunkSize := fs.Int("chunk-size", 800, "max chunk size in runes (with --file)")
	chunkOverlap := fs.Int("chunk-overlap", 80, "overlap runes between chunks (with --file)")
	docType := fs.String("type", "general", "document type: general|tool_usage|error|scenario")
	stripRunes := fs.String("strip-runes", "", "junk runes to strip at index time (e.g. an OCR separator glyph: --strip-runes Ω)")
	meta := fs.String("meta", "{}", "raw metadata JSON base; the structured flags below overlay it")
	author := fs.String("author", "", "author (provenance)")
	rank := docmeta.RegisterRankFlags(fs)
	embeddingRaw := fs.String("embedding", "", "comma-separated float32 values (single doc only; overrides --embed-model)")
	embedModel := fs.String("embed-model", "", "auto-embed ingested text via an Ollama model (e.g. qwen3-embedding:0.6b); enables vec/hybrid search. Empty = BYO/FTS only")
	embedURL := fs.String("embed-url", embed.DefaultURL, "embeddings endpoint (with --embed-model)")
	jsonOut := fs.Bool("json", false, "output JSON")
	fs.Parse(args)

	ec := embed.New(*embedURL, *embedModel)

	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		fatalf("mkdir: %v", err)
	}
	db, err := knowledge.Open(dbPath)
	if err != nil {
		fatalf("open db: %v", err)
	}
	defer db.Close()

	// Corpus settings supply defaults for chunk/type/author/strip; an
	// explicitly-passed flag still overrides them (see `distill config`).
	r, err := knowledge.NewFlagResolver(db, fs)
	if err != nil {
		fatalf("read settings: %v", err)
	}
	chunkOpts := knowledge.ChunkOpts{
		MaxRunes:     r.Int("chunk-size", knowledge.SettingChunkSize, *chunkSize),
		OverlapRunes: r.Int("chunk-overlap", knowledge.SettingChunkOverlap, *chunkOverlap),
	}
	strip := r.Str("strip-runes", knowledge.SettingStripRunes, *stripRunes)
	typ := r.Str("type", knowledge.SettingType, *docType)
	aut := r.Str("author", knowledge.SettingAuthor, *author)

	// Structured ranking/provenance flags overlay the raw --meta base, so
	// `--topic auth --pinned` and `--meta '{"custom":"x"}'` compose (the shared
	// docmeta binder — same metadata contract as distill-server).
	dm := docmeta.Meta{Author: aut}
	rank.Apply(&dm)
	metaStr, err := docmeta.Merge(*meta, dm)
	if err != nil {
		fatalf("%v", err)
	}

	if *urlFlag != "" {
		opts := knowledge.CrawlOpts{MaxPages: *maxPages, ChunkOpts: chunkOpts}
		var fetched int
		progress := func(done, queued int, pageURL string) {
			fetched = done
			if !*jsonOut {
				fmt.Fprintf(os.Stderr, "\r  crawling [%d fetched, %d queued] %s", done, queued, cliutil.Truncate(pageURL, 60))
			}
		}
		chunks, err := knowledge.IngestWeb(*urlFlag, opts, progress)
		if !*jsonOut {
			fmt.Fprintln(os.Stderr) // newline after progress line
		}
		if err != nil {
			fatalf("crawl: %v", err)
		}
		for i := range chunks {
			chunks[i].Content = knowledge.NormalizeForIndex(chunks[i].Content, strip)
		}
		vecs := embedChunks(ec, chunks, embedProgress(*jsonOut))
		var ids []int64
		for i, ch := range chunks {
			id, err := knowledge.Add(db, ch.Title, ch.Content, typ, metaStr, chunkVec(vecs, i))
			if err != nil {
				fatalf("add chunk: %v", err)
			}
			ids = append(ids, id)
		}
		if *jsonOut {
			json.NewEncoder(os.Stdout).Encode(map[string]any{"ids": ids, "chunks": len(ids), "pages": fetched})
		} else {
			fmt.Fprintf(os.Stderr, "ingested %d chunks from %d pages (%s)\n", len(ids), fetched, *urlFlag)
		}
		return
	}

	if *file != "" {
		chunks, err := knowledge.IngestFile(*file, chunkOpts)
		if err != nil {
			var ocrErr *knowledge.OCRQualityError
			if errors.As(err, &ocrErr) {
				if *jsonOut {
					json.NewEncoder(os.Stdout).Encode(map[string]any{
						"error": "bad_ocr",
						"score": ocrErr.Score,
						"file":  ocrErr.Path,
					})
					os.Exit(2)
				}
				fmt.Fprintf(os.Stderr, "skipped: bad OCR quality in %s (score %.2f)\n", ocrErr.Path, ocrErr.Score)
				fmt.Fprintf(os.Stderr, "hint: run OCR correction (e.g. ocrmypdf) before indexing\n")
				os.Exit(2)
			}
			fatalf("ingest: %v", err)
		}
		for i := range chunks {
			chunks[i].Content = knowledge.NormalizeForIndex(chunks[i].Content, strip)
		}
		vecs := embedChunks(ec, chunks, embedProgress(*jsonOut))
		var ids []int64
		for i, ch := range chunks {
			id, err := knowledge.Add(db, ch.Title, ch.Content, typ, metaStr, chunkVec(vecs, i))
			if err != nil {
				fatalf("add chunk: %v", err)
			}
			ids = append(ids, id)
		}
		if *jsonOut {
			json.NewEncoder(os.Stdout).Encode(map[string]any{"ids": ids, "chunks": len(ids)})
		} else {
			fmt.Fprintf(os.Stderr, "ingested %d chunks from %s\n", len(ids), *file)
		}
		return
	}

	if *session != "" {
		// aut, not *author: the corpus-level author setting applies to a session
		// import exactly as it does to a file ingest.
		runAddSession(db, ec, *session, chunkOpts, aut, *jsonOut)
		return
	}

	if *title == "" || *content == "" {
		fatalf("--title and --content are required (or use --file)")
	}
	normalized := knowledge.NormalizeForIndex(*content, strip)
	emb := parseEmbedding(*embeddingRaw)
	if len(emb) == 0 {
		emb = embedOne(ec, normalized)
	}
	id, err := knowledge.Add(db, *title, normalized, typ, metaStr, emb)
	if err != nil {
		fatalf("add: %v", err)
	}
	if *jsonOut {
		json.NewEncoder(os.Stdout).Encode(map[string]any{"id": id})
	} else {
		fmt.Fprintf(os.Stderr, "added id=%d\n", id)
	}
}

// runAddSession ingests a Claude Code session transcript (.jsonl): each turn
// (user prompt, assistant reply, assistant thinking) becomes one or more docs,
// typed by role so the three "slices of knowledge" stay separable — `--type
// thinking` isolates reasoning, `--type assistant` the answers. Crucially it
// preserves each turn's real timestamp (AddAt), so recency ranking and
// chronology reflect when things were actually said, not import time.
func runAddSession(db *sql.DB, ec *embed.Client, path string, opts knowledge.ChunkOpts, author string, jsonOut bool) {
	turns, err := knowledge.ParseSession(path)
	if err != nil {
		fatalf("%v", err)
	}
	// A transcript records the machine, not the person: the file has no identity
	// beyond "external user", so authorship has to come from the caller. Without
	// it a shared corpus cannot answer whose expertise a turn is.
	if author != "" {
		for i := range turns {
			turns[i].Author = author
		}
	}
	chunks := knowledge.ChunkSessionTurns(turns, opts)
	if len(chunks) == 0 {
		fatalf("no conversational turns found in %s", path)
	}

	// Reuse the batched embedder: it degrades to no-vectors on failure.
	kc := make([]knowledge.Chunk, len(chunks))
	for i, c := range chunks {
		kc[i] = knowledge.Chunk{Content: c.Content}
	}
	vecs := embedChunks(ec, kc, embedProgress(jsonOut))

	byKind := map[string]int{}
	var minTS, maxTS int64
	ids := make([]int64, 0, len(chunks))
	for i, c := range chunks {
		id, err := knowledge.AddAt(db, c.Title, c.Content, c.Turn.Kind, c.Turn.Metadata(), chunkVec(vecs, i), c.Turn.Timestamp)
		if err != nil {
			fatalf("add turn: %v", err)
		}
		ids = append(ids, id)
		byKind[c.Turn.Kind]++
		if ts := c.Turn.Timestamp; ts > 0 {
			if minTS == 0 || ts < minTS {
				minTS = ts
			}
			if ts > maxTS {
				maxTS = ts
			}
		}
	}

	if jsonOut {
		json.NewEncoder(os.Stdout).Encode(map[string]any{
			"docs": len(ids), "turns": len(turns), "by_kind": byKind,
			"from": minTS, "to": maxTS,
		})
		return
	}
	fmt.Fprintf(os.Stderr, "ingested %d docs from %d turns (%s)\n", len(ids), len(turns), filepath.Base(path))
	for _, k := range []string{"user", "assistant", "thinking"} {
		if n := byKind[k]; n > 0 {
			fmt.Fprintf(os.Stderr, "  %-10s %d\n", k, n)
		}
	}
	if minTS > 0 {
		fmt.Fprintf(os.Stderr, "  span       %s → %s\n",
			time.Unix(minTS, 0).UTC().Format("2006-01-02 15:04"),
			time.Unix(maxTS, 0).UTC().Format("2006-01-02 15:04"))
	}
}

func runSearch(dbPath string, args []string) {
	fs := flag.NewFlagSet("search", flag.ExitOnError)
	query := fs.String("query", "", "FTS/regex query string")
	embeddingRaw := fs.String("embedding", "", "comma-separated float32 values (overrides --embed-model)")
	embedModel := fs.String("embed-model", "", "auto-embed the query via an Ollama model (e.g. qwen3-embedding:0.6b) for vec/hybrid. Empty = BYO/FTS only")
	embedURL := fs.String("embed-url", embed.DefaultURL, "embeddings endpoint (with --embed-model)")
	mode := fs.String("mode", "hybrid", "search mode: fts|vec|hybrid|regex")
	metricRaw := fs.String("metric", "cosine", "distance metric: cosine|l2 (vec/hybrid modes)")
	filterType := fs.String("filter-type", "", "pre-filter by document type before vector or regex search")
	limit := fs.Int("limit", 10, "maximum results")
	prefix := fs.Bool("prefix", true, "auto-append wildcard to FTS tokens (e.g. call → call*)")
	clarify := fs.Int("clarify", 0, "cross-check the top N hits with an LLM for contradictions/supersession (needs --clarify-model); nothing is stored")
	clarifyModel := fs.String("clarify-model", "", "Ollama generate model for --clarify (e.g. gemma4:12b)")
	llmURL := fs.String("llm-url", llm.DefaultURL, "generate endpoint for --clarify")
	clarifyGap := fs.Int64("clarify-gap", 2, "skip --clarify pairs whose ids are closer than this; consecutive chunks of one passage differ in detail and read as contradictions (1 = check every pair)")
	match := fs.String("match", "all", "how query tokens combine: all (every token in one chunk) | any (OR, ranked by BM25 — right for questions)")
	expand := fs.Int("expand", 0, "expand each query token into the corpus's own vocabulary forms, N per token (0 = off); prints what it expanded to")
	// Stage-1 facet filters + ranking signals; all optional, zero = off.
	topic := fs.String("topic", "", "scope to a topic facet")
	role := fs.String("role", "", "scope to (and, with --role-affinity, boost) a role")
	recencyWindow := fs.Duration("recency-window", 0, "linear recency window, e.g. 720h (0 = off)")
	recencyWeight := fs.Float64("recency-weight", 0, "recency boost weight")
	priorityWeight := fs.Float64("priority-weight", 0, "weight on the numeric priority attribute")
	pinnedBoost := fs.Float64("pinned-boost", 0, "additive boost for pinned docs")
	roleAffinity := fs.Float64("role-affinity", 0, "additive boost when role_tags include --role")
	excludeSuperseded := fs.Bool("exclude-superseded", false, "drop docs another doc supersedes")
	graph := fs.Int("graph", 0, "graph-aware: annotate each hit with up to N typed L2 relations (0 = off)")
	cluster := fs.Bool("cluster", false, "collapse duplicate hits into their top-ranked representative")
	fold := fs.Int64("fold-adjacent", 0, "collapse neighbouring chunks (ids within N) into one hit, so k slots hold k passages instead of one repeated")
	ctxChunks := fs.Int("context", 0, "attach N chunks on each side of every hit — the answer often sits just past the chunk that matched")
	arms := fs.Bool("arms", false, "report each retrieval arm separately with its provenance instead of fusing them into one ranking")
	jsonOut := fs.Bool("json", false, "output JSON")
	fs.Parse(args)

	if *query == "" && *embeddingRaw == "" {
		fatalf("--query or --embedding required")
	}

	metric := knowledge.MetricCosine
	if *metricRaw == "l2" {
		metric = knowledge.MetricL2
	}

	db, err := knowledge.Open(dbPath)
	if err != nil {
		fatalf("open db: %v", err)
	}
	defer db.Close()

	emb := parseEmbedding(*embeddingRaw)
	if len(emb) == 0 && *query != "" {
		emb = embedOne(embed.New(*embedURL, *embedModel), *query)
	}

	if *arms {
		// Arms exist for questions, and a question AND-ed over its tokens returns
		// nothing (measured: hit@5 0.000). Unless the caller asked for a specific
		// rule, use "any" here and let BM25 rank the partial matches.
		armMatch := knowledge.MatchMode(*match)
		if !flagPassed(fs, "match") {
			armMatch = knowledge.MatchAny
		}
		runSearchArms(db, knowledge.ArmsOpts{
			Query: *query, Embedding: emb, Limit: *limit, Metric: metric,
			Match: armMatch, Expand: *expand,
			FoldAdjacent: *fold, PreviewRunes: 110,
		}, *jsonOut)
		return
	}

	// Vocabulary expansion rewrites the keyword arm of the query into the forms
	// the corpus actually holds. Applied here rather than inside Search so the
	// caller can show the result: a widened query that nobody sees is as opaque
	// as a threshold that quietly narrows one.
	ftsQuery, ftsPrefix := *query, *prefix
	if knowledge.MatchMode(*match) == knowledge.MatchAny {
		ftsQuery, ftsPrefix = knowledge.BuildFTSQueryMode(*query, *prefix, knowledge.MatchAny), false
	}
	var expansions []knowledge.Expansion
	if *expand > 0 && *query != "" && *mode != "regex" {
		expansions, err = knowledge.ExpandQuery(db, *query, *expand)
		if err != nil {
			fatalf("expand: %v", err)
		}
		if len(expansions) > 0 {
			ftsQuery = knowledge.ExpandedFTSQueryMode(expansions, knowledge.MatchMode(*match))
			ftsPrefix = false // the forms are exact terms from the index
		}
		if !*jsonOut {
			printExpansion(expansions)
		}
	}
	var results []knowledge.Result
	if *mode == "regex" {
		if *query == "" {
			fatalf("--query required for regex mode")
		}
		results, err = knowledge.SearchRegex(db, *query, *limit, *filterType)
	} else {
		if *mode == "vec" && len(emb) == 0 {
			fatalf("--embedding (or --embed-model) required for vec mode")
		}
		results, err = knowledge.Search(db, knowledge.SearchOpts{
			Query: ftsQuery, Embedding: emb, Mode: *mode, Metric: metric,
			Limit: *limit, Prefix: ftsPrefix,
			Filter: knowledge.Filter{Type: *filterType, Role: *role, Topic: *topic},
			Rank: knowledge.RankOpts{
				RecencyWindow: *recencyWindow, RecencyWeight: *recencyWeight,
				PriorityWeight: *priorityWeight, PinnedBoost: *pinnedBoost,
				RoleAffinity: *roleAffinity, ExcludeSuperseded: *excludeSuperseded,
			},
			GraphExpand:  *graph,
			Context:      *ctxChunks,
			Cluster:      *cluster,
			FoldAdjacent: *fold,
		})
	}
	if err != nil {
		fatalf("search: %v", err)
	}
	// Clarification runs after ranking, over the hits themselves: the pair count
	// is bounded by what was actually returned, so the cost is known before it is
	// paid — unlike a full digest pass, which classifies the corpus before any
	// question exists. Findings are printed, never written to the database.
	var conflicts []digest.Conflict
	if *clarify > 0 && len(results) > 1 {
		if *clarifyModel == "" {
			fatalf("--clarify needs --clarify-model (e.g. --clarify-model gemma4:12b)")
		}
		docs := make([]knowledge.Doc, 0, len(results))
		for _, r := range results {
			docs = append(docs, r.Doc)
		}
		checker := digest.LLMConflictChecker{Client: llm.New(*llmURL, *clarifyModel)}
		conflicts, err = digest.Clarify(context.Background(), checker, docs, digest.ClarifyOpts{
			MaxDocs:  *clarify,
			MinIDGap: *clarifyGap,
			Progress: cliutil.ProgressLine(os.Stderr, "clarifying", "pairs", *jsonOut),
		})
		if err != nil {
			fatalf("clarify: %v", err)
		}
		if !*jsonOut {
			printConflicts(conflicts)
		}
	}

	printSearchOutput(results, expansions, conflicts, *jsonOut)
}

// runSearchArms answers with each instrument's own result rather than a fused
// ranking. Fusion was measured worse than the better arm (hit@5 0.667 against
// 0.833) and it discards the provenance a caller needs to judge a hit: whether
// it came from an exact term match, a semantic neighbourhood, or both.
func runSearchArms(db *sql.DB, o knowledge.ArmsOpts, jsonOut bool) {
	res, err := knowledge.SearchArms(db, o)
	if err != nil {
		fatalf("arms: %v", err)
	}
	if jsonOut {
		encodeIndented(res)
		return
	}
	if len(res.Vocabulary) > 0 {
		fmt.Fprintln(os.Stderr, "# vocabulary")
		printExpansion(res.Vocabulary)
	}
	for _, a := range res.Arms {
		fmt.Printf("── %s", a.Name)
		if a.Query != "" {
			fmt.Printf("  %s", cliutil.Truncate(a.Query, 70))
		}
		fmt.Println()
		if a.Note != "" {
			fmt.Printf("   (%s)\n", a.Note)
		}
		if len(a.Hits) == 0 && a.Note == "" {
			fmt.Println("   (no hits)")
		}
		for _, h := range a.Hits {
			folded := ""
			if len(h.Folded) > 0 {
				folded = fmt.Sprintf("  +%d свёрнуто", len(h.Folded))
			}
			fmt.Printf("   %d. %-16s %.4f%s\n", h.Rank, h.Slug, h.Score, folded)
			if h.Preview != "" {
				fmt.Printf("      %s\n", cliutil.Truncate(h.Preview, 110))
			}
		}
	}
	if len(res.Agreement) > 0 {
		fmt.Println("── agreement (both arms)")
		for _, ag := range res.Agreement {
			fmt.Printf("   %-16s %v\n", ag.Slug, ag.Ranks)
		}
	}
}

// runSuggest is the vocabulary front-door for the local knowledge base: it
// answers "which terms actually exist to search for" from the FTS index's own
// dictionary, so a caller looks up the corpus's real (and, in inflected
// languages, unguessable) forms instead of guessing a keyword and getting zero
// hits. The release-side twin is `distill-server suggest`; both read the same
// docs_vocab view created by the shared schema.
func runSuggest(dbPath string, args []string) {
	fs := flag.NewFlagSet("suggest", flag.ExitOnError)
	prefix := fs.String("prefix", "", "term prefix — the vocabulary front-door for FTS (required)")
	relativeTo := fs.String("relative-to", "", "compute IDF relative to a partition (a doc type, e.g. reference_ru) instead of the whole corpus")
	numbers := fs.Bool("numbers", false, "include pure-digit tokens (page/line numbers), off by default as they are useless keys")
	limit := fs.Int("limit", 20, "max terms")
	jsonOut := fs.Bool("json", false, "output JSON")
	fs.Parse(args)

	if *prefix == "" {
		fatalf("--prefix required")
	}
	db, err := knowledge.Open(dbPath)
	if err != nil {
		fatalf("open db: %v", err)
	}
	defer db.Close()

	var terms []knowledge.Term
	if *relativeTo != "" {
		terms, err = knowledge.SuggestRelativeTo(db, *prefix, *relativeTo, *limit, *numbers)
	} else {
		terms, err = knowledge.Suggest(db, *prefix, *limit, *numbers)
	}
	if err != nil {
		fatalf("suggest: %v", err)
	}
	if *jsonOut {
		json.NewEncoder(os.Stdout).Encode(terms)
		return
	}
	scope := "corpus"
	if *relativeTo != "" {
		scope = "partition " + *relativeTo
	}
	fmt.Fprintf(os.Stderr, "# %d terms matching %q* in %s  (IDF relative to %s; higher = sharper key)\n",
		len(terms), *prefix, filepath.Base(dbPath), scope)
	cliutil.PrintTerms(os.Stdout, terms)
}

func runCount(dbPath string, args []string) {
	fs := flag.NewFlagSet("count", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "output JSON")
	fs.Parse(args)

	db, err := knowledge.Open(dbPath)
	if err != nil {
		fatalf("open db: %v", err)
	}
	defer db.Close()

	n, err := knowledge.Count(db)
	if err != nil {
		fatalf("count: %v", err)
	}
	if *jsonOut {
		json.NewEncoder(os.Stdout).Encode(map[string]any{"count": n})
	} else {
		fmt.Println(n)
	}
}

// embedChunks embeds every chunk's content in one batch request when a model
// is configured. On any failure it warns once and returns nil, so ingestion
// degrades to stored-without-vectors (FTS still works) rather than aborting a
// large crawl/file over a transient embedder hiccup.
// embedBatchSize bounds how many chunks go in one embedding request, so a
// large ingest (a whole PDF = thousands of chunks) doesn't send one giant
// request that blows the embedder's per-request timeout. A failed batch
// degrades just its own chunks to no-vector (FTS still works for them),
// leaving the rest embedded — resilient rather than all-or-nothing.
const embedBatchSize = 128

// progress, when non-nil, is called after every batch with the number of chunks
// processed so far and the total — embedding is the slow half of a large ingest
// (a 9k-line transcript is minutes of silence otherwise), and without it the
// command is indistinguishable from a hang.
func embedChunks(ec *embed.Client, chunks []knowledge.Chunk, progress func(done, total int)) [][]float32 {
	if !ec.Enabled() || len(chunks) == 0 {
		return nil
	}
	vecs := make([][]float32, len(chunks))
	warned := false
	for start := 0; start < len(chunks); start += embedBatchSize {
		end := start + embedBatchSize
		if end > len(chunks) {
			end = len(chunks)
		}
		texts := make([]string, end-start)
		for i := start; i < end; i++ {
			texts[i-start] = chunks[i].Content
		}
		batch, err := ec.EmbedBatch(texts)
		if err != nil {
			if !warned {
				// Break the redrawn status line first, or the warning lands
				// mid-line and smears over the counter.
				lead := ""
				if progress != nil {
					lead = "\n"
				}
				fmt.Fprintf(os.Stderr, lead+"warn: embedding batch failed (%v); those chunks stored without vectors (FTS only)\n", err)
				warned = true
			}
		} else {
			copy(vecs[start:end], batch)
		}
		// Reported on the failure path too: a degraded batch still advances the
		// run, and a counter that stalls reads as a hang.
		if progress != nil {
			progress(end, len(chunks))
		}
	}
	return vecs
}

// embedProgress is the shared status line, labelled for the embedding pass.
func embedProgress(jsonOut bool) func(done, total int) {
	return cliutil.ProgressLine(os.Stderr, "embedding", "chunks", jsonOut)
}

// chunkVec safely indexes a (possibly nil) batch-embedding result.
func chunkVec(vecs [][]float32, i int) []float32 {
	if vecs == nil || i >= len(vecs) {
		return nil
	}
	return vecs[i]
}

// embedOne embeds a single text when a model is configured, degrading to nil
// (no vector / FTS fallback) with a warning on failure rather than crashing.
func embedOne(ec *embed.Client, text string) []float32 {
	if !ec.Enabled() {
		return nil
	}
	v, err := ec.Embed(text)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warn: embedding failed (%v); falling back to FTS\n", err)
		return nil
	}
	return v
}

func parseEmbedding(raw string) []float32 {
	emb, err := cliutil.ParseEmbedding(raw)
	if err != nil {
		fatalf("%v", err)
	}
	return emb
}

// resultsJSON converts search hits into the machine-readable shape. Split out
// of printResults so the plain result array and the expansion-wrapped object
// serialise identically — the same hit must not describe itself differently
// depending on which flag produced it.
func resultsJSON(results []knowledge.Result) any {

	type jsonRelation struct {
		Kind     string  `json:"kind"`
		Outgoing bool    `json:"outgoing"`
		Target   string  `json:"target"`
		Weight   float64 `json:"weight"`
		Status   string  `json:"status"`
	}
	type jsonResult struct {
		ID           int64          `json:"id"`
		Slug         string         `json:"slug"`
		Title        string         `json:"title"`
		Content      string         `json:"content"`
		Type         string         `json:"type"`
		CreatedAt    int64          `json:"created_at"`
		Metadata     string         `json:"metadata"`
		Snippet      string         `json:"snippet,omitempty"`
		FTSRank      float64        `json:"fts_rank,omitempty"`
		VecDist      float64        `json:"vec_dist,omitempty"`
		HybridScore  float64        `json:"hybrid_score,omitempty"`
		Score        float64        `json:"score,omitempty"`
		Superseded   bool           `json:"superseded,omitempty"`
		Contradicted bool           `json:"contradicted,omitempty"`
		Relations    []jsonRelation `json:"relations,omitempty"`
		Folded       []string       `json:"folded,omitempty"`
	}
	out := make([]jsonResult, len(results))
	for i, r := range results {
		var rels []jsonRelation
		for _, rel := range r.Relations {
			rels = append(rels, jsonRelation{rel.Kind, rel.Outgoing, rel.TargetSlug, rel.Weight, rel.Status})
		}
		out[i] = jsonResult{
			ID:           r.ID,
			Slug:         r.Slug(),
			Title:        r.Title,
			Content:      r.Content,
			Type:         r.Type,
			CreatedAt:    r.CreatedAt,
			Metadata:     r.Metadata,
			Snippet:      r.Snippet,
			FTSRank:      r.FTSRank,
			VecDist:      r.VecDist,
			HybridScore:  r.HybridScore,
			Score:        r.Score,
			Superseded:   r.Superseded(),
			Contradicted: r.Contradicted(),
			Relations:    rels,
			Folded:       r.Folded,
		}
	}
	return out
}

func printResults(results []knowledge.Result, asJSON bool) {
	if asJSON {
		encodeIndented(resultsJSON(results))
		return
	}
	for _, r := range results {
		// A "don't ground on this" banner when the graph says the hit is
		// obsolete or disputed (only populated when --graph is on).
		var warn string
		if r.Superseded() {
			warn += "  ⚠ superseded"
		}
		if r.Contradicted() {
			warn += "  ⚠ contradicted"
		}
		if n := len(r.Folded); n > 0 {
			warn += fmt.Sprintf("  ⊕ %d dup", n)
		}
		// Preview() shows the keyword-in-context snippet when present (rune-safe,
		// never a byte-slice that could split a multi-byte character), falling
		// back to a rune-safe content head otherwise.
		fmt.Printf("[%s] %s  (%s)%s\n    %s\n", r.Slug(), r.Title, r.Type, warn, r.Preview(120))
		if len(r.Folded) > 0 {
			fmt.Printf("      ⊕ folds %s (duplicates)\n", strings.Join(r.Folded, ", "))
		}
		for _, c := range r.Context {
			side := "↑"
			if c.ID > r.ID {
				side = "↓"
			}
			fmt.Printf("      %s %-14s %s\n", side, c.Slug(), cliutil.Truncate(strings.ReplaceAll(c.Content, "\n", " "), 100))
		}
		for _, rel := range r.Relations {
			arrow := fmt.Sprintf("→ %s → %s", rel.Kind, rel.TargetSlug)
			if !rel.Outgoing {
				arrow = fmt.Sprintf("← %s ← %s", rel.Kind, rel.TargetSlug)
			}
			fmt.Printf("      %s  [%s, %.2f]\n", arrow, rel.Status, rel.Weight)
		}
		fmt.Println()
	}
}

func printUsage() {
	fmt.Fprint(os.Stderr, `distill — knowledge base with FTS5 + vector hybrid search

Actions:
  init    Create or verify the knowledge base
  add     Add a document
  search  Search documents
  read    Print a chunk with its surrounding chunks
  suggest Look up which terms actually exist in the FTS vocabulary (+IDF) before searching
  count   Print total document count
  config  Set/print per-corpus ingest defaults (chunk-size/overlap/type/author/strip-runes)
  digest  Build the L2 typed knowledge graph (LLM classifies kNN neighbors)
  graph   Show a doc's typed relations (supersedes/elaborates/...)

Usage:
  distill [--db <path>] init
  distill [--db <path>] add    --title <t> --content <c> [--type <t>] [--meta <json>] [--embedding <floats> | --embed-model <m>] [--json]
  distill [--db <path>] add    --file <path.txt|md|pdf>  [--type <t>] [--chunk-size N] [--chunk-overlap N] [--embed-model <m>] [--json]
  distill [--db <path>] add    --url  <https://...>      [--type <t>] [--chunk-size N] [--max-pages N] [--embed-model <m>] [--json]
  distill [--db <path>] search --query <q>               [--embedding <floats> | --embed-model <m>] [--mode fts|vec|hybrid|regex] [--arms] [--expand N] [--clarify N --clarify-model <m> --clarify-gap N] [--filter-type --topic --role] [--recency-window --recency-weight --priority-weight --pinned-boost --role-affinity --exclude-superseded] [--limit N] [--json]
  distill [--db <path>] suggest --prefix <p>              [--relative-to <type>] [--numbers] [--limit N] [--json]   (FTS vocabulary + IDF; pure-digit tokens filtered unless --numbers)
  distill [--db <path>] read   --id <N>                  [--context K] [--json]   (a chunk and its neighbours)
  distill [--db <path>] count  [--json]
  distill [--db <path>] config [--chunk-size --chunk-overlap --type --author --strip-runes]   (per-corpus ingest defaults; no flags = print; add flags override)
  distill [--db <path>] eval   --golden <set.json>       [--mode fts|vec|hybrid] [--embed-model <m>] [--json]   (retrieval regression: hit@k + MRR)
  distill [--db <path>] digest --model <ollama-model>    [--k N] [--min-confidence F] [--limit N] [--rebuild-knn] [--partition <meta-field>] [--json]   (L2 typed graph)
  distill [--db <path>] graph  <SLUG>                    [--limit N] [--json]   (typed relations of one doc)

Default --db: .knowledge/docs.sqlite
Embedding format: comma-separated float32 values, e.g. "0.1,0.2,0.3" or "[0.1,0.2,0.3]"
Auto-embedding: --embed-model <ollama-model> (e.g. qwen3-embedding:0.6b) embeds text at add/search
  time via --embed-url (default `+embed.DefaultURL+`); enables real vec/hybrid without hand-passing
  --embedding. Embed add and search with the SAME model. Degrades to FTS if the endpoint is down.
`)
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "error: "+format+"\n", args...)
	os.Exit(1)
}

// printExpansion shows what the query became. The dropped weak keys are listed
// too: "why didn't it find X" is usually answered by a term that was left out,
// and that answer should not require reading the source.
func printExpansion(exps []knowledge.Expansion) {
	if len(exps) == 0 {
		return
	}
	fmt.Fprintln(os.Stderr, "# query expanded to the corpus's own vocabulary")
	for _, e := range exps {
		if e.Note != "" && len(e.Forms) == 0 && len(e.Dropped) == 0 {
			fmt.Fprintf(os.Stderr, "  %-16s → (%s)\n", e.Token, e.Note)
			continue
		}
		if len(e.Forms) == 0 && len(e.Dropped) == 0 && len(e.Near) > 0 {
			near := make([]string, 0, len(e.Near))
			for _, t := range e.Near {
				near = append(near, fmt.Sprintf("%s(%d)", t.Term, t.Docs))
			}
			fmt.Fprintf(os.Stderr, "  %-16s → not in corpus. Did you mean: %s\n", e.Token, strings.Join(near, ", "))
			continue
		}
		if len(e.Forms) == 0 && len(e.Dropped) == 0 {
			fmt.Fprintf(os.Stderr, "  %-16s → (no such term in this corpus; kept as written)\n", e.Token)
			continue
		}
		forms := make([]string, 0, len(e.Forms))
		for _, f := range e.Forms {
			forms = append(forms, fmt.Sprintf("%s(%d)", f.Term, f.Docs))
		}
		fmt.Fprintf(os.Stderr, "  %-16s → %s\n", e.Token, strings.Join(forms, ", "))
		if len(e.Dropped) > 0 {
			dropped := make([]string, 0, len(e.Dropped))
			for _, d := range e.Dropped {
				dropped = append(dropped, fmt.Sprintf("%s(idf %.2f)", d.Term, d.IDF))
			}
			fmt.Fprintf(os.Stderr, "  %-16s   dropped as weak: %s\n", "", strings.Join(dropped, ", "))
		}
	}
}

// printResultsWithExpansion prints the hits, and under --json wraps them with
// the expansion so a machine caller can see the same thing a human does. The
// bare-array JSON shape is preserved when no expansion happened, so existing
// consumers are unaffected by a flag they don't pass.
// printConflicts renders what the clarification found. Silence is a real
// answer here — "no conflicts among these hits" is the expected outcome, and
// saying so is more useful than printing nothing.
func printConflicts(cs []digest.Conflict) {
	if len(cs) == 0 {
		fmt.Fprintln(os.Stderr, "# clarify: no contradiction or supersession among these hits")
		return
	}
	fmt.Fprintf(os.Stderr, "# clarify: %d finding(s) — proposed, not stored\n", len(cs))
	for _, c := range cs {
		fmt.Fprintf(os.Stderr, "  %s %s %s  (%.2f)\n", c.ASlug, c.Kind, c.BSlug, c.Confidence)
		fmt.Fprintf(os.Stderr, "      %q\n", cliutil.Truncate(c.Rationale, 140))
	}
}

// printSearchOutput prints the hits, wrapping them with whatever diagnostics
// this invocation produced. The bare-array JSON shape is preserved when no
// optional flag was passed, so existing consumers are unaffected.
func printSearchOutput(results []knowledge.Result, exps []knowledge.Expansion, cs []digest.Conflict, asJSON bool) {
	if !asJSON || (len(exps) == 0 && cs == nil) {
		printResults(results, asJSON)
		return
	}
	out := map[string]any{"results": resultsJSON(results)}
	if len(exps) > 0 {
		out["expansion"] = exps
	}
	if cs != nil {
		out["conflicts"] = cs
	}
	encodeIndented(out)
}

// encodeIndented writes v as indented JSON to stdout — the single place the
// CLI's machine-readable output is formatted.
func encodeIndented(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}

// flagPassed reports whether the caller actually set a flag, as opposed to it
// holding its default — the difference between "use any" and "use the default,
// which for this subcommand is not the package default".
func flagPassed(fs *flag.FlagSet, name string) bool {
	seen := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			seen = true
		}
	})
	return seen
}

// runRead prints a chunk and its neighbours — the "now show me the surrounding
// text" primitive the server has had all along and the local CLI had not.
// Search finds the chunk that resembles the query, which is not always the one
// holding the answer: a scene's description and the name of the person in it sit
// on opposite sides of a chunk boundary, and a query about the behaviour lands
// on one, a query about the name on the other.
func runRead(dbPath string, args []string) {
	fs := flag.NewFlagSet("read", flag.ExitOnError)
	id := fs.Int64("id", 0, "chunk id to read (required; the number in a slug like FICTION-7)")
	ctx := fs.Int("context", 2, "how many chunks to show on each side")
	jsonOut := fs.Bool("json", false, "output JSON")
	fs.Parse(args)

	if *id == 0 {
		fatalf("--id required")
	}
	db, err := knowledge.Open(dbPath)
	if err != nil {
		fatalf("open db: %v", err)
	}
	defer db.Close()

	docs, err := knowledge.ReadRange(db, *id, *ctx)
	if err != nil {
		fatalf("read: %v", err)
	}
	if len(docs) == 0 {
		fatalf("no chunk with id %d", *id)
	}
	if *jsonOut {
		encodeIndented(docs)
		return
	}
	for _, d := range docs {
		mark := "  "
		if d.ID == *id {
			mark = "→ "
		}
		fmt.Printf("%s[%s] %s\n%s\n\n", mark, d.Slug(), d.Title, strings.TrimSpace(d.Content))
	}
}
