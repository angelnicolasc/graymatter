package main

import (
	"context"
	"fmt"
	"io"

	"github.com/angelnicolasc/graymatter/pkg/memory"
	"github.com/angelnicolasc/graymatter/pkg/memory/rpc"
	"github.com/spf13/cobra"
)

func cliWriteOptions(cmd *cobra.Command, confidence string) (memory.WriteOptions, error) {
	var opts memory.WriteOptions
	if cmd.Flags().Changed("confidence") {
		opts.Confidence = &confidence
	}
	return opts, opts.Validate()
}

func cliRecallOptions(cmd *cobra.Command, minimum string, weight float64) (memory.RecallOptions, error) {
	var opts memory.RecallOptions
	if cmd.Flags().Changed("min-confidence") {
		opts.MinConfidence = &minimum
	}
	if cmd.Flags().Changed("confidence-weight") {
		opts.ConfidenceWeight = &weight
	}
	return opts, opts.Validate()
}

type recallSettings struct {
	options memory.RecallOptions
	shared  bool
	all     bool
	legacy  bool
}

func cliBatchRecallOptions(store cliStore, opts memory.RecallOptions) (memory.RecallOptions, bool, error) {
	weight := memory.DefaultConfidenceWeight
	if provider, ok := store.(rpc.DefaultConfidenceProvider); ok {
		if err := store.Ready(); err != nil {
			return opts, false, err
		}
		weight = provider.DefaultConfidenceWeight()
	}
	if opts.ConfidenceWeight != nil {
		weight = *opts.ConfidenceWeight
	}
	useOptions := opts.Requested() || weight != 0
	if useOptions && opts.ConfidenceWeight == nil {
		opts.ConfidenceWeight = &weight
	}
	return opts, useOptions, opts.Validate()
}

func useCLIConfidenceRecall(store cliStore, opts memory.RecallOptions) bool {
	_, supported := store.(rpc.ConfidenceRecaller)
	// Current wrappers negotiate and resolve the effective default on the
	// actual connection, including after a daemon restart. Legacy backends
	// retain their old calls when no new policy was requested.
	return supported || opts.Requested() || memory.DefaultConfidenceWeight != 0
}

// vectorFallbackRecaller is a store whose plain recalls also return the
// vector degradation of the recall, as in RetrievalMetadata.VectorFallback.
type vectorFallbackRecaller interface {
	RecallDetailedVectorFallback(ctx context.Context, agentID, query string, topK int) ([]string, string, string, error)
	RecallSharedVectorFallback(ctx context.Context, query string, topK int) ([]string, string, error)
	RecallAllVectorFallback(ctx context.Context, agentID, query string, topK int) ([]string, string, error)
}

var (
	_ vectorFallbackRecaller = daemonStore{}
	_ vectorFallbackRecaller = (*directStore)(nil)
	_ vectorFallbackRecaller = (*reconnectingStore)(nil)
)

// cliRecall also returns the most severe vector degradation of the recall,
// which the caller writes to stderr. A recall without options keeps its
// stdout, so the token travels apart from result.Retrieval there.
func cliRecall(ctx context.Context, store cliStore, agentID, query string, topK int, settings recallSettings) (memory.RecallResult, string, error) {
	opts := settings.options
	if !settings.legacy && useCLIConfidenceRecall(store, opts) {
		backend, ok := store.(rpc.ConfidenceRecaller)
		if !ok {
			return memory.RecallResult{}, "", memory.ErrConfidenceUnsupported
		}
		var result memory.RecallResult
		var err error
		if settings.all {
			result, err = backend.RecallAllWithOptions(ctx, agentID, query, topK, opts)
		} else {
			if settings.shared {
				agentID = memory.SharedAgentID
			}
			result, err = backend.RecallWithOptions(ctx, agentID, query, topK, opts)
		}
		return result, retrievalVectorFallback(result.Retrieval), err
	}
	var result memory.RecallResult
	var fallback string
	var err error
	detailed, ok := store.(vectorFallbackRecaller)
	switch {
	case settings.all && ok:
		result.Facts, fallback, err = detailed.RecallAllVectorFallback(ctx, agentID, query, topK)
	case settings.all:
		result.Facts, err = store.RecallAll(ctx, agentID, query, topK)
	case settings.shared && ok:
		result.Facts, fallback, err = detailed.RecallSharedVectorFallback(ctx, query, topK)
	case settings.shared:
		result.Facts, err = store.RecallShared(ctx, query, topK)
	case ok:
		result.Facts, result.Feedback, fallback, err = detailed.RecallDetailedVectorFallback(ctx, agentID, query, topK)
	default:
		result.Facts, result.Feedback, err = store.RecallDetailed(ctx, agentID, query, topK)
	}
	return result, fallback, err
}

func retrievalVectorFallback(m *memory.RetrievalMetadata) string {
	if m == nil {
		return ""
	}
	return m.VectorFallback
}

// recallVectorWarning is the stderr line of a recall whose vector search
// degraded; %s is the vector_fallback token.
const recallVectorWarning = "graymatter: semantic search was degraded (%s), so these results may be incomplete. Run `graymatter doctor --embeddings` for the cause."

// Missing embeddings are visible in structured retrieval metadata and
// diagnostics. They do not require a warning on every interactive recall.
func warnAboutVectorFallback(fallback string) bool {
	return fallback != "" && fallback != "vector_index_unembedded"
}

func warnRecallVectorFallback(w io.Writer, fallback string) {
	if warnAboutVectorFallback(fallback) {
		fmt.Fprintf(w, recallVectorWarning+"\n", fallback)
	}
}

func printRecallPolicy(metadata *memory.RetrievalMetadata) {
	if metadata == nil {
		return
	}
	visible := *metadata
	if !warnAboutVectorFallback(visible.VectorFallback) {
		visible.VectorFallback = ""
	}
	fmt.Println(visible.Text())
}
