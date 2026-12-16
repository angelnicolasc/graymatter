package memory

import (
	"context"
	"slices"
	"testing"

	"github.com/angelnicolasc/graymatter/pkg/embedding"
	bolt "go.etcd.io/bbolt"
)

func TestProviderFailureStillDrainsLaterConfirmedVectors(t *testing.T) {
	ctx := context.Background()
	f, dir := newFamilyFixture(t), t.TempDir()
	s := openFamilyStore(t, f.config(dir, embedding.ModeOllama))
	seedFamilyFacts(t, s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// Pass the provider check, then interrupt the first conversion. Within
	// one namespace, bbolt visits the pending IDs in a stable key order.
	f.failAt.Store(2)
	s = openFamilyStore(t, f.config(dir, embedding.ModeVoyage))
	pending, err := s.scanPendingVectors(nil, OpenProgress{})
	ids := pending["sample"]
	if err != nil || len(ids) != 3 || f.cloudCalls.Load() != 2 {
		t.Fatalf("expected three interrupted conversions, got %v, err = %v", ids, err)
	}
	last, ok := s.loadFact("sample", ids[2])
	if !ok {
		t.Fatal("missing last fact")
	}
	vector := make([]float32, 1024)
	vector[1] = 1
	if _, err := s.commitConversion(ctx, "sample", last, vector); err != nil {
		t.Fatal(err)
	}

	// Simulate a local delivery retry after the destination vector and its
	// provenance have committed. Only the first two IDs need the provider.
	queueLocal := func(s *Store) {
		t.Helper()
		if err := s.db.Update(func(tx *bolt.Tx) error {
			b := tx.Bucket(bucketPendingVector).Bucket([]byte("sample"))
			return b.Put([]byte(last.ID), []byte{1})
		}); err != nil {
			t.Fatal(err)
		}
		pending, err := s.scanPendingVectors(nil, OpenProgress{})
		if err != nil || !slices.Equal(pending["sample"], ids) {
			t.Fatalf("unexpected drain order %v, err = %v", pending, err)
		}
	}
	queueLocal(s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	var failures []string
	cfg := f.config(dir, embedding.ModeVoyage)
	cfg.OnVectorIndexError = func(_, id string, _ error) {
		failures = append(failures, id)
	}
	checkPass := func(s *Store, phase string, wantCalls int32) {
		t.Helper()
		if got := f.cloudCalls.Load(); got != wantCalls || !slices.Equal(failures, ids[:1]) {
			t.Fatalf("%s: got %d provider calls and failures %v, want %d calls and failure on %s", phase, got, failures, wantCalls, ids[0])
		}
		pending, err := s.scanPendingVectors(nil, OpenProgress{})
		if err != nil || !slices.Equal(pending["sample"], ids[:2]) || !familyRecord(t, s).converting {
			t.Fatalf("%s: expected only the two remote retries, got %v, err = %v", phase, pending, err)
		}
		got, err := s.vectors.Query(ctx, "sample", vector, 3)
		if err != nil || len(got) != 1 || got[0].ID != last.ID || got[0].Similarity < 0.99 {
			t.Fatalf("%s: expected only the confirmed vector, got %v, err = %v", phase, got, err)
		}
	}

	f.failAt.Store(3)
	s = openFamilyStore(t, cfg)
	checkPass(s, "open", 3)

	// Force the next reconciliation pass to restore the index entry itself.
	// Merely deleting the local marker would leave the query empty.
	if err := s.vectors.(RemovableVectorStore).RemoveDocument(ctx, "sample", last.ID); err != nil {
		t.Fatal(err)
	}
	queueLocal(s)
	failures = nil
	f.failAt.Store(4)
	s.reconcileVectors()
	checkPass(s, "reconciliation", 4)

	s.reconcileVectors()
	if f.cloudCalls.Load() != 6 || s.PendingVectorCount() != 0 || familyRecord(t, s).converting {
		t.Fatal("recovery did not finish exactly the two remaining conversions")
	}
}

func TestUnreadableHistoryPreservesPendingWork(t *testing.T) {
	f, dir := newFamilyFixture(t), t.TempDir()
	s := openFamilyStore(t, f.config(dir, embedding.ModeOllama))
	id := seedFamilyFacts(t, s)[0].ID
	_ = s.Close()
	f.failAt.Store(2)
	s = openFamilyStore(t, f.config(dir, embedding.ModeVoyage))
	if err := s.db.Update(func(tx *bolt.Tx) error {
		heads, err := evidenceNamespace(tx, bucketLineageHeads, "sample", true)
		if err != nil {
			return err
		}
		if err := heads.Put([]byte(id), []byte("sample-record")); err != nil {
			return err
		}
		records, err := evidenceNamespace(tx, bucketLineageRecords, "sample", true)
		if err != nil {
			return err
		}
		return records.Put([]byte("sample-record"), []byte("{"))
	}); err != nil {
		t.Fatal(err)
	}
	s.reconcileVectors()
	pending, err := s.scanPendingVectors(nil, OpenProgress{})
	if err != nil || !slices.Equal(pending["sample"], []string{id}) || f.cloudCalls.Load() != 4 {
		t.Fatal("an unreadable record was dropped or blocked unrelated conversions")
	}
	if r := familyRecord(t, s); !r.converting || r.previous != "ollama" {
		t.Fatal("the conversion finished before all records could be read")
	}
	if err := s.db.Update(func(tx *bolt.Tx) error {
		heads, err := evidenceNamespace(tx, bucketLineageHeads, "sample", false)
		if err != nil {
			return err
		}
		return heads.Delete([]byte(id))
	}); err != nil {
		t.Fatal(err)
	}
	s.reconcileVectors()
	if s.PendingVectorCount() != 0 || familyRecord(t, s).converting || f.cloudCalls.Load() != 5 {
		t.Fatal("the repaired fact did not finish the conversion")
	}
}

func TestSwitchRollsBackOnUnreadableFact(t *testing.T) {
	f, dir := newFamilyFixture(t), t.TempDir()
	s := openFamilyStore(t, f.config(dir, embedding.ModeOllama))
	facts := seedFamilyFacts(t, s)
	before := familyRecord(t, s)
	if err := s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketFacts).Bucket([]byte("sample")).Put([]byte(facts[1].ID), []byte("{"))
	}); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if store, err := Open(f.config(dir, embedding.ModeVoyage)); err == nil {
		_ = store.Close()
		t.Fatal("provider switch ignored an unreadable row")
	}
	s = openFamilyStore(t, f.config(dir, embedding.ModeKeyword))
	if familyRecord(t, s) != before || s.PendingVectorCount() != 0 || f.cloudCalls.Load() > 1 {
		t.Fatal("incomplete inventory allowed conversion work to start")
	}
}
