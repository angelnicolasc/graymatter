package mcp

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/angelnicolasc/graymatter"
	"github.com/angelnicolasc/graymatter/pkg/memory"
)

// degradedBatchBackend answers each query with the vector token given for it.
type degradedBatchBackend struct {
	Backend
	tokens map[string]string
}

func (b degradedBatchBackend) RecallWithOptions(_ context.Context, _ string, query string, _ int, opts memory.RecallOptions) (memory.RecallResult, error) {
	weight := 0.0
	if opts.ConfidenceWeight != nil {
		weight = *opts.ConfidenceWeight
	}
	return memory.RecallResult{
		Facts:     []string{"fact for " + query},
		Retrieval: &memory.RetrievalMetadata{ConfidenceWeight: weight, Policy: memory.ConfidencePolicy, KG: "hints_without_confidence_receipts", VectorFallback: b.tokens[query]},
	}, nil
}

func (degradedBatchBackend) RecallExplainWithOptions(context.Context, string, string, int, memory.RecallOptions) (memory.RecallExplainResult, error) {
	return memory.RecallExplainResult{}, nil
}

func (degradedBatchBackend) ReviewJournalSupported() bool { return true }

// A batch carries the most severe token of its queries, also
// without confidence options; without a degradation the default batch stays
// free of retrieval metadata.
func TestBatchCarriesMostSevereVectorFallback(t *testing.T) {
	cfg := graymatter.DefaultConfig()
	cfg.DataDir = t.TempDir()
	mem, err := graymatter.NewWithConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mem.Close() })
	direct := NewDirectBackend(mem, nil)

	for i, tc := range []struct {
		name   string
		tokens map[string]string
		args   map[string]any
		want   string
		absent bool
	}{
		{"default batch, two degradations", map[string]string{"a": "vector_index_incomplete", "b": "embedding_provider_unavailable"}, nil, "embedding_provider_unavailable", false},
		{"default batch, one degradation", map[string]string{"b": "pending_vector_index"}, nil, "pending_vector_index", false},
		{"default batch, clean", nil, nil, "", true},
		{"confidence batch, clean", nil, map[string]any{"min_confidence": "unverified"}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := New(degradedBatchBackend{Backend: direct, tokens: tc.tokens}, "test", WithFullCatalog())
			args := map[string]any{"agent_id": "batch", "queries": []string{"a", "b"}}
			for k, v := range tc.args {
				args[k] = v
			}
			resp := callToolJSONRPC(t, srv, i+1, "memory_search_batch", args)
			if resp.Result.IsError {
				t.Fatalf("tool error: %+v", resp.Result)
			}
			var wire struct {
				Retrieval *memory.RetrievalMetadata `json:"retrieval"`
			}
			if err := json.Unmarshal(resp.Result.StructuredContent, &wire); err != nil {
				t.Fatal(err)
			}
			if tc.absent {
				if wire.Retrieval != nil {
					t.Fatalf("clean default batch carried retrieval: %s", resp.Result.StructuredContent)
				}
				return
			}
			if wire.Retrieval == nil || wire.Retrieval.VectorFallback != tc.want {
				t.Fatalf("retrieval = %+v, want vector_fallback %q", wire.Retrieval, tc.want)
			}
		})
	}
}
