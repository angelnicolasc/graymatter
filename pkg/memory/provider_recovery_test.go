package memory

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/angelnicolasc/graymatter/pkg/embedding"
	bolt "go.etcd.io/bbolt"
)

func TestRecoveryStoresDeclaredDimensionBeforeConcurrentWrites(t *testing.T) {
	f, dir := newFamilyFixture(t), t.TempDir()
	f.cfg.OpenAIAPIKey, f.cfg.VoyageAPIKey = "", ""
	f.cfg.OllamaModel = "mxbai-embed-large"
	f.online.Store(false)
	cfg := automaticProbeConfig(f, dir)
	committing, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	cfg.beforeProviderCommit = func() {
		close(committing)
		<-release
	}
	s, auto, clock := openWithRetryClock(t, cfg)
	tick := clock.next(t)
	original := familyRecord(t, s)
	f.online.Store(true)
	tick()
	select {
	case <-committing:
	case <-clock.stopped:
		t.Fatal("recovery skipped the adoption transaction")
	case <-clock.waits:
		t.Fatal("recovery scheduled another probe instead of adopting the provider")
	}

	// The writer takes its timestamp after embedding and before acquiring
	// the write transaction. It must still see keyword search at this point.
	prepared := make(chan struct{})
	markPrepared := sync.OnceFunc(func() { close(prepared) })
	s.now = func() time.Time {
		markPrepared()
		return time.Unix(100, 0)
	}
	written := make(chan error, 1)
	go func() {
		written <- s.Put(context.Background(), "sample", "Printed dispatch instructions.")
	}()
	<-prepared
	if auto.Family() != "" || f.localCalls.Load() != 0 || familyRecord(t, s) != original {
		t.Error("the provider became visible before its adoption committed")
	}
	resume()
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	clock.join(t)
	if r := familyRecord(t, s); r != (providerRecord{dims: 768}) || auto.Family() != "ollama" ||
		f.localCalls.Load() != 0 || s.unembeddedCount("sample") != 1 {
		t.Fatal("adoption lost the startup dimension or embedded a write prepared before the commit")
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.Put(context.Background(), "sample", "Outdoor delivery instructions."); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if r := familyRecord(t, s); r.dims != 768 || r.family != "ollama" || r.origin != "default" || f.localCalls.Load() != 8 {
		t.Fatal("a write stored the response length as the provider dimension")
	}
	facts, err := s.List("sample")
	if err != nil || len(facts) != 9 {
		t.Fatalf("stored %d facts after recovery, err = %v", len(facts), err)
	}
	for _, fact := range facts {
		if fact.Text == "Outdoor delivery instructions." && len(fact.Embedding) != 1024 {
			t.Fatal("the returned vector did not retain its actual length")
		}
	}
	_ = s.Close()
	before := f.localCalls.Load()
	s = openFamilyStore(t, f.config(dir, embedding.ModeAuto))
	if s.unembeddedCount("sample") != 1 || f.localCalls.Load() != before {
		t.Fatal("opening the store sent keyword history to a provider")
	}
}

func TestEmptyStoreCanReplaceAStaleRoutingHint(t *testing.T) {
	for _, online := range []bool{true, false} {
		f, dir := newFamilyFixture(t), t.TempDir()
		s := openFamilyStore(t, f.config(dir, embedding.ModeKeyword))
		s.recordEmbedDimensions(1024)
		_ = s.Close()
		f.online.Store(online)
		s = openFamilyStore(t, f.config(dir, embedding.ModeAuto))
		want, axis := 1536, 1
		if online {
			want, axis = 768, 0
		}
		if familyRecord(t, s).dims != want || f.localCalls.Load()+f.cloudCalls.Load() != 0 {
			t.Fatal("a stale dimension caused a conversion")
		}
		facts := seedFamilyFacts(t, s)
		q := make([]float32, 1024)
		q[axis] = 1
		results, err := s.vectors.Query(context.Background(), "sample", q, 3)
		if err != nil || len(results) != len(facts) {
			t.Fatal("new embeddings were filtered by the old dimension")
		}
	}
}

func TestAutomaticFallbackPersistsOnlyAfterARealEmbedding(t *testing.T) {
	for _, tc := range []struct {
		family string
		dims   int
	}{
		{"openai", 1536},
		{"voyage", 1024},
	} {
		t.Run(tc.family, func(t *testing.T) {
			f, dir := newFamilyFixture(t), t.TempDir()
			f.online.Store(false)
			if tc.family == "voyage" {
				f.cfg.OpenAIAPIKey = ""
			}
			s := openFamilyStore(t, automaticProbeConfig(f, dir))
			initial := familyRecord(t, s)
			if initial.dims != tc.dims || initial.family != "" || initial.origin != "" || f.cloudCalls.Load() != 0 {
				t.Fatal("a new store should retain only its startup dimension")
			}
			f.failAt.Store(1)
			if err := s.Put(context.Background(), "sample", "Dispatch notes."); err != nil {
				t.Fatal(err)
			}
			if familyRecord(t, s) != initial || f.cloudCalls.Load() != 1 || s.unembeddedCount("sample") != 1 {
				t.Fatal("a failed embedding established provider identity or dropped the fact")
			}
			seedFamilyFacts(t, s)
			confirmed := familyRecord(t, s)
			if confirmed.family != tc.family || confirmed.origin != "fallback" || confirmed.dims != tc.dims {
				t.Fatal("missing fallback origin or startup dimension")
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			f.online.Store(true)
			f.cfg.OpenAIAPIKey = "sample"
			probes, requests := f.probes.Load(), f.cloudCalls.Load()
			s = openFamilyStore(t, automaticProbeConfig(f, dir))
			if embedding.Family(s.embedder) != tc.family || probes != f.probes.Load() || requests != f.cloudCalls.Load() ||
				familyRecord(t, s) != confirmed || s.unembeddedCount("sample") != 1 {
				t.Fatal("opening a bound store tried a competing provider or changed existing facts")
			}
		})
	}
}

func TestConversionRollbackKeepsTheOriginalVectorAndQueue(t *testing.T) {
	f, dir := newFamilyFixture(t), t.TempDir()
	s := openFamilyStore(t, f.config(dir, embedding.ModeOllama))
	facts := seedFamilyFacts(t, s)
	_ = s.Close()
	f.failAt.Store(2)
	s = openFamilyStore(t, f.config(dir, embedding.ModeVoyage))
	if s.PendingVectorCount() != 3 || f.cloudCalls.Load() != 2 {
		t.Fatal("the first error must stop all remaining provider calls")
	}
	target := facts[0]
	// Make the provenance write fail after the canonical row has changed.
	if err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(vectorFamilies).Bucket([]byte("sample"))
		if err := b.Delete([]byte(target.ID)); err != nil {
			return err
		}
		_, err := b.CreateBucket([]byte(target.ID))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.commitConversion(context.Background(), "sample", target, []float32{0, 1}); err == nil {
		t.Fatal("expected a transactional failure")
	}
	got, ok := s.loadFact("sample", target.ID)
	if !ok || len(got.Embedding) != 1024 || got.Embedding[0] != 1 || s.PendingVectorCount() != 3 {
		t.Fatal("uncommitted work advanced the conversion")
	}
	if err := s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(vectorFamilies).Bucket([]byte("sample")).DeleteBucket([]byte(target.ID))
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.retireFact("sample", target, SupersededByAgent, false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.commitConversion(context.Background(), "sample", target, []float32{0, 1}); !errors.Is(err, ErrFactChanged) {
		t.Fatal("a late reply changed a retired fact")
	}
	f.failAt.Store(3)
	s.reconcileVectors()
	if f.cloudCalls.Load() != 3 || s.PendingVectorCount() != 2 {
		t.Fatal("reconciliation retried a failed provider or skipped local cleanup")
	}
	s.reconcileVectors()
	if f.cloudCalls.Load() != 5 || s.PendingVectorCount() != 0 {
		t.Fatal("uncommitted work was lost")
	}
}
