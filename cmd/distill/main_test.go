package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ruslano69/distill-docs/internal/embed"
	"github.com/ruslano69/distill-docs/internal/knowledge"
)

// fakeEmbedServer serves the Ollama /api/embed wire format, returning one
// fixed-dim vector per input so tests don't need a real model.
func fakeEmbedServer(t *testing.T, dim int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		embs := make([][]float32, len(req.Input))
		for i := range req.Input {
			v := make([]float32, dim)
			for d := range v {
				v[d] = float32(i + 1)
			}
			embs[i] = v
		}
		json.NewEncoder(w).Encode(map[string]any{"embeddings": embs})
	}))
}

func TestEmbedChunks_BatchEmbedsEach(t *testing.T) {
	ts := fakeEmbedServer(t, 4)
	defer ts.Close()

	ec := embed.New(ts.URL, "test-model")
	chunks := []knowledge.Chunk{{Content: "a"}, {Content: "b"}, {Content: "c"}}
	vecs := embedChunks(ec, chunks, nil)
	if len(vecs) != 3 {
		t.Fatalf("want 3 vectors, got %d", len(vecs))
	}
	for i, v := range vecs {
		if len(v) != 4 {
			t.Errorf("vec[%d] dim = %d, want 4", i, len(v))
		}
	}
}

func TestEmbedChunks_DisabledClientReturnsNil(t *testing.T) {
	// No model configured → embedding disabled → nil (store BYO/FTS only).
	ec := embed.New("", "")
	if v := embedChunks(ec, []knowledge.Chunk{{Content: "x"}}, nil); v != nil {
		t.Errorf("disabled client should embed nothing, got %v", v)
	}
}

func TestEmbedChunks_FailureDegradesPerBatch(t *testing.T) {
	// Dead endpoint: each failed batch degrades its own chunks to nil vectors
	// (stored without a vector, FTS still works) — not a panic, not all-or-
	// nothing. The result slice is chunk-aligned with nil entries.
	ec := embed.New("http://127.0.0.1:1/dead", "test-model")
	vecs := embedChunks(ec, []knowledge.Chunk{{Content: "x"}, {Content: "y"}}, nil)
	if len(vecs) != 2 {
		t.Fatalf("want a chunk-aligned slice of len 2, got %d", len(vecs))
	}
	for i, v := range vecs {
		if v != nil {
			t.Errorf("vec[%d] should be nil after batch failure, got %v", i, v)
		}
	}
}

func TestEmbedChunks_BatchingCoversAll(t *testing.T) {
	// More chunks than one batch: every chunk still gets a vector.
	ts := fakeEmbedServer(t, 3)
	defer ts.Close()
	ec := embed.New(ts.URL, "test-model")
	chunks := make([]knowledge.Chunk, embedBatchSize+50)
	for i := range chunks {
		chunks[i] = knowledge.Chunk{Content: "c"}
	}
	vecs := embedChunks(ec, chunks, nil)
	if len(vecs) != len(chunks) {
		t.Fatalf("len = %d, want %d", len(vecs), len(chunks))
	}
	for i, v := range vecs {
		if len(v) != 3 {
			t.Fatalf("vec[%d] dim = %d, want 3 (batching dropped a chunk?)", i, len(v))
		}
	}
}

func TestEmbedOne(t *testing.T) {
	ts := fakeEmbedServer(t, 8)
	defer ts.Close()

	ec := embed.New(ts.URL, "test-model")
	if v := embedOne(ec, "hello"); len(v) != 8 {
		t.Fatalf("want dim 8, got %d", len(v))
	}

	// Disabled and failing clients both degrade to nil.
	if v := embedOne(embed.New("", ""), "hello"); v != nil {
		t.Errorf("disabled client should return nil, got %v", v)
	}
	if v := embedOne(embed.New("http://127.0.0.1:1/dead", "m"), "hello"); v != nil {
		t.Errorf("failed embed should return nil, got %v", v)
	}
}

func TestChunkVec_NilSafe(t *testing.T) {
	if v := chunkVec(nil, 0); v != nil {
		t.Errorf("nil batch → nil, got %v", v)
	}
	vecs := [][]float32{{1, 2}, {3, 4}}
	if v := chunkVec(vecs, 1); len(v) != 2 || v[0] != 3 {
		t.Errorf("chunkVec(vecs,1) = %v, want [3 4]", v)
	}
	if v := chunkVec(vecs, 5); v != nil {
		t.Errorf("out-of-range index → nil, got %v", v)
	}
}

// TestEmbedChunks_ProgressReportsEveryBatch pins the status-line contract: the
// callback fires once per batch, never goes backwards, and its last call
// reports the full total — the condition embedProgress relies on to close the
// redrawn line with a newline.
func TestEmbedChunks_ProgressReportsEveryBatch(t *testing.T) {
	ts := fakeEmbedServer(t, 3)
	defer ts.Close()
	ec := embed.New(ts.URL, "test-model")

	chunks := make([]knowledge.Chunk, embedBatchSize*2+7)
	for i := range chunks {
		chunks[i] = knowledge.Chunk{Content: "c"}
	}
	var calls []int
	embedChunks(ec, chunks, func(done, total int) {
		if total != len(chunks) {
			t.Errorf("total = %d, want %d", total, len(chunks))
		}
		calls = append(calls, done)
	})
	if len(calls) != 3 {
		t.Fatalf("want one call per batch (3), got %v", calls)
	}
	for i := 1; i < len(calls); i++ {
		if calls[i] <= calls[i-1] {
			t.Errorf("progress went backwards: %v", calls)
		}
	}
	if calls[len(calls)-1] != len(chunks) {
		t.Errorf("final call = %d, want the total %d", calls[len(calls)-1], len(chunks))
	}
}

// TestEmbedChunks_ProgressAdvancesOnFailure proves a degraded batch still moves
// the counter: a stalled number is how a user reads "hung", and the whole point
// of the indicator is to distinguish slow from stuck.
func TestEmbedChunks_ProgressAdvancesOnFailure(t *testing.T) {
	ec := embed.New("http://127.0.0.1:1/dead", "test-model")
	chunks := make([]knowledge.Chunk, embedBatchSize+1)
	for i := range chunks {
		chunks[i] = knowledge.Chunk{Content: "c"}
	}
	var last int
	embedChunks(ec, chunks, func(done, total int) { last = done })
	if last != len(chunks) {
		t.Errorf("progress reached %d, want %d even though every batch failed", last, len(chunks))
	}
}

// TestEmbedProgress_SilentUnderJSON pins that machine-readable output gets no
// status line at all — the printer is nil, so nothing can leak into a piped
// stream.
func TestEmbedProgress_SilentUnderJSON(t *testing.T) {
	if p := embedProgress(true); p != nil {
		t.Error("--json must disable the progress line entirely")
	}
	if p := embedProgress(false); p == nil {
		t.Error("human output should get a progress printer")
	}
}
