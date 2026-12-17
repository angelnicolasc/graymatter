package memory

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/angelnicolasc/graymatter/pkg/embedding"
	bolt "go.etcd.io/bbolt"
)

// Each request for a timer marks the end of the previous probe. These
// stores have no periodic reconciliation, so joining also observes adoption.
type retryClock struct {
	waits   chan chan time.Time
	stopped chan struct{}
}

func automaticProbeConfig(f *familyFixture, dir string) StoreConfig {
	auto := embedding.NewAutomaticWithProbe(f.cfg, func(context.Context, string) bool {
		f.probes.Add(1)
		return f.online.Load()
	})
	return StoreConfig{DataDir: dir, Embedder: auto}
}

func openWithRetryClock(t *testing.T, cfg StoreConfig) (*Store, *embedding.Automatic, retryClock) {
	t.Helper()
	clock := retryClock{make(chan chan time.Time), make(chan struct{})}
	cfg.providerTicks = func(ctx context.Context, delay time.Duration) <-chan time.Time {
		if delay != 30*time.Second {
			t.Errorf("unexpected probe interval %v", delay)
		}
		tick := make(chan time.Time, 1)
		select {
		case clock.waits <- tick:
		case <-ctx.Done():
		}
		return tick
	}
	s := openFamilyStore(t, cfg)
	go func() {
		s.wg.Wait()
		close(clock.stopped)
	}()
	return s, cfg.Embedder.(*embedding.Automatic), clock
}

func (c retryClock) next(t *testing.T) func() {
	t.Helper()
	select {
	case tick := <-c.waits:
		return func() { tick <- time.Time{} }
	case <-c.stopped:
		t.Fatal("the provider stopped retrying before recovery")
		return nil
	}
}

func (c retryClock) join(t *testing.T) {
	t.Helper()
	select {
	case <-c.waits:
		t.Fatal("the provider scheduled another probe after adoption")
	case <-c.stopped:
	}
}

func TestAutomaticRecoveryRetriesOnNextTickAfterRollback(t *testing.T) {
	f := newFamilyFixture(t)
	f.cfg.OpenAIAPIKey, f.cfg.VoyageAPIKey = "", ""
	f.online.Store(false)
	s, auto, clock := openWithRetryClock(t, automaticProbeConfig(f, t.TempDir()))
	tick := clock.next(t)
	if err := s.db.Update(func(tx *bolt.Tx) error {
		_, err := tx.Bucket(bucketMeta).CreateBucket(originKey)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	before, original := inspectionTxID(t, s), familyRecord(t, s)
	f.online.Store(true)
	tick()
	retry := clock.next(t)
	if auto.Family() != "" || !auto.NeedsRetry() || familyRecord(t, s) != original ||
		inspectionTxID(t, s) != before || f.probes.Load() != 2 || f.localCalls.Load() != 0 {
		t.Fatal("a failed adoption changed the database or exposed a provider")
	}
	if err := s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketMeta).DeleteBucket(originKey)
	}); err != nil {
		t.Fatal(err)
	}
	retry()
	clock.join(t)
	if r := familyRecord(t, s); r != (providerRecord{dims: 768}) || auto.Family() != "ollama" ||
		f.probes.Load() != 3 || f.localCalls.Load() != 0 {
		t.Fatal("the next tick did not store just the dimension before publishing the provider")
	}
}

func TestAutomaticRecoveryMatchesOpenForEmptyStore(t *testing.T) {
	checkAutomaticRecovery(t, false, "default")
}

func TestAutomaticRecoveryMatchesOpenForHistoricalStore(t *testing.T) {
	checkAutomaticRecovery(t, true, "historical")
}

