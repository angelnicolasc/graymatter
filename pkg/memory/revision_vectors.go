package memory

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"

	bolt "go.etcd.io/bbolt"
)

const (
	vectorProviderUnavailable = "embedding_provider_unavailable"
	vectorIndexUnavailable    = "vector_index_unavailable"
	vectorIndexPending        = "pending_vector_index"
	vectorIndexChanged        = "vector_index_changed"
	vectorModelMismatch       = "vector_model_mismatch"
	vectorIndexIncomplete     = "vector_index_incomplete"
	vectorIndexUnembedded     = "vector_index_unembedded"
)

// vectorFallbackPrecedence orders the vector degradations from the most
// severe to the least. RetrievalMetadata.VectorFallback carries the most
// severe one a recall met.
var vectorFallbackPrecedence = []string{
	vectorProviderUnavailable,
	vectorIndexUnavailable,
	vectorIndexPending,
	vectorIndexChanged,
	vectorModelMismatch,
	vectorIndexIncomplete,
	vectorIndexUnembedded,
}

// MoreSevereVectorFallback returns the more severe of two vector_fallback
// tokens, for callers that merge the results of several recalls (a batch,
// or an agent namespace together with the shared one). An empty token means
// no degradation. A token this version does not know ranks below the known
// ones; between two of equal rank the first is kept.
func MoreSevereVectorFallback(a, b string) string {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	if vectorFallbackRank(b) < vectorFallbackRank(a) {
		return b
	}
	return a
}

func vectorFallbackRank(token string) int {
	for i, known := range vectorFallbackPrecedence {
		if token == known {
			return i
		}
	}
	return len(vectorFallbackPrecedence)
}

// errQueryEmbedding marks a failure of the embedding provider on the query,
// as opposed to a failure of the vector index.
var errQueryEmbedding = errors.New("query embedding failed")

func queryEmbeddingError(ctx context.Context, err error) error {
	if err == nil || errors.Is(err, errConfidenceQueryChanged) {
		return err
	}
	if callerErr := ctx.Err(); callerErr != nil {
		return callerErr
	}
	return fmt.Errorf("%w: %w", errQueryEmbedding, err)
}

// vectorCoverage is implemented by the native index: it reports whether the
// namespace holds vectors of a length other than the query's, which a query
// cannot compare against.
type vectorCoverage interface {
	otherLengths(collection string, length int) bool
}

func (s *Store) vectorIndexIncomplete(namespace string, queryLength int) bool {
	c, ok := s.vectors.(vectorCoverage)
	return ok && c.otherLengths(namespace, queryLength)
}

// The queue's namespace sequence records each canonical revision, including
// those without an embedding. It survives a complete enqueue/drain cycle
// while a query is outside bbolt calling the embedding or vector provider.
type recallVectorState struct {
	revision   uint64
	pending    bool
	converting bool
}

func (s *Store) noteRevisionVectorTx(tx *bolt.Tx, agentID string) error {
	root := tx.Bucket(bucketPendingVector)
	if root == nil {
		return errors.New("pending vector bucket missing")
	}
	b, err := root.CreateBucketIfNotExists([]byte(agentID))
	if err != nil {
		return err
	}
	_, err = b.NextSequence()
	return err
}

const conversionIntent byte = 2

func isConversionIntent(raw []byte) bool { return len(raw) == 1 && raw[0] == conversionIntent }

func recallVectorStateTx(tx *bolt.Tx, agentID string) recallVectorState {
	root := tx.Bucket(bucketPendingVector)
	if root == nil {
		return recallVectorState{}
	}
	b := root.Bucket([]byte(agentID))
	if b == nil {
		return recallVectorState{}
	}
	first, _ := b.Cursor().First()
	state := recallVectorState{revision: b.Sequence(), pending: first != nil}
	if state.pending && readProviderRecord(tx).converting {
		state.converting = true
		cursor := b.Cursor()
		for key, value := cursor.First(); key != nil; key, value = cursor.Next() {
			if !isConversionIntent(value) {
				state.converting = false
				break
			}
		}
	}
	return state
}

