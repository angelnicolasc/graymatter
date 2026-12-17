package daemon

import (
	"context"
	"os"

	graymatter "github.com/angelnicolasc/graymatter"
	"github.com/angelnicolasc/graymatter/pkg/memory"
)

// SearchScoped can be the first operation after automatic selection
// recovers. Only Ollama can become active on an existing connection.
func (c *Client) SearchScoped(ctx context.Context, agentID string, queries []string, topK int, all bool, opts memory.RecallOptions) (memory.ScopedSearchResult, error) {
	if err := ctx.Err(); err != nil {
		return memory.ScopedSearchResult{}, err
	}
	if os.Getenv("GRAYMATTER_OLLAMA_MODEL") == "" && os.Getenv("GRAYMATTER_OLLAMA_URL") == "" {
		return c.Client.SearchScoped(ctx, agentID, queries, topK, all, opts)
	}
	cfg := graymatter.DefaultConfig()
	if err := ValidateEmbedding(cfg); err != nil {
		return memory.ScopedSearchResult{}, err
	}
	return c.Client.SearchScopedChecked(ctx, agentID, queries, topK, all, opts, scopedIdentity(cfg, c.dataDir))
}

func (b rememberBackend) UtilitySupported() bool {
	_, ok := b.AdvancedStore.(memory.UtilityStore)
	return ok
}

func (b rememberBackend) SearchScoped(ctx context.Context, agentID string, queries []string, topK int, all bool, opts memory.RecallOptions) (memory.ScopedSearchResult, error) {
	store, ok := b.AdvancedStore.(memory.UtilityStore)
	if !ok {
		return memory.ScopedSearchResult{}, memory.ErrUtilityUnsupported
	}
	if topK <= 0 {
		topK = b.mem.Config().TopK
	}
	resolved, legacyMetadata := resolveBackendRecallOptions(opts, b.DefaultConfidenceWeight())
	result, err := store.SearchScoped(ctx, agentID, queries, topK, all, resolved)
	if legacyMetadata && result.Retrieval != nil && result.Retrieval.VectorFallback == "" {
		result.Retrieval = nil
	}
	if legacyMetadata {
		for i := range result.Facts {
			if result.Facts[i].Receipt != nil {
				result.Facts[i].Receipt.Ranking = nil
			}
		}
	}
	return result, err
}

func (b rememberBackend) PutManyReturningFacts(ctx context.Context, agentID string, facts []memory.WriteFact) ([]memory.Fact, error) {
	if err := memory.ValidateWriteFacts(agentID, facts); err != nil {
		return nil, err
	}
	store, ok := b.AdvancedStore.(memory.UtilityStore)
	if !ok {
		return nil, memory.ErrUtilityUnsupported
	}
	written, err := store.PutManyReturningFacts(ctx, agentID, facts)
	if err == nil && len(written) != 0 {
		b.afterConfidenceWrite(agentID)
	}
	return written, err
}