func checkAutomaticRecovery(t *testing.T, historical bool, wantOrigin string) {
	t.Helper()
	observe := func(retry bool) (providerRecord, providerRecord) {
		t.Helper()
		f, dir := newFamilyFixture(t), t.TempDir()
		f.cfg.OpenAIAPIKey, f.cfg.VoyageAPIKey = "", ""
		if historical {
			seed := openNativeTestStore(t, dir, 1024, nil)
			seedNativeFacts(t, seed, "sample", 1)
			if err := seed.db.Update(func(tx *bolt.Tx) error {
				b := tx.Bucket(bucketMeta)
				if err := b.Delete(originKey); err != nil {
					return err
				}
				return putProvider(b, "", "", 768)
			}); err != nil {
				t.Fatal(err)
			}
			if err := seed.Close(); err != nil {
				t.Fatal(err)
			}
		}
		f.online.Store(!retry)
		s, auto, clock := openWithRetryClock(t, automaticProbeConfig(f, dir))
		if retry {
			tick := clock.next(t)
			id := inspectionTxID(t, s)
			f.online.Store(true)
			tick()
			clock.join(t)
			if historical && inspectionTxID(t, s) != id {
				t.Fatal("recovery rewrote the historical hint")
			}
		}
		before := familyRecord(t, s)
		if before != (providerRecord{dims: 768}) || auto.Family() != "ollama" || f.localCalls.Load() != 0 {
			t.Fatalf("retry=%v: unexpected metadata before the first embedding: %+v", retry, before)
		}
		fact, err := s.PutReturningFact(context.Background(), "sample", "New delivery instructions.")
		if err != nil || len(fact.Embedding) == 0 || f.localCalls.Load() != 1 {
			t.Fatalf("retry=%v: expected one successful embedding, err = %v", retry, err)
		}
		after := familyRecord(t, s)
		if after.dims != 768 || after.family != "ollama" || after.origin != wantOrigin {
			t.Fatalf("retry=%v: unexpected metadata after the first embedding: %+v", retry, after)
		}
		return before, after
	}
	before, after := observe(false)
	if gotBefore, gotAfter := observe(true); gotBefore != before || gotAfter != after {
		t.Fatalf("recovery metadata (%+v, %+v) differs from open (%+v, %+v)", gotBefore, gotAfter, before, after)
	}
}

func TestReadOnlyRecoveryKeepsTheRecordedProvider(t *testing.T) {
	f, dir := newFamilyFixture(t), t.TempDir()
	s := openFamilyStore(t, f.config(dir, embedding.ModeOllama))
	seedFamilyFacts(t, s)
	original, before := familyRecord(t, s), inspectionTxID(t, s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	f.online.Store(false)
	cfg := automaticProbeConfig(f, dir)
	cfg.ReadOnly = true
	s, auto, clock := openWithRetryClock(t, cfg)
	tick := clock.next(t)
	if _, signal := recallFallback(t, s, "sample", "shipping", RecallOptions{}); signal != vectorProviderUnavailable {
		t.Fatalf("unexpected offline signal %q", signal)
	}
	f.online.Store(true)
	tick()
	clock.join(t)
	result, signal := recallFallback(t, s, "sample", "shipping", RecallOptions{})
	ranked := false
	for _, receipt := range result.Receipts {
		ranked = ranked || receipt.Ranks.VectorRank > 0
	}
	if auto.Family() != "ollama" || signal != "" || !ranked || f.cloudCalls.Load() != 0 ||
		inspectionTxID(t, s) != before || familyRecord(t, s) != original {
		t.Fatal("read-only recovery must rank local vectors without writing or using a fallback")
	}
}

func TestAutomaticProbeAllowsRecallAndPutUntilClose(t *testing.T) {
	f := newFamilyFixture(t)
	f.cfg.OpenAIAPIKey, f.cfg.VoyageAPIKey = "", ""
	started, canceled := make(chan struct{}), make(chan error, 1)
	var probes atomic.Int32
	auto := embedding.NewAutomaticWithProbe(f.cfg, func(ctx context.Context, _ string) bool {
		if probes.Add(1) == 1 {
			return false
		}
		close(started)
		<-ctx.Done()
		canceled <- ctx.Err()
		return false
	})
	s, _, clock := openWithRetryClock(t, StoreConfig{DataDir: t.TempDir(), Embedder: auto})
	clock.next(t)()
	<-started
	if err := s.Put(context.Background(), "sample", "Printed shipping labels."); err != nil {
		t.Fatal(err)
	}
	result, signal := recallFallback(t, s, "sample", "shipping", RecallOptions{})
	if len(result.Receipts) != 1 || signal != "" || probes.Load() != 2 || f.localCalls.Load() != 0 {
		t.Fatal("a pending probe interrupted keyword search or triggered another request")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-canceled:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("unexpected probe error %v", err)
		}
	default:
		t.Fatal("Close returned before the pending probe observed cancellation")
	}
	clock.join(t)
}