func (s *Store) snapshotVectorFallback(snapshot recallVectorState) string {
	if s.providerUnavailable() {
		return vectorProviderUnavailable
	}
	if _, unavailable := s.vectors.(unavailableVectorStore); unavailable {
		return vectorIndexUnavailable
	}
	if snapshot.pending && !(snapshot.converting && s.nativeVectors && s.route.strict) {
		return vectorIndexPending
	}
	return ""
}

// External results must describe the canonical population that was selected
// before the query. No bbolt transaction spans the provider round trip.
func (s *Store) searchSnapshotVectors(ctx context.Context, agentID, query string, n int, eligible map[string]int, policy recallPolicy, snapshot recallVectorState, hasTombstones bool) ([]VectorResult, string, error) {
	if fallback := s.snapshotVectorFallback(snapshot); fallback != "" {
		return nil, fallback, nil
	}
	if s.embedder == nil || n <= 0 {
		return nil, "", nil
	}
	restrict := snapshot.revision != 0 || hasTombstones
	results, incomplete, queryErr := s.vectorSearchWithPolicy(ctx, agentID, query, n, eligible, policy, restrict)
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	var current recallVectorState
	if err := s.db.View(func(tx *bolt.Tx) error {
		current = recallVectorStateTx(tx, agentID)
		return nil
	}); err != nil {
		return nil, "", err
	}
	fallback := ""
	if current.revision != snapshot.revision {
		fallback = MoreSevereVectorFallback(fallback, vectorIndexChanged)
	}
	if current.pending && (current.revision != snapshot.revision || !(current.converting && s.nativeVectors && s.route.strict)) {
		fallback = MoreSevereVectorFallback(fallback, vectorIndexPending)
	}
	if queryErr != nil && !errors.Is(queryErr, errConfidenceQueryChanged) {
		switch {
		case !restrict && policy.filtered():
			// A filtered, unrevised recall propagates the query error even if
			// vector delivery became pending during the external call.
			return nil, "", queryErr
		case errors.Is(queryErr, errQueryEmbedding):
			fallback = MoreSevereVectorFallback(fallback, vectorProviderUnavailable)
		default:
			fallback = MoreSevereVectorFallback(fallback, vectorIndexUnavailable)
		}
	}
	if fallback != "" {
		return nil, fallback, nil
	}
	if queryErr == nil && current.pending {
		// During a conversion the native index contains only confirmed
		// destination vectors. Preserve their contribution and flag the gap.
		return results, vectorIndexPending, nil
	}
	if queryErr == nil && incomplete {
		// The vectors that can be compared still rank; the signal says some
		// facts of the namespace could not be.
		return results, vectorIndexIncomplete, nil
	}
	return results, "", queryErr
}

// Legacy VectorStore implementations cannot prove that stale documents
// did not crowd out live IDs. For revised namespaces, use the stored
// embeddings instead when the backend cannot restrict or exhaust its query.
func (s *Store) searchCanonicalVectors(ctx context.Context, agentID string, query []float32, n int, eligible map[string]int) ([]VectorResult, error) {
	queryNorm := 0.0
	for _, x := range query {
		queryNorm += float64(x) * float64(x)
	}
	if queryNorm == 0 || math.IsNaN(queryNorm) || math.IsInf(queryNorm, 0) {
		return nil, nil
	}

	var results []VectorResult
	err := s.db.View(func(tx *bolt.Tx) error {
		for id := range eligible {
			if err := ctx.Err(); err != nil {
				return err
			}
			fact, err := factInTx(tx, agentID, id)
			if errors.Is(err, ErrFactChanged) {
				continue
			}
			if err != nil {
				return err
			}
			if fact.IsSuperseded() || fact.IsAlias() || len(fact.Embedding) != len(query) ||
				!s.route.accepts(tx, []byte(agentID), []byte(id), encodeVector(fact.Embedding)) {
				continue
			}
			dot, norm := 0.0, 0.0
			for i, x := range fact.Embedding {
				dot += float64(x) * float64(query[i])
				norm += float64(x) * float64(x)
			}
			if norm > 0 {
				results = append(results, VectorResult{ID: id, Similarity: float32(dot / math.Sqrt(norm*queryNorm))})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(results, func(i, j int) bool {
		if results[i].Similarity != results[j].Similarity {
			return results[i].Similarity > results[j].Similarity
		}
		return results[i].ID < results[j].ID
	})
	return results[:min(len(results), n)], ctx.Err()
}
