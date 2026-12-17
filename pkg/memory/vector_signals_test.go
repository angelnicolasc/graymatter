package memory

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/angelnicolasc/graymatter/pkg/embedding"
)

func recallFallback(t *testing.T, s *Store, ns, query string, opts RecallOptions) (RecallExplainResult, string) {
	t.Helper()
	res, err := s.RecallExplainWithOptions(context.Background(), ns, query, 8, opts)
	if err != nil {
		t.Fatalf("recall %s/%q: %v", ns, query, err)
	}
	if res.Retrieval == nil {
		return res, ""
	}
	return res, res.Retrieval.VectorFallback
}

func TestVectorFallbackPrecedence(t *testing.T) {
	order := []string{"embedding_provider_unavailable", "vector_index_unavailable", "pending_vector_index", "vector_index_changed", "vector_model_mismatch", "vector_index_incomplete", "vector_index_unembedded"}
	for i := range order {
		for j := range order {
			want := order[min(i, j)]
			if got := MoreSevereVectorFallback(order[i], order[j]); got != want {
				t.Fatalf("MoreSevere(%s, %s) = %s, want %s", order[i], order[j], got, want)
			}
		}
		if got := MoreSevereVectorFallback("", order[i]); got != order[i] {
			t.Fatalf("empty vs %s = %s", order[i], got)
		}
		if got := MoreSevereVectorFallback("some_future_token", order[i]); got != order[i] {
			t.Fatalf("unknown vs %s = %s", order[i], got)
		}
	}
	var held string
	p := recallPolicy{vectorFallback: &held}
	for _, token := range []string{"vector_index_incomplete", "pending_vector_index", "vector_index_changed", ""} {
		p.noteVectorFallback(token)
	}
	if held != "pending_vector_index" {
		t.Fatalf("policy kept %q, want the most severe", held)
	}
}

// A query whose length matches no group of a namespace that has vectors
// reports vector_index_incomplete, without an error.
func TestVectorIndexIncompleteForQueryOfAnotherLength(t *testing.T) {
	s := openNativeTestStore(t, t.TempDir(), 4, nil)
	defer s.Close()
	seedNativeFacts(t, s, "lengths", 3)
	s.embedder = lengthEmbedder{6}
	if _, token := recallFallback(t, s, "lengths", "native", RecallOptions{}); token != vectorIndexIncomplete {
		t.Fatalf("token = %q, want %q", token, vectorIndexIncomplete)
	}
	s.embedder = lengthEmbedder{4}
	if _, token := recallFallback(t, s, "lengths", "native", RecallOptions{}); token != "" {
		t.Fatalf("matching query reported %q", token)
	}
}

// A revised namespace with two groups still ranks the comparable facts,
// through the canonical path, and says the rest could not be compared.
func TestVectorIndexIncompleteInRevisedNamespaceWithTwoGroups(t *testing.T) {
	s := openNativeTestStore(t, t.TempDir(), 4, nil)
	defer s.Close()
	ctx := context.Background()
	old := seedNativeFacts(t, s, "mixed", 3)
	s.embedder = lengthEmbedder{6}
	newer := seedNativeFacts(t, s, "mixed", 2)
	replacement, err := s.ReviseFactsWithOptions(ctx, "mixed", "native fact revised", WriteOptions{}, old[0])
	if err != nil {
		t.Fatal(err)
	}
	if sizes := nativeIndex(t, s).groupSizes("mixed"); len(sizes) != 2 {
		t.Fatalf("fixture groups = %v", sizes)
	}
	res, token := recallFallback(t, s, "mixed", "native", RecallOptions{})
	if token != vectorIndexIncomplete {
		t.Fatalf("token = %q, want %q", token, vectorIndexIncomplete)
	}
	ranked := 0
	for _, r := range res.Receipts {
		if r.Ranks.VectorRank > 0 {
			ranked++
			if id := r.Provenance.FactID; id != newer[0].ID && id != newer[1].ID && id != replacement.ID {
				t.Fatalf("a vector of another length was ranked: %+v", r)
			}
		}
	}
	if ranked == 0 {
		t.Fatal("no comparable vector was ranked")
	}
}

type failingQueryBackend struct{ VectorStore }

