package memory

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/angelnicolasc/graymatter/pkg/embedding"
	bolt "go.etcd.io/bbolt"
)

type temporaryKeywordProvider struct{ *embedding.KeywordProvider }

func (temporaryKeywordProvider) Family() string { return "" }
func (temporaryKeywordProvider) Reason() string { return "unreachable" }

func TestKeywordWritesCommitWithFacts(t *testing.T) {
	ctx := context.Background()
	s := openEmbedHealthStore(t, temporaryKeywordProvider{embedding.NewKeyword()})
	if s.nativeBuild == nil {
		t.Fatal("automatic selection must keep the native index ready")
	}
	check := func(want int) {
		t.Helper()
		h, err := ReadEmbeddingHealth(s.db)
		if err != nil || h.KeywordWrites != want || h.DegradedFacts != 0 ||
			s.unembeddedCount("shipping") != want || s.hasLiveVectors() {
			t.Fatalf("health=%+v missing=%d want=%d err=%v", h, s.unembeddedCount("shipping"), want, err)
		}
	}
	for i := 1; i <= 2; i++ {
		before := inspectionTxID(t, s)
		if err := s.Put(ctx, "shipping", "Keep the dispatch record."); err != nil {
			t.Fatal(err)
		}
		if delta := inspectionTxID(t, s) - before; delta != 1 {
			t.Fatalf("Put committed %d transactions", delta)
		}
		check(i)
	}
	before := inspectionTxID(t, s)
	if _, err := s.PutManyReturningFacts(ctx, "shipping", []WriteFact{
		{Text: "Check the invoice."}, {Text: "Keep the tracking number."},
	}); err != nil {
		t.Fatal(err)
	}
	if delta := inspectionTxID(t, s) - before; delta != 1 {
		t.Fatalf("batch committed %d transactions", delta)
	}
	if _, err := s.PutAlias(ctx, "shipping", "package", []string{"parcel"}); err != nil {
		t.Fatal(err)
	}
	check(4)

	// Force the agent registration to fail after the row and counter writes.
	if err := s.db.Update(func(tx *bolt.Tx) error {
		_, err := tx.Bucket(bucketAgents).CreateBucket([]byte("rollback"))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	before = inspectionTxID(t, s)
	if err := s.Put(ctx, "rollback", "Uncommitted content."); !errors.Is(err, bolt.ErrIncompatibleValue) {
		t.Fatalf("expected a rollback after writing the fact, got %v", err)
	}
	if inspectionTxID(t, s) != before || s.unembeddedCount("rollback") != 0 {
		t.Fatal("the aborted write changed the inventory or committed metadata")
	}
	check(4)
	if _, token := recallFallback(t, s, "shipping", "invoice", RecallOptions{}); token != "" {
		t.Fatalf("temporary keyword search reported %q", token)
	}

	for _, p := range []embedding.Provider{nil, embedding.NewKeyword()} {
		explicit := openEmbedHealthStore(t, p)
		if err := explicit.Put(ctx, "shipping", "Stored without semantic search."); err != nil {
			t.Fatal(err)
		}
		h, err := explicit.EmbeddingHealth()
		if err != nil || explicit.nativeBuild != nil || h.KeywordWrites != 0 || h.DegradedFacts != 0 {
			t.Fatalf("explicit keyword search: health=%+v err=%v", h, err)
		}
	}
}

func checkVectorInventory(t *testing.T, s *Store, ns string, want int, live bool) {
	t.Helper()
	c, err := s.embeddingCoverage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	with, total, err := s.CountEmbeddings()
	if err != nil || with != c.FactsWithVector || total != c.EligibleFacts ||
		(with > 0) != live || s.hasLiveVectors() != live || c.UnembeddedByNamespace[ns] != want ||
		s.unembeddedCount(ns) != want {
		t.Fatalf("coverage=%+v full=%d/%d missing=%d live=%v err=%v", c, with, total, s.unembeddedCount(ns), s.hasLiveVectors(), err)
	}
	h, err := s.EmbeddingHealth()
	if err != nil || h.VectorIndex == nil {
		t.Fatalf("health=%+v err=%v", h, err)
	}
	for _, group := range h.VectorIndex.Namespaces {
		if group.Namespace == ns {
			if group.Unembedded != want {
				t.Fatalf("namespace %q: health reports %d missing, want %d", ns, group.Unembedded, want)
			}
			return
		}
	}
	if want != 0 {
		t.Fatalf("namespace %q missing from index health", ns)
	}
}

func TestUnembeddedInventoryFollowsCanonicalRows(t *testing.T) {
	ctx := context.Background()
	const ns = "dispatch"
	provider := &switchableEmbedder{lengthEmbedder: lengthEmbedder{4}}
	provider.fail.Store(true)
	s := openEmbedHealthStore(t, provider)
	facts := seedNativeFacts(t, s, ns, 3)
	if _, err := s.PutAlias(ctx, ns, "parcel", []string{"package"}); err != nil {
		t.Fatal(err)
	}
	checkVectorInventory(t, s, ns, 3, false)
	if _, token := recallFallback(t, s, ns, "native", RecallOptions{}); token != vectorProviderUnavailable {
		t.Fatalf("provider outage reported %q", token)
	}
	provider.fail.Store(false)
	if result, token := recallFallback(t, s, ns, "native", RecallOptions{}); token != vectorIndexUnembedded || len(result.Receipts) != 3 {
		t.Fatalf("recovered provider: token=%q receipts=%d", token, len(result.Receipts))
	}
	if _, token := recallFallback(t, s, "other", "native", RecallOptions{}); token != "" {
		t.Fatalf("unrelated namespace reported %q", token)
	}
	if err := s.SetPinned(ns, true, facts[0]); err != nil {
		t.Fatal(err)
	}
	checkVectorInventory(t, s, ns, 3, false)
	if err := s.retireFact(ns, facts[0], SupersededByAgent, false); err != nil {
		t.Fatal(err)
	}
	checkVectorInventory(t, s, ns, 2, false)
	if err := s.Delete(ns, facts[1].ID); err != nil {
		t.Fatal(err)
	}
	checkVectorInventory(t, s, ns, 1, false)
	fresh, err := provider.Embed(ctx, facts[2].Text)
	if err != nil {
		t.Fatal(err)
	}
	repaired, err := s.patchFact(ns, facts[2].ID, func(f *Fact) error {
		f.Embedding = fresh
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	checkVectorInventory(t, s, ns, 0, true)
	if err := s.addToVector(ctx, ns, repaired); err != nil {
		t.Fatal(err)
	}
	if _, token := recallFallback(t, s, ns, "native", RecallOptions{}); token != "" {
		t.Fatalf("repaired namespace reported %q", token)
	}
	if err := s.Delete(ns, repaired.ID); err != nil {
		t.Fatal(err)
	}
	checkVectorInventory(t, s, ns, 0, false)
	h, err := ReadEmbeddingHealth(s.db)
	if err != nil || h.KeywordWrites != 0 || h.DegradedFacts != 3 {
		t.Fatalf("lifetime counts changed during maintenance: %+v, %v", h, err)
	}
}

func TestUnembeddedInventoryRestoresOldMarksAndJSON(t *testing.T) {
	dir := t.TempDir()
	s := openNativeTestStore(t, dir, 4, nil)
	const ns = "restore"
	seedNativeFacts(t, s, ns, 1)
	s.embedder = nil
	missing := seedNativeFacts(t, s, ns, 3)
	if err := s.retireFact(ns, missing[2], SupersededByAgent, false); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Update(func(tx *bolt.Tx) error {
		rows := tx.Bucket(bucketFacts).Bucket([]byte(ns))
		marks := tx.Bucket(bucketVectorMark).Bucket([]byte(ns))
		for i, fact := range missing {
			key := []byte(fact.ID)
			m := factRowMark(rows.Get(key), 0)
			if i != 0 {
				m = append(m, 0)
			}
			if err := marks.Put(key, m); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for _, binary := range []bool{true, false} {
		if !binary {
			dropNativeVectorBuckets(t, dir)
		}
		ro, err := Open(StoreConfig{DataDir: dir, ReadOnly: true, Embedder: lengthEmbedder{4}})
		if err != nil {
			t.Fatal(err)
		}
		checkVectorInventory(t, ro, ns, 2, true)
		if binary && ro.nativeBuild[ns].Fallbacks != 0 {
			t.Fatal("valid legacy marks unexpectedly required a full JSON fallback")
		}
		if err := ro.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestUnembeddedRecallKeepsVectorRankingAndPrecedence(t *testing.T) {
	ctx := context.Background()
	for _, indexed := range []bool{false, true} {
		s, err := Open(StoreConfig{DataDir: t.TempDir(), Embedder: lengthEmbedder{4}, CandidateRetrieval: indexed})
		if err != nil {
			t.Fatal(err)
		}
		s.embedder = nil
		seedNativeFacts(t, s, "agent", 1)
		if err := s.Put(ctx, SharedAgentID, "A shared record pending coverage."); err != nil {
			t.Fatal(err)
		}
		s.embedder = lengthEmbedder{6}
		seedNativeFacts(t, s, SharedAgentID, 1)
		s.embedder = lengthEmbedder{4}
		good, err := s.PutReturningFact(ctx, "agent", "A native result with a vector.")
		if err != nil {
			t.Fatal(err)
		}
		result, token := recallFallback(t, s, "agent", "native", RecallOptions{})
		if token != vectorIndexUnembedded {
			t.Fatalf("indexed=%v: got %q", indexed, token)
		}
		ranked := false
		for _, r := range result.Receipts {
			if r.Provenance.FactID == good.ID && r.Ranks.VectorRank > 0 {
				ranked = true
			}
		}
		if !ranked {
			t.Fatal("a missing embedding disabled the available vector")
		}
		if _, signal := recallFallback(t, s, SharedAgentID, "native", RecallOptions{}); signal != vectorIndexIncomplete {
			t.Fatalf("a coverage gap masked incompatible vector lengths: %q", signal)
		}
		_, merged, err := s.RecallAllVectorFallback(ctx, "agent", "native", 8)
		if err != nil || merged != vectorIndexIncomplete {
			t.Fatalf("merged signal=%q err=%v", merged, err)
		}
		rows, err := s.BatchRecallScoped(ctx, "agent", []string{"native", "fact"}, 8, false, nil)
		if err != nil || len(rows) != 2 {
			t.Fatalf("batch length=%d err=%v", len(rows), err)
		}
		for _, row := range rows {
			if row.Err != nil || row.Retrieval == nil || row.Retrieval.VectorFallback != vectorIndexUnembedded {
				t.Fatalf("batch row=%+v", row)
			}
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestUnembeddedInventorySurvivesMaintenanceAndReopen(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	const ns = "operations"
	s := openNativeTestStore(t, dir, 4, nil)
	defer func() { _ = s.Close() }()
	s.embedder = nil
	missing := seedNativeFacts(t, s, ns, 2)
	seedNativeFacts(t, s, "separate", 1)
	check := func(want int) {
		t.Helper()
		checkVectorInventory(t, s, ns, want, false)
		checkVectorInventory(t, s, "separate", 1, false)
	}
	check(2)
	s.touchFacts(missing)
	check(2)
	replacement, err := s.ReviseFactsWithOptions(ctx, ns, "Use the revised dispatch date.", WriteOptions{}, missing...)
	if err != nil {
		t.Fatal(err)
	}
	check(1)
	if err := s.Consolidate(ctx, ns, defaultTestCfg()); err != nil {
		t.Fatal(err)
	}
	check(1)
	// Advance the maintenance reference, independently of wall time.
	future := replacement.AccessedAt.Add(100 * time.Hour)
	if err := s.decayBatch(ctx, ns, []Fact{replacement}, future, 1); err != nil {
		t.Fatal(err)
	}
	check(1)
	if err := s.pruneFact(ns, replacement.ID, future, 1); err != nil {
		t.Fatal(err)
	}
	check(0)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openNativeTestStore(t, dir, 4, nil)
	check(0)
}
