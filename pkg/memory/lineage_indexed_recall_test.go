package memory

import (
	"context"
	"reflect"
	"slices"
	"testing"

	bolt "go.etcd.io/bbolt"
)

func TestIndexedRecallPreservesLegacySources(t *testing.T) {
	s := openLineageStore(t, t.TempDir(), true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := putLineageFact(t, s, "earliest compass")
	middle := putLineageFact(t, s, "earlier compass")
	head := putLineageFact(t, s, "current compass")
	// Model two historical revisions with only superseded_by on the old rows.
	first.SupersededBy, first.Weight = middle.ID, 0
	middle.SupersededBy, middle.Weight = head.ID, 0
	for _, source := range []Fact{first, middle} {
		if err := s.UpdateFact(lineageAgent, source); err != nil {
			t.Fatal(err)
		}
	}
	want := LineageProjection{
		LineageStatus: LineageLegacyIncomplete,
		LegacySources: []LineageReference{{FactID: middle.ID}},
	}
	check := func(t *testing.T, p RecallProvenance) {
		t.Helper()
		if p.FactID != head.ID || !reflect.DeepEqual(p.LineageProjection, want) ||
			!slices.Equal(p.Supersedes, []string{middle.ID, first.ID}) {
			t.Fatalf("want only the direct source and both predecessor IDs, got %+v", p)
		}
	}

	// Call each implementation explicitly. A fallback to a scan would mask
	// a missing projection in the indexed implementation.
	if err := s.idxRebuild(lineageAgent); err != nil {
		t.Fatal(err)
	}
	t.Run("scan", func(t *testing.T) {
		p, err := s.runRecallPipelineScan(ctx, lineageAgent, "compass", 64)
		if err != nil || p == nil || p.factByID[head.ID] == nil {
			t.Fatalf("missing scan result: %v", err)
		}
		check(t, s.newReceipt(p.factByID[head.ID], p, 0).Provenance)
	})
	t.Run("indexed", func(t *testing.T) {
		p, err := s.runRecallPipelineIndexed(ctx, lineageAgent, "compass", 64)
		if err != nil || p == nil || p.factByID[head.ID] == nil {
			t.Fatalf("missing indexed result: %v", err)
		}
		check(t, s.newReceipt(p.factByID[head.ID], p, 0).Provenance)
	})

	// The RPC client supplies an explicit weight even when the default is zero.
	// Force a rebuild before the first request, then reuse the same index.
	zero := 0.0
	opts := RecallOptions{ConfidenceWeight: &zero}
	for _, tc := range []struct {
		name   string
		limits [2]int
	}{
		{"same_small", [2]int{64, 64}},
		{"same_large", [2]int{128, 128}},
		{"widen", [2]int{64, 128}},
		{"narrow", [2]int{128, 64}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := s.db.Update(func(tx *bolt.Tx) error { return idxInvalidate(tx, lineageAgent) }); err != nil {
				t.Fatal(err)
			}
			if ok, err := s.idxUsable(lineageAgent); err != nil || ok {
				t.Fatalf("expected a stale index, usable=%v err=%v", ok, err)
			}
			for _, limit := range tc.limits {
				result, err := s.RecallExplainWithOptions(ctx, lineageAgent, "compass", limit, opts)
				if err != nil || len(result.Receipts) != 1 {
					t.Fatalf("limit %d: got %d receipts, err=%v", limit, len(result.Receipts), err)
				}
				check(t, result.Receipts[0].Provenance)
				if ok, err := s.idxUsable(lineageAgent); err != nil || !ok {
					t.Fatalf("expected a usable index, usable=%v err=%v", ok, err)
				}
			}
		})
	}
}

func TestLegacyProjectionPreservesPredecessorOrder(t *testing.T) {
	incoming := map[string][]string{"current": {"z", "a"}, "versioned": {"other"}}
	versioned := LineageProjection{
		LineageStatus: LineageVerified,
		ContentHash:   "head-hash",
		Replaces:      []LineageReference{{FactID: "known", ContentHash: "source-hash"}},
	}
	facts := []Fact{{ID: "current"}, {ID: "versioned", LineageProjection: versioned}}
	projectLegacyLineage(facts, incoming)
	want := []LineageReference{{FactID: "a"}, {FactID: "z"}}
	if !slices.Equal(facts[0].LegacySources, want) || !slices.Equal(incoming["current"], []string{"z", "a"}) {
		t.Fatalf("sources=%v, predecessor order=%v", facts[0].LegacySources, incoming["current"])
	}
	if !reflect.DeepEqual(facts[1].LineageProjection, versioned) {
		t.Fatalf("versioned projection changed: %+v", facts[1].LineageProjection)
	}
}