func TestUnknownProviderDoesNotRouteByVectorLength(t *testing.T) {
	for _, tc := range []struct {
		name   string
		dims   int
		online bool
	}{
		{"local service available", 384, true},
		{"local service offline", 384, false},
		{"missing dimension", 0, true},
		{"custom provider with a standard dimension", 1024, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, dir := newFamilyFixture(t), t.TempDir()
			f.online.Store(tc.online)
			s := openNativeTestStore(t, dir, 1024, nil)
			original := seedNativeFacts(t, s, "sample", 1)[0]
			if err := s.db.Update(func(tx *bolt.Tx) error {
				meta := tx.Bucket(bucketMeta)
				if tc.dims == 1024 {
					return nil
				}
				// Older stores have no evidence that an embedder was injected.
				if err := meta.Delete(originKey); err != nil {
					return err
				}
				if tc.dims == 0 {
					return meta.Delete(dimensionKey)
				}
				return putProvider(meta, "", "", tc.dims)
			}); err != nil {
				t.Fatal(err)
			}
			before := familyRecord(t, s)
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s, auto, clock := openWithRetryClock(t, automaticProbeConfig(f, dir))
			clock.join(t)
			if !auto.Unavailable() || auto.TemporaryKeyword() || auto.Dimensions() != tc.dims || auto.Family() != "" {
				t.Fatal("unknown history did not preserve its declared dimension and unavailable state")
			}
			if _, signal := recallFallback(t, s, "sample", "native", RecallOptions{}); signal != vectorProviderUnavailable {
				t.Fatalf("unknown history reported %q", signal)
			}
			got, ok := s.loadFact("sample", original.ID)
			if !ok || !slices.Equal(got.Embedding, original.Embedding) || familyRecord(t, s) != before ||
				s.PendingVectorCount() != 0 || f.probes.Load()+f.localCalls.Load()+f.cloudCalls.Load() != 0 {
				t.Fatal("unknown history triggered a probe, a conversion, or a change to the stored vector")
			}
		})
	}
}

