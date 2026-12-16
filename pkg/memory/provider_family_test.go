package memory

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/angelnicolasc/graymatter/pkg/embedding"
	bolt "go.etcd.io/bbolt"
)

type familyFixture struct {
	cfg        embedding.Config
	online     atomic.Bool
	probes     atomic.Int32
	localCalls atomic.Int32
	cloudCalls atomic.Int32
	failAt     atomic.Int32
}

func newFamilyFixture(t *testing.T) *familyFixture {
	t.Helper()
	f := new(familyFixture)
	f.online.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			f.probes.Add(1)
			if !f.online.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
			return
		}
		vector := make([]float32, 1024)
		if r.URL.Path == "/api/embeddings" {
			f.localCalls.Add(1)
			vector[0] = 1
			_ = json.NewEncoder(w).Encode(map[string]any{"embedding": vector})
			return
		}
		n := f.cloudCalls.Add(1)
		if f.failAt.Load() == n {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		vector[1] = 1
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"embedding": vector}}})
	}))
	t.Cleanup(srv.Close)
	f.cfg = embedding.Config{
		OllamaURL: srv.URL, OllamaModel: "sample-large",
		VoyageAPIKey: "sample", VoyageBaseURL: srv.URL,
		OpenAIAPIKey: "sample", OpenAIBaseURL: srv.URL,
	}
	return f
}

func (f *familyFixture) config(dir string, mode embedding.Mode) StoreConfig {
	cfg := f.cfg
	cfg.Mode = mode
	return StoreConfig{DataDir: dir, Embedder: embedding.AutoDetect(cfg)}
}

