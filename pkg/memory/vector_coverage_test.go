package memory

import (
	"context"
	"testing"
)

// The coverage doctor reads equals CountEmbeddings, from the binary
// bucket after migration and from the JSON before it, and skips aliases,
// retired facts, blank text and facts without a vector.
func TestInspectHealthCoverageMatchesCountEmbeddings(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	s := openNativeTestStore(t, dir, 4, nil)
	victims := seedNativeFacts(t, s, "cov", 3)
	if _, err := s.PutAlias(ctx, "cov", "broker", []string{"event bus"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Revise(ctx, "cov", "native fact number 0, revised", victims[0]); err != nil {
		t.Fatal(err)
	}
	s.embedder = nil
	if err := s.Put(ctx, "cov", "keyword-only fact"); err != nil {
		t.Fatal(err)
	}

	check := func(s *Store, label string) {
		t.Helper()
		withVector, total, err := s.CountEmbeddings()
		if err != nil {
			t.Fatal(err)
		}
		h, err := s.InspectHealthCoverage(ctx)
		if err != nil || h.Coverage == nil {
			t.Fatalf("%s: coverage %+v, %v", label, h.Coverage, err)
		}
		if h.Coverage.EligibleFacts != total || h.Coverage.FactsWithVector != withVector || withVector != 3 || total != 4 {
			t.Fatalf("%s: coverage %+v, CountEmbeddings %d/%d", label, *h.Coverage, withVector, total)
		}
		plain, err := s.InspectHealth(ctx)
		if err != nil || plain.Coverage != nil {
			t.Fatalf("%s: InspectHealth filled coverage: %+v, %v", label, plain.Coverage, err)
		}
	}
	check(s, "migrated")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	dropNativeVectorBuckets(t, dir)
	ro, err := Open(StoreConfig{DataDir: dir, ReadOnly: true, Embedder: lengthEmbedder{4}})
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	check(ro, "unmigrated")
}
