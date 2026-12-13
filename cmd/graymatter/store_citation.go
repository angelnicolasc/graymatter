package main

import (
	"context"

	"github.com/angelnicolasc/graymatter/pkg/memory"
	"github.com/angelnicolasc/graymatter/pkg/memory/rpc"
)

var (
	_ rpc.CitationBackend = daemonStore{}
	_ rpc.CitationBackend = (*directStore)(nil)
	_ rpc.CitationBackend = (*reconnectingStore)(nil)

	_ hookDetailedRecaller = daemonStore{}
	_ hookDetailedRecaller = (*directStore)(nil)
	_ hookDetailedRecaller = (*reconnectingStore)(nil)
)

// hookDetailedRecaller is a store whose hook recall also returns the vector
// degradation of the recall, as in memory.RetrievalMetadata.VectorFallback.
type hookDetailedRecaller interface {
	RecallForHooksDetailed(ctx context.Context, namespace, query string, topK int) ([]string, string, error)
}

func (d *directStore) SupportsCitationEvidence() bool {
	store, ok := d.store.(rpc.CitationBackend)
	return ok && store.SupportsCitationEvidence()
}

func (d *directStore) FetchCitation(ctx context.Context, namespace, factID, hash string) (memory.CitationResult, error) {
	store, ok := d.store.(rpc.CitationBackend)
	if !ok {
		return memory.CitationResult{}, memory.ErrCitationUnsupported
	}
	return store.FetchCitation(ctx, namespace, factID, hash)
}

func (d *directStore) RecallForHooks(ctx context.Context, namespace, query string, topK int) ([]string, error) {
	store, ok := d.store.(rpc.CitationBackend)
	if !ok {
		return nil, memory.ErrCitationUnsupported
	}
	if topK <= 0 {
		topK = d.mem.Config().TopK
	}
	return store.RecallForHooks(ctx, namespace, query, topK)
}

func (d *directStore) RecallForHooksDetailed(ctx context.Context, namespace, query string, topK int) ([]string, string, error) {
	store, ok := d.store.(interface {
		RecallForHooksDetailed(context.Context, string, string, int, memory.RecallOptions) ([]string, string, error)
	})
	if !ok {
		facts, err := d.RecallForHooks(ctx, namespace, query, topK)
		return facts, "", err
	}
	if topK <= 0 {
		topK = d.mem.Config().TopK
	}
	return store.RecallForHooksDetailed(ctx, namespace, query, topK, memory.RecallOptions{})
}

func (r *reconnectingStore) SupportsCitationEvidence() bool {
	store, ok := r.snapshot().(rpc.CitationBackend)
	return ok && store.SupportsCitationEvidence()
}

func (r *reconnectingStore) FetchCitation(ctx context.Context, namespace, factID, hash string) (memory.CitationResult, error) {
	if err := ctx.Err(); err != nil {
		return memory.CitationResult{}, err
	}
	var result memory.CitationResult
	err := r.do(func(current cliStore) error {
		store, ok := current.(rpc.CitationBackend)
		if !ok {
			return memory.ErrCitationUnsupported
		}
		var err error
		result, err = store.FetchCitation(ctx, namespace, factID, hash)
		return err
	})
	return result, err
}

func (r *reconnectingStore) RecallForHooks(ctx context.Context, namespace, query string, topK int) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var result []string
	err := r.do(func(current cliStore) error {
		store, ok := current.(rpc.CitationBackend)
		if !ok {
			return memory.ErrCitationUnsupported
		}
		var err error
		result, err = store.RecallForHooks(ctx, namespace, query, topK)
		return err
	})
	return result, err
}

func (r *reconnectingStore) RecallForHooksDetailed(ctx context.Context, namespace, query string, topK int) ([]string, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	var result []string
	var fallback string
	err := r.do(func(current cliStore) error {
		var err error
		if store, ok := current.(hookDetailedRecaller); ok {
			result, fallback, err = store.RecallForHooksDetailed(ctx, namespace, query, topK)
			return err
		}
		store, ok := current.(rpc.CitationBackend)
		if !ok {
			return memory.ErrCitationUnsupported
		}
		fallback = ""
		result, err = store.RecallForHooks(ctx, namespace, query, topK)
		return err
	})
	return result, fallback, err
}

// hookRecallProjectionDetailed is hookRecallProjection that also returns the
// vector degradation of the recall; empty from a store that cannot say.
func hookRecallProjectionDetailed(ctx context.Context, store cliStore, namespace, query string, topK int, shared bool) ([]string, string, error) {
	if backend, ok := store.(hookDetailedRecaller); ok {
		if shared {
			namespace = memory.SharedAgentID
		}
		return backend.RecallForHooksDetailed(ctx, namespace, query, topK)
	}
	facts, err := hookRecallProjection(ctx, store, namespace, query, topK, shared)
	return facts, "", err
}

func hookRecallProjection(ctx context.Context, store cliStore, namespace, query string, topK int, shared bool) ([]string, error) {
	if backend, ok := store.(interface {
		RecallForHooks(context.Context, string, string, int) ([]string, error)
	}); ok {
		if shared {
			namespace = memory.SharedAgentID
		}
		return backend.RecallForHooks(ctx, namespace, query, topK)
	}
	// Compatibility with third-party adapters lacking the optional projection.
	// An adapter that implements it must surface its errors, never fall back.
	if shared {
		return store.RecallShared(ctx, query, topK)
	}
	return store.Recall(ctx, namespace, query, topK)
}
