package main

import (
	"context"

	"github.com/angelnicolasc/graymatter/pkg/memory"
)

// Both batch write paths can schedule graph maintenance. Shared writes
// through PutShared use a separate path that does not schedule it.
func (d daemonStore) PutManyReturningFacts(ctx context.Context, agentID string, inputs []memory.WriteFact) ([]memory.Fact, error) {
	d.extraction(ctx)
	return d.Client.PutManyReturningFacts(ctx, agentID, inputs)
}

func (d daemonStore) PutManyReturningReceipts(ctx context.Context, namespace string, inputs []memory.WriteFact) ([]memory.WriteReceipt, error) {
	d.extraction(ctx)
	return d.Client.PutManyReturningReceipts(ctx, namespace, inputs)
}

// Ordinary recall can extract entities to find graph neighbors. Scoped
// search, read-only previews, and confidence-filtered text recall omit
// graph hints. Explained recall has its own per-fact extraction path.
func (d daemonStore) RecallDefault(ctx context.Context, agentID, query string) ([]string, error) {
	d.extraction(ctx)
	return d.Client.RecallDefault(ctx, agentID, query)
}

func (d daemonStore) Recall(ctx context.Context, agentID, query string, topK int) ([]string, error) {
	d.extraction(ctx)
	return d.Client.Recall(ctx, agentID, query, topK)
}

func (d daemonStore) RecallShared(ctx context.Context, query string, topK int) ([]string, error) {
	d.extraction(ctx)
	return d.Client.RecallShared(ctx, query, topK)
}

func (d daemonStore) RecallSharedVectorFallback(ctx context.Context, query string, topK int) ([]string, string, error) {
	d.extraction(ctx)
	return d.Client.RecallSharedVectorFallback(ctx, query, topK)
}

func (d daemonStore) RecallDetailed(ctx context.Context, agentID, query string, topK int) ([]string, string, error) {
	d.extraction(ctx)
	return d.Client.RecallDetailed(ctx, agentID, query, topK)
}

func (d daemonStore) RecallDetailedVectorFallback(ctx context.Context, agentID, query string, topK int) ([]string, string, string, error) {
	d.extraction(ctx)
	return d.Client.RecallDetailedVectorFallback(ctx, agentID, query, topK)
}

func (d daemonStore) RecallAll(ctx context.Context, agentID, query string, topK int) ([]string, error) {
	d.extraction(ctx)
	return d.Client.RecallAll(ctx, agentID, query, topK)
}

func (d daemonStore) RecallAllVectorFallback(ctx context.Context, agentID, query string, topK int) ([]string, string, error) {
	d.extraction(ctx)
	return d.Client.RecallAllVectorFallback(ctx, agentID, query, topK)
}

func (d daemonStore) RecallWithOptions(ctx context.Context, agentID, query string, topK int, opts memory.RecallOptions) (memory.RecallResult, error) {
	if opts.MinConfidence == nil {
		d.extraction(ctx)
	}
	return d.Client.RecallWithOptions(ctx, agentID, query, topK, opts)
}

func (d daemonStore) RecallAllWithOptions(ctx context.Context, agentID, query string, topK int, opts memory.RecallOptions) (memory.RecallResult, error) {
	if opts.MinConfidence == nil {
		d.extraction(ctx)
	}
	return d.Client.RecallAllWithOptions(ctx, agentID, query, topK, opts)
}

func (d daemonStore) BatchRecallScoped(ctx context.Context, agentID string, queries []string, topK int, all bool, opts *memory.RecallOptions) ([]memory.BatchResult, error) {
	if len(queries) > 0 && (opts == nil || opts.MinConfidence == nil) {
		d.extraction(ctx)
	}
	return d.Client.BatchRecallScoped(ctx, agentID, queries, topK, all, opts)
}

func (d daemonStore) RecallForHooks(ctx context.Context, namespace, query string, topK int) ([]string, error) {
	d.extraction(ctx)
	return d.Client.RecallForHooks(ctx, namespace, query, topK)
}

func (d daemonStore) RecallForHooksDetailed(ctx context.Context, namespace, query string, topK int) ([]string, string, error) {
	d.extraction(ctx)
	return d.Client.RecallForHooksDetailed(ctx, namespace, query, topK)
}