func TestReachableOllamaCanStillFailToEmbed(t *testing.T) {
	var probes, requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/tags":
			probes.Add(1)
			_, _ = fmt.Fprint(w, `{"models":[]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/embeddings":
			requests.Add(1)
			_, _ = fmt.Fprint(w, `{"embedding":[]}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	f, dir := newFamilyFixture(t), t.TempDir()
	f.cfg.OllamaURL = server.URL
	s := openFamilyStore(t, f.config(dir, embedding.ModeKeyword))
	if err := s.Put(context.Background(), "sample", "Local shipping labels."); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openFamilyStore(t, f.config(dir, embedding.ModeAuto))
	before := familyRecord(t, s)
	if embedding.Family(s.embedder) != "ollama" || probes.Load() != 1 || requests.Load() != 0 {
		t.Fatal("automatic selection should check reachability without embedding text")
	}
	_, signal := recallFallback(t, s, "sample", "shipping", RecallOptions{})
	if signal != vectorProviderUnavailable || requests.Load() != 1 || probes.Load() != 1 ||
		f.cloudCalls.Load() != 0 || familyRecord(t, s) != before || s.PendingVectorCount() != 0 {
		t.Fatal("an empty response must report unavailability without changing the store or switching providers")
	}
}

func TestAutomaticKeywordWritesAreAtomic(t *testing.T) {
	f, dir := newFamilyFixture(t), t.TempDir()
	f.cfg.OpenAIAPIKey, f.cfg.VoyageAPIKey = "", ""
	f.online.Store(false)
	empty := openFamilyStore(t, f.config(dir, embedding.ModeKeyword))
	empty.recordEmbedDimensions(1024)
	if err := empty.Close(); err != nil {
		t.Fatal(err)
	}
	s, auto, clock := openWithRetryClock(t, f.config(dir, embedding.ModeAuto))
	clock.next(t)
	if s.nativeBuild == nil || auto.Family() != "" || !auto.TemporaryKeyword() || !auto.NeedsRetry() {
		t.Fatal("temporary keyword search needs a prepared index and an outstanding retry")
	}
	ctx := context.Background()
	before := inspectionTxID(t, s)
	if err := s.Put(ctx, "sample", "Printed shipping labels."); err != nil {
		t.Fatal(err)
	}
	if delta := inspectionTxID(t, s) - before; delta != 1 {
		t.Fatalf("keyword Put committed %d transactions", delta)
	}
	before = inspectionTxID(t, s)
	if _, err := s.PutManyReturningFacts(ctx, "sample", []WriteFact{
		{Text: "Dispatch record."}, {Text: "Invoice copy."},
	}); err != nil {
		t.Fatal(err)
	}
	if delta := inspectionTxID(t, s) - before; delta != 1 {
		t.Fatalf("keyword batch committed %d transactions", delta)
	}
	if err := s.db.Update(func(tx *bolt.Tx) error {
		_, err := tx.Bucket(bucketAgents).CreateBucket([]byte("rollback"))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	before = inspectionTxID(t, s)
	if err := s.Put(ctx, "rollback", "Uncommitted instructions."); !errors.Is(err, bolt.ErrIncompatibleValue) {
		t.Fatalf("expected a rollback after writing the fact, got %v", err)
	}
	h, err := ReadEmbeddingHealth(s.db)
	if err != nil || h.KeywordWrites != 3 || h.DegradedFacts != 0 || s.unembeddedCount("sample") != 3 ||
		s.unembeddedCount("rollback") != 0 || inspectionTxID(t, s) != before || familyRecord(t, s).family != "" {
		t.Fatal("keyword accounting did not follow the committed facts")
	}
	if err := s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketAgents).DeleteBucket([]byte("rollback"))
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openFamilyStore(t, f.config(dir, embedding.ModeKeyword))
	if err := s.Put(ctx, "sample", "More shipping labels."); err != nil {
		t.Fatal(err)
	}
	h, err = ReadEmbeddingHealth(s.db)
	if err != nil || h.KeywordWrites != 3 || h.DegradedFacts != 0 || s.nativeBuild != nil ||
		familyRecord(t, s).family != "" || f.probes.Load() != 1 || f.localCalls.Load()+f.cloudCalls.Load() != 0 {
		t.Fatal("explicit keyword search probed a provider, built the index, or changed automatic accounting")
	}
}

func TestInjectedEmbedderIgnoresEnvironmentChoice(t *testing.T) {
	t.Setenv("GRAYMATTER_EMBEDDING", "invalid")
	s := openNativeTestStore(t, t.TempDir(), 4, nil)
	defer s.Close()
	fact, err := s.PutReturningFact(context.Background(), "sample", "Warehouse pickup.")
	if err != nil || len(fact.Embedding) != 4 || familyRecord(t, s).family != "" {
		t.Fatal("the environment overrode a caller-supplied embedder")
	}
}

func TestConcurrentConfirmationKeepsPendingWarning(t *testing.T) {
	s := openNativeTestStore(t, t.TempDir(), 4, nil)
	defer s.Close()
	facts := seedNativeFacts(t, s, "sample", 2)
	s.route.strict = true
	var snapshot recallVectorState
	err := s.db.Update(func(tx *bolt.Tx) error {
		if err := tx.Bucket(bucketMeta).Put(conversionKey, []byte{1}); err != nil {
			return err
		}
		b, err := tx.Bucket(bucketPendingVector).CreateBucketIfNotExists([]byte("sample"))
		if err != nil {
			return err
		}
		for _, f := range facts {
			if err := b.Put([]byte(f.ID), []byte{conversionIntent}); err != nil {
				return err
			}
		}
		snapshot = recallVectorStateTx(tx, "sample")
		if err := b.Delete([]byte(facts[0].ID)); err != nil {
			return err
		}
		return s.noteRevisionVectorTx(tx, "sample")
	})
	if err != nil {
		t.Fatal(err)
	}
	got, token, err := s.searchSnapshotVectors(context.Background(), "sample", "shipping", 2, nil, recallPolicy{}, snapshot, false)
	if err != nil || len(got) != 0 || token != vectorIndexPending {
		t.Fatalf("stale results after partial confirmation: count=%d token=%q err=%v", len(got), token, err)
	}
}

func TestHistoricalRoutingDoesNotAccreditVectors(t *testing.T) {
	for _, tc := range []struct {
		dims   int
		family string
		probes int32
	}{
		{768, "ollama", 1}, {1536, "openai", 0}, {1024, "voyage", 0},
	} {
		t.Run(tc.family, func(t *testing.T) {
			f, dir := newFamilyFixture(t), t.TempDir()
			s := openNativeTestStore(t, dir, 1024, nil)
			fact := seedNativeFacts(t, s, "sample", 1)[0]
			if err := s.db.Update(func(tx *bolt.Tx) error {
				b := tx.Bucket(bucketMeta)
				if err := b.Delete(originKey); err != nil {
					return err
				}
				return putProvider(b, "", "", tc.dims)
			}); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			f.cfg.OpenAIAPIKey, f.cfg.VoyageAPIKey = "sample", "sample"
			s = openFamilyStore(t, automaticProbeConfig(f, dir))
			if embedding.Family(s.embedder) != tc.family || f.probes.Load() != tc.probes || f.cloudCalls.Load()+f.localCalls.Load() != 0 || familyRecord(t, s).family != "" {
				t.Fatal("selection must use the recorded startup dimension without embedding facts")
			}
			if err := s.db.View(func(tx *bolt.Tx) error {
				if vectorSource(tx, []byte("sample"), []byte(fact.ID)) != nil {
					t.Fatal("a routing hint cannot authenticate a vector")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