func (failingQueryBackend) Query(context.Context, string, []float32, int) ([]VectorResult, error) {
	return nil, errors.New("index query failed")
}

// An index error the recall swallows is now reported.
func TestVectorIndexErrorSwallowedByRecallIsReported(t *testing.T) {
	s := openNativeTestStore(t, t.TempDir(), 4, nil)
	defer s.Close()
	seedNativeFacts(t, s, "broken", 3)
	s.vectors = failingQueryBackend{s.vectors}
	res, token := recallFallback(t, s, "broken", "native", RecallOptions{})
	if token != vectorIndexUnavailable || len(res.Receipts) == 0 {
		t.Fatalf("token = %q with %d receipts, want %q and keyword results", token, len(res.Receipts), vectorIndexUnavailable)
	}
}

// switchableEmbedder fails query embeddings once fail is set.
type switchableEmbedder struct {
	lengthEmbedder
	fail atomic.Bool
}

func (e *switchableEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	if e.fail.Load() {
		return nil, errors.New("provider unreachable")
	}
	return e.lengthEmbedder.Embed(ctx, text)
}

// A provider that fails on the query is named, in unrevised and revised
// namespaces. A confidence-filtered recall of an unrevised namespace still
// returns the error, and the keyword provider reports nothing.
func TestQueryEmbeddingFailureIsReportedAsProviderUnavailable(t *testing.T) {
	e := &switchableEmbedder{lengthEmbedder: lengthEmbedder{4}}
	s, err := Open(StoreConfig{DataDir: t.TempDir(), Embedder: e, DecayHalfLife: 720 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	mustConfidenceFact(t, s, "plain", "native plain fact", "verified")
	old := mustConfidenceFact(t, s, "revised", "native draft fact", "verified")
	if _, err := s.ReviseFactsWithOptions(ctx, "revised", "native final fact", confidenceOptions("verified"), old); err != nil {
		t.Fatal(err)
	}
	e.fail.Store(true)
	for _, ns := range []string{"plain", "revised"} {
		res, token := recallFallback(t, s, ns, "native", RecallOptions{})
		if token != vectorProviderUnavailable || len(res.Receipts) == 0 {
			t.Fatalf("%s: token = %q with %d receipts", ns, token, len(res.Receipts))
		}
	}
	minimum := "verified"
	if _, token := recallFallback(t, s, "revised", "native", RecallOptions{MinConfidence: &minimum}); token != vectorProviderUnavailable {
		t.Fatalf("filtered revised recall token = %q", token)
	}
	if _, err := s.RecallExplainWithOptions(ctx, "plain", "native", 8, RecallOptions{MinConfidence: &minimum}); err == nil {
		t.Fatal("filtered recall of an unrevised namespace swallowed the provider error")
	}

	s.embedder = embedding.AutoDetect(embedding.Config{Mode: embedding.ModeKeyword})
	if _, token := recallFallback(t, s, "plain", "native", RecallOptions{}); token != "" {
		t.Fatalf("keyword provider reported %q", token)
	}
}

func TestQueryProviderDeadlineWithLiveCaller(t *testing.T) {
	s := openNativeTestStore(t, t.TempDir(), 4, nil)
	defer s.Close()
	seedNativeFacts(t, s, "agent", 1)
	s.embedder = failingEmbedder{err: context.DeadlineExceeded}
	res, token := recallFallback(t, s, "agent", "native", RecallOptions{})
	if token != vectorProviderUnavailable || len(res.Receipts) == 0 {
		t.Fatalf("live caller got fallback %q with %d receipts", token, len(res.Receipts))
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancel()
	_, err := s.RecallExplainWithOptions(ctx, "agent", "native", 8, RecallOptions{})
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errQueryEmbedding) {
		t.Fatalf("expired caller got %v", err)
	}
}

type queryFailureDuringDelivery struct {
	VectorStore
	fail func()
}

func (v queryFailureDuringDelivery) Query(ctx context.Context, namespace string, emb []float32, k int) ([]VectorResult, error) {
	if namespace == SharedAgentID {
		return v.VectorStore.Query(ctx, namespace, emb, k)
	}
	v.fail()
	return nil, errors.New("index query failed during delivery")
}

func TestRecallAllPendingIndexAndProviderPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name         string
		failProvider bool
		want         string
	}{{"pending and index", false, vectorIndexUnavailable}, {"pending, index and provider", true, vectorProviderUnavailable}} {
		t.Run(tc.name, func(t *testing.T) {
			s := openNativeTestStore(t, t.TempDir(), 4, nil)
			defer s.Close()
			project := seedNativeFacts(t, s, "agent", 1)[0]
			seedNativeFacts(t, s, SharedAgentID, 1)
			e := &switchableEmbedder{lengthEmbedder: lengthEmbedder{4}}
			s.embedder = e
			// A delivery becomes pending while the project index query is outside bbolt.
			// The shared namespace then attempts its own query embedding.
			s.vectors = queryFailureDuringDelivery{s.vectors, func() {
				if err := s.db.Update(func(tx *bolt.Tx) error {
					b, err := tx.Bucket(bucketPendingVector).CreateBucketIfNotExists([]byte(project.AgentID))
					if err != nil {
						return err
					}
					return b.Put([]byte(project.ID), []byte{1})
				}); err != nil {
					t.Fatal(err)
				}
				e.fail.Store(tc.failProvider)
			}}
			res, err := s.RecallAllWithOptions(context.Background(), project.AgentID, "native", 8, RecallOptions{})
			if err != nil || s.PendingVectorCount() != 1 || res.Retrieval == nil || res.Retrieval.VectorFallback != tc.want {
				t.Fatalf("pending=%d retrieval=%+v err=%v; want %s", s.PendingVectorCount(), res.Retrieval, err, tc.want)
			}
		})
	}
}

