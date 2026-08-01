# distill-docs

**Distill primary information into knowledge.**

What you ingest is *primary information* — raw, append-only, allowed to go stale
and contradict itself. **Knowledge** is what a correctly filtered, grouped, and
connected index yields over it. distill-docs is the pipeline that does the
distilling: collect once, index many ways, serve versioned truth to agents and
teams.

Extracted from the [funcfinder](https://github.com/ruslano69/funcfinder)
monorepo (≤ v1.10.1) into its own product; it still depends on funcfinder's
public `analyze` API for code-ingest.

## Binaries

| Binary | Role |
|--------|------|
| `distill` | Knowledge-base CLI: FTS5 + vector hybrid search, file/PDF/web ingest, auto-embedding via Ollama |
| `distill-server` | Versioned truth server: immutable releases + channels, provenance, MCP + TCP/HTTP read-servers, funcfinder code-ingest |
| `distilld` | Background digester daemon — LLM-built typed knowledge graph (also `distill digest` one-shot) |

## Build

```bash
./build.sh          # or .\build.ps1 on Windows
```

## Quick start

```bash
# local knowledge base
./distill --db .knowledge/docs.sqlite init
./distill add --file README.md --embed-model qwen3-embedding:0.6b
./distill suggest --prefix ingest        # which terms the corpus actually has
./distill search --query "how do I ingest a site" --embed-model qwen3-embedding:0.6b

# versioned truth server
./distill-server --root .distill ingest --title "Auth" --content "OAuth2 device flow" --type spec
./distill-server --root .distill publish --name 2026.07 --channel stable
./distill-server --root .distill mcp        # MCP over stdio (agent interface)
./distill-server --root .distill serve-http # HTTP/JSON read-server
```

## Architecture (roadmap)

Three layers over one corpus:

- **L0 — primary information**: raw docs + JSON derivatives. Immutable, append-only.
- **L1 — deterministic index** (synchronous, no LLM): vectors, time, tags, hashes,
  cosine-kNN edges. Pure math.
- **L2 — knowledge graph** (async, LLM `distilld` / `distill digest`): typed
  weighted edges — *supersedes / contradicts / elaborates / depends_on /
  duplicates / same_topic* — with confidence, rationale, and model provenance.
  Proposed by the LLM, confirmed by policy/human. `distill graph <SLUG>` reads it.

Query-time ranking (recency, priority, role/topic) sits on top. See
[`docs/DISTILL.md`](docs/DISTILL.md#knowledge-graph-l2-digester) for the digester
and [`docs/distill-server/`](docs/distill-server/) for the truth-server spec.

## Grounding starts with the vocabulary

Before spending a query, ask the index which terms it actually holds. `suggest`
reads the FTS5 dictionary directly (`fts5vocab`), so it costs nothing and never
touches ranking:

```bash
./distill suggest --prefix sort --json
./distill-server --root .distill suggest --prefix sort --limit 15
curl 'localhost:8080/suggest?prefix=sort&limit=15'   # serve-http
```

Each term comes back with its document frequency and **IDF** — the signal for
whether it is a sharp key or one so common it floods the results (below ~1.4 a
term matches over a quarter of the corpus; the CLI marks these `← weak key`).
This is what turns "guess a keyword and hope" into "look up what is really
there", and it is decisive on inflected languages, where `сорт` reveals
`сортировки`/`сортируемого` that a guessed query would miss entirely.
`--relative-to <type>` scores IDF within one partition of a mixed corpus, and
pure-digit tokens are filtered from suggestions unless you pass `--numbers`.

Available on every read surface: both CLIs, `GET /suggest`, and the MCP tool
`suggest_terms`.

## License

MIT — see [LICENSE](LICENSE).
