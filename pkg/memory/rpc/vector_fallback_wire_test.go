package rpc

import (
	"context"
	"testing"

	"github.com/angelnicolasc/graymatter/pkg/memory"
)

// degradedRecallStore reports a vector degradation on every option-aware
// recall, as a store with an incomplete index does.
type degradedRecallStore struct{ *memory.Store }

const degradedToken = "vector_index_incomplete"

func (d degradedRecallStore) RecallWithOptions(ctx context.Context, agentID, query string, topK int, opts memory.RecallOptions) (memory.RecallResult, error) {
	result, err := d.Store.RecallWithOptions(ctx, agentID, query, topK, opts)
	result.Retrieval = &memory.RetrievalMetadata{VectorFallback: degradedToken}
	return result, err
}

func (d degradedRecallStore) RecallAllWithOptions(ctx context.Context, agentID, query string, topK int, opts memory.RecallOptions) (memory.RecallResult, error) {
	result, err := d.Store.RecallAllWithOptions(ctx, agentID, query, topK, opts)
	result.Retrieval = &memory.RetrievalMetadata{VectorFallback: degradedToken}
	return result, err
}

func (d degradedRecallStore) RecallForHooksDetailed(ctx context.Context, namespace, query string, topK int, opts memory.RecallOptions) ([]string, string, error) {
	facts, _, err := d.Store.RecallForHooksDetailed(ctx, namespace, query, topK, opts)
	return facts, degradedToken, err
}

// Every plain recall RPC carries the token of the recall it ran, so a
// client of this version can say it without changing the facts.
func TestRecallResponsesCarryVectorFallback(t *testing.T) {
	_, base := startServer(t, "")
	store := base.backend.(*memory.Store)
	if err := store.Put(context.Background(), "agent", "wire fact about the gateway"); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(degradedRecallStore{store}, nil)

	var recall RecallResponse
	if err := srv.Recall(&RecallRequest{AgentID: "agent", Query: "gateway", TopK: 4}, &recall); err != nil || recall.VectorFallback != degradedToken || len(recall.Facts) == 0 {
		t.Fatalf("Recall: %+v %v", recall, err)
	}
	var detailed RecallDetailedResponse
	if err := srv.RecallDetailed(&RecallDetailedRequest{AgentID: "agent", Query: "gateway", TopK: 4}, &detailed); err != nil || detailed.VectorFallback != degradedToken || len(detailed.Facts) == 0 {
		t.Fatalf("RecallDetailed: %+v %v", detailed, err)
	}
	var shared RecallSharedResponse
	if err := srv.RecallShared(&RecallSharedRequest{Query: "gateway", TopK: 4}, &shared); err != nil || shared.VectorFallback != degradedToken {
		t.Fatalf("RecallShared: %+v %v", shared, err)
	}
	var all RecallAllResponse
	if err := srv.RecallAll(&RecallAllRequest{AgentID: "agent", Query: "gateway", TopK: 4}, &all); err != nil || all.VectorFallback != degradedToken || len(all.Facts) == 0 {
		t.Fatalf("RecallAll: %+v %v", all, err)
	}
	var hooks RecallForHooksResponse
	if err := srv.RecallForHooks(&RecallForHooksRequest{AgentID: "agent", Query: "gateway", TopK: 4}, &hooks); err != nil || hooks.VectorFallback != degradedToken || len(hooks.Facts) == 0 {
		t.Fatalf("RecallForHooks: %+v %v", hooks, err)
	}

	var clean RecallDetailedResponse
	if err := base.RecallDetailed(&RecallDetailedRequest{AgentID: "agent", Query: "gateway", TopK: 4}, &clean); err != nil || clean.VectorFallback != "" {
		t.Fatalf("clean store reported a degradation: %+v %v", clean, err)
	}
}