// A read-only open after a provider switch builds the index, and both the
// recall and the health say the stored vectors cannot be compared.
func TestReadOnlyOpenAfterProviderSwitchIsIncomplete(t *testing.T) {
	dir := t.TempDir()
	s := openNativeTestStore(t, dir, 4, nil)
	seedNativeFacts(t, s, "switched", 3)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(StoreConfig{DataDir: dir, Embedder: lengthEmbedder{6}, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, token := recallFallback(t, s, "switched", "native", RecallOptions{}); token != vectorIndexIncomplete {
		t.Fatalf("token = %q", token)
	}
	h, err := s.EmbeddingHealth()
	if err != nil {
		t.Fatal(err)
	}
	if !h.VectorSearchDegraded || h.VectorIndex == nil || len(h.VectorIndex.Namespaces) != 1 || !h.VectorIndex.Namespaces[0].Incomplete {
		t.Fatalf("health = %+v %+v", h, h.VectorIndex)
	}
}

// Health reports the groups of a mixed namespace and the rows the build left
// out; a row whose identity does not match its key stays out of recall.
func TestEmbeddingHealthReportsIndexCoverage(t *testing.T) {
	dir := t.TempDir()
	s := openNativeTestStore(t, dir, 4, nil)
	seedNativeFacts(t, s, "coverage", 3)
	s.embedder = lengthEmbedder{6}
	seedNativeFacts(t, s, "coverage", 1)
	stray := newFact("coverage", "native stray fact", []float32{1, 1, 1, 1}, time.Now())
	data, err := stray.marshal()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DB().Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketFacts).Bucket([]byte("coverage")).Put([]byte("01STRAYKEY0000000000000000"), data)
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openNativeTestStore(t, dir, 4, nil)
	defer s.Close()
	h, err := s.EmbeddingHealth()
	if err != nil {
		t.Fatal(err)
	}
	if h.VectorIndex == nil || h.VectorIndex.State != "built" || len(h.VectorIndex.Namespaces) != 1 {
		t.Fatalf("health = %+v", h.VectorIndex)
	}
	ns := h.VectorIndex.Namespaces[0]
	if ns.Groups[4] != 3 || ns.Groups[6] != 1 || !ns.Incomplete || ns.IdentityMismatch != 1 || ns.Facts != 5 || !h.VectorSearchDegraded {
		t.Fatalf("namespace health = %+v", ns)
	}
	res, _ := recallFallback(t, s, "coverage", "stray", RecallOptions{})
	for _, r := range res.Receipts {
		if r.Text == stray.Text {
			t.Fatal("a row whose identity does not match its key reached recall")
		}
	}
}