func openFamilyStore(t *testing.T, cfg StoreConfig) *Store {
	t.Helper()
	s, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func familyRecord(t *testing.T, s *Store) providerRecord {
	t.Helper()
	var r providerRecord
	if err := s.db.View(func(tx *bolt.Tx) error {
		r = readProviderRecord(tx)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return r
}

func seedFamilyFacts(t *testing.T, s *Store) []Fact {
	t.Helper()
	facts, err := s.PutManyReturningFacts(context.Background(), "sample", []WriteFact{
		{Text: "Coastal shipping routes."}, {Text: "Ground shipping routes."}, {Text: "Air shipping routes."},
	})
	if err != nil || len(facts) != 3 {
		t.Fatal("could not create sample facts")
	}
	return facts
}

func TestAutomaticProtectsExistingFamilyAndRecovers(t *testing.T) {
	f, dir := newFamilyFixture(t), t.TempDir()
	s := openFamilyStore(t, f.config(dir, embedding.ModeAuto))
	seedFamilyFacts(t, s)
	want := familyRecord(t, s)
	if want.family != "ollama" || want.dims != 768 {
		t.Fatal("the declared dimension changed after a larger embedding")
	}
	_ = s.Close()
	f.online.Store(false)
	for _, ro := range []bool{true, false} {
		cfg := f.config(dir, embedding.ModeAuto)
		cfg.ReadOnly = ro
		s = openFamilyStore(t, cfg)
		auto := cfg.Embedder.(*embedding.Automatic)
		if !auto.NeedsRetry() || familyRecord(t, s) != want {
			t.Fatal("unavailable provider changed store identity")
		}
		if _, fallback := recallFallback(t, s, "sample", "shipping", RecallOptions{}); fallback != vectorProviderUnavailable {
			t.Fatal("missing provider warning")
		}
		if !ro {
			if err := s.Put(context.Background(), "sample", "Rail shipping routes."); err != nil {
				t.Fatal(err)
			}
			h, err := s.EmbeddingHealth()
			if err != nil || h.DegradedFacts != 1 {
				t.Fatal("a failed write was counted as intentional keyword search")
			}
		}
		f.online.Store(true)
		if err := s.retryAutomatic(context.Background(), auto); err != nil || auto.Family() != "ollama" {
			t.Fatal("the bound provider did not recover")
		}
		_, fallback := recallFallback(t, s, "sample", "shipping", RecallOptions{})
		if ro && fallback != "" || !ro && fallback != vectorIndexUnembedded {
			t.Fatalf("unexpected fallback after recovery: %q", fallback)
		}
		if f.cloudCalls.Load() != 0 || familyRecord(t, s) != want {
			t.Fatal("automatic selection crossed families or changed the store")
		}
		_ = s.Close()
		f.online.Store(false)
	}
}

func TestSameLengthSwitchUsesOnlyConfirmedDestinationVectors(t *testing.T) {
	f, dir := newFamilyFixture(t), t.TempDir()
	s := openFamilyStore(t, f.config(dir, embedding.ModeOllama))
	facts := seedFamilyFacts(t, s)
	original := familyRecord(t, s)
	_ = s.Close()

	f.failAt.Store(1)
	if s, err := Open(f.config(dir, embedding.ModeVoyage)); err == nil {
		_ = s.Close()
		t.Fatal("failed check changed the provider")
	}
	s = openFamilyStore(t, f.config(dir, embedding.ModeKeyword))
	if familyRecord(t, s) != original {
		t.Fatal("failed check changed metadata")
	}
	_ = s.Close()

	// One check, one success, then one failure. No further network work
	// may run in the same pass even though another fact needs conversion.
	f.failAt.Store(4)
	s = openFamilyStore(t, f.config(dir, embedding.ModeVoyage))
	r := familyRecord(t, s)
	if r.family != "voyage" || !r.converting || r.dims != 1024 || f.cloudCalls.Load() != 4 {
		t.Fatal("unexpected conversion state after the first provider failure")
	}
	var id string
	for _, fact := range facts {
		got, ok := s.loadFact("sample", fact.ID)
		if !ok || len(got.Embedding) != 1024 {
			t.Fatal("missing canonical vector")
		}
		if got.Embedding[1] == 1 {
			id = got.ID
		}
	}
	query := make([]float32, 1024)
	query[1] = 1
	results, err := s.vectors.Query(context.Background(), "sample", query, 3)
	if err != nil || len(results) != 1 || results[0].ID != id || results[0].Similarity < 0.99 {
		t.Fatal("ranking mixed two provider families")
	}
	if err := s.db.Update(func(tx *bolt.Tx) error {
		return s.touchFactTx(tx, tx.Bucket(bucketFacts), "sample", id, s.now(), false)
	}); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	before := f.probes.Load()
	s = openFamilyStore(t, f.config(dir, embedding.ModeAuto))
	if f.probes.Load() != before || f.cloudCalls.Load() != 6 || familyRecord(t, s).converting {
		t.Fatal("restart selected a different provider or repeated confirmed work")
	}
	for _, fact := range facts {
		got, ok, convert, err := s.pendingFact("sample", fact.ID, 1024)
		if err != nil || !ok || len(got.Embedding) != 1024 || got.Embedding[1] != 1 || convert {
			t.Fatal("destination provenance missing after restart")
		}
	}
}

func TestHistoricalDimensionsDoNotEstablishVectorProvenance(t *testing.T) {
	f, dir := newFamilyFixture(t), t.TempDir()
	s := openFamilyStore(t, f.config(dir, embedding.ModeOllama))
	facts := seedFamilyFacts(t, s)
	if err := s.db.Update(func(tx *bolt.Tx) error {
		if err := tx.DeleteBucket(vectorFamilies); err != nil {
			return err
		}
		b := tx.Bucket(bucketMeta)
		if err := b.Delete(familyKey); err != nil {
			return err
		}
		return putProvider(b, "", "", 384)
	}); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	s = openFamilyStore(t, f.config(dir, embedding.ModeAuto))
	if f.probes.Load() != 0 || f.cloudCalls.Load() != 0 || familyRecord(t, s).family != "" {
		t.Fatal("unknown history triggered selection")
	}
	if _, reason := recallFallback(t, s, "sample", "shipping", RecallOptions{}); reason != vectorProviderUnavailable {
		t.Fatal("unidentified provider was treated as keyword search")
	}
	_ = s.Close()
	s = openFamilyStore(t, f.config(dir, embedding.ModeVoyage))
	if f.cloudCalls.Load() != int32(1+len(facts)) {
		t.Fatal("an equal length was accepted as provenance")
	}
	old, _ := s.loadFact("sample", facts[0].ID)
	if err := s.Delete("sample", old.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.commitConversion(context.Background(), "sample", old, []float32{1}); !errors.Is(err, ErrFactChanged) {
		t.Fatal("a stale provider reply restored a removed row")
	}
}

func TestConversionDoesNotMaskOrdinaryPendingWrites(t *testing.T) {
	s := openNativeTestStore(t, t.TempDir(), 4, nil)
	defer s.Close()
	s.route.strict = true
	abort := errors.New("roll back sample")
	err := s.db.Update(func(tx *bolt.Tx) error {
		if err := tx.Bucket(bucketMeta).Put(conversionKey, []byte{1}); err != nil {
			return err
		}
		b, err := tx.Bucket(bucketPendingVector).CreateBucketIfNotExists([]byte("agent"))
		if err != nil {
			return err
		}
		if err := b.Put([]byte("first"), []byte{conversionIntent}); err != nil {
			return err
		}
		for _, tc := range []struct {
			marker []byte
			want   string
		}{
			{[]byte{conversionIntent}, ""}, {[]byte{1}, vectorIndexPending}, {[]byte{2, 1}, vectorIndexPending},
		} {
			if err := b.Put([]byte("last"), tc.marker); err != nil {
				return err
			}
			if got := s.snapshotVectorFallback(recallVectorStateTx(tx, "agent")); got != tc.want {
				t.Errorf("marker %v: got %q, want %q", tc.marker, got, tc.want)
			}
		}
		return abort
	})
	if !errors.Is(err, abort) {
		t.Fatal(err)
	}
}
