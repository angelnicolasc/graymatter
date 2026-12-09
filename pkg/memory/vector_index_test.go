package memory

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

// lengthEmbedder returns a deterministic vector whose length is fixed per
// instance, so tests can build namespaces with more than one vector length.
type lengthEmbedder struct{ dims int }

func (e lengthEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	v := make([]float32, e.dims)
	for i := range v {
		v[i] = float32(len(text)%7+i+1) / 10
	}
	return v, nil
}
func (e lengthEmbedder) Dimensions() int { return e.dims }
func (e lengthEmbedder) Name() string    { return fmt.Sprintf("length-test-%d", e.dims) }

func openNativeTestStore(t *testing.T, dir string, dims int, progress func(OpenProgress) error) *Store {
	t.Helper()
	s, err := Open(StoreConfig{
		DataDir: dir, Embedder: lengthEmbedder{dims}, DecayHalfLife: 720 * time.Hour,
		StrictWrite: true, OnOpenProgress: progress,
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return s
}

func seedNativeFacts(t *testing.T, s *Store, ns string, n int) []Fact {
	t.Helper()
	out := make([]Fact, 0, n)
	for i := 0; i < n; i++ {
		f, err := s.PutReturningFact(context.Background(), ns, fmt.Sprintf("native fact number %d", i))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, f)
	}
	return out
}

// dropNativeVectorBuckets turns the store into what 0.21.0 left behind: fact
// rows with embeddings and no binary vectors or marks.
func dropNativeVectorBuckets(t *testing.T, dir string) {
	t.Helper()
	db := openTestBolt(t, dir)
	if err := db.Update(func(tx *bolt.Tx) error {
		for _, name := range [][]byte{bucketVectorBin, bucketVectorMark} {
			if tx.Bucket(name) != nil {
				if err := tx.DeleteBucket(name); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func nativeIndex(t *testing.T, s *Store) *chromemVectorStore {
	t.Helper()
	idx, ok := s.vectors.(*chromemVectorStore)
	if !ok {
		t.Fatalf("native index not in use: %T", s.vectors)
	}
	return idx
}

func indexedIDs(t *testing.T, s *Store, ns string, dims int) map[string]bool {
	t.Helper()
	q := make([]float32, dims)
	for i := range q {
		q[i] = 1
	}
	res, err := nativeIndex(t, s).Query(context.Background(), ns, q, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, r := range res {
		out[r.ID] = true
	}
	return out
}

func TestNativeIndexBuildsFromBinaryVectorsAfterReopen(t *testing.T) {
	dir := t.TempDir()
	s := openNativeTestStore(t, dir, 4, nil)
	facts := seedNativeFacts(t, s, "build", 12)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openNativeTestStore(t, dir, 4, nil)
	defer s.Close()
	st := s.nativeBuild["build"]
	if st == nil || st.Facts != 12 || st.Added != 12 || st.Fallbacks != 0 {
		t.Fatalf("build stats = %+v", st)
	}
	if s.nativeMigration.Missing != 0 {
		t.Fatalf("a store written by this binary needed migration: %+v", s.nativeMigration)
	}
	got := indexedIDs(t, s, "build", 4)
	for _, f := range facts {
		if !got[f.ID] {
			t.Fatalf("fact %s missing from the rebuilt index", f.ID)
		}
	}
}

func TestNativeMigrationRunsInBatchesAndReportsProgress(t *testing.T) {
	old := nativeMigrationBatch
	nativeMigrationBatch = 3
	defer func() { nativeMigrationBatch = old }()

	dir := t.TempDir()
	s := openNativeTestStore(t, dir, 4, nil)
	facts := seedNativeFacts(t, s, "migrate", 10)
	retired := facts[0]
	retired.SupersededBy = SupersededByAgent
	if err := s.UpdateFact("migrate", retired); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	dropNativeVectorBuckets(t, dir)

	var seen []OpenProgress
	s = openNativeTestStore(t, dir, 4, func(p OpenProgress) error {
		if p.Phase == "migrating" {
			seen = append(seen, p)
		}
		return nil
	})
	defer s.Close()
	if s.nativeMigration.Missing != 10 || s.nativeMigration.Migrated != 10 || s.nativeMigration.Skipped != "" {
		t.Fatalf("migration report = %+v", s.nativeMigration)
	}
	want := []int{0, 3, 6, 9, 10}
	if len(seen) != len(want) {
		t.Fatalf("progress = %+v", seen)
	}
	for i, p := range seen {
		if p.Done != want[i] || p.Total != 10 || p.Resumed {
			t.Fatalf("progress[%d] = %+v", i, p)
		}
	}
	st := s.nativeBuild["migrate"]
	if st == nil || st.Fallbacks != 0 || st.Added != 9 || st.Ineligible != 1 {
		t.Fatalf("build after migration = %+v", st)
	}
	if got := indexedIDs(t, s, "migrate", 4); got[retired.ID] || len(got) != 9 {
		t.Fatalf("index after migration = %v", got)
	}
}

func TestNativeMigrationResumesAfterAbort(t *testing.T) {
	old := nativeMigrationBatch
	nativeMigrationBatch = 4
	defer func() { nativeMigrationBatch = old }()

	dir := t.TempDir()
	s := openNativeTestStore(t, dir, 4, nil)
	seedNativeFacts(t, s, "resume", 10)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	dropNativeVectorBuckets(t, dir)

	stop := errors.New("stop requested")
	_, err := Open(StoreConfig{DataDir: dir, Embedder: lengthEmbedder{4}, StrictWrite: true,
		OnOpenProgress: func(p OpenProgress) error {
			if p.Phase == "migrating" && p.Done >= 4 {
				return stop
			}
			return nil
		}})
	if !errors.Is(err, ErrOpenAborted) || !errors.Is(err, stop) {
		t.Fatalf("abort = %v", err)
	}

	var first OpenProgress
	s = openNativeTestStore(t, dir, 4, func(p OpenProgress) error {
		if p.Phase == "migrating" && first.Phase == "" {
			first = p
		}
		return nil
	})
	defer s.Close()
	if !first.Resumed || first.Total != 6 {
		t.Fatalf("resumed progress = %+v", first)
	}
	if s.nativeMigration.Migrated != 6 || s.nativeBuild["resume"].Fallbacks != 0 {
		t.Fatalf("resume = %+v %+v", s.nativeMigration, s.nativeBuild["resume"])
	}
}

func TestNativeMigrationSkipsWithoutFreeSpace(t *testing.T) {
	for _, tc := range []struct {
		name   string
		free   func(string) (uint64, error)
		reason string
	}{
		{"short", func(string) (uint64, error) { return 1024, nil }, "disk_space"},
		{"unknown", func(string) (uint64, error) { return 0, errors.New("statfs failed") }, "disk_space_unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := diskFree
			diskFree = tc.free
			defer func() { diskFree = old }()

			dir := t.TempDir()
			s := openNativeTestStore(t, dir, 4, nil)
			facts := seedNativeFacts(t, s, "space", 5)
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			dropNativeVectorBuckets(t, dir)
			s = openNativeTestStore(t, dir, 4, nil)
			defer s.Close()
			if s.nativeMigration.Skipped != tc.reason || s.nativeMigration.Migrated != 0 || s.nativeMigration.Missing != 5 {
				t.Fatalf("report = %+v", s.nativeMigration)
			}
			st := s.nativeBuild["space"]
			if st.Fallbacks != 5 || st.Added != 5 {
				t.Fatalf("JSON fallback build = %+v", st)
			}
			if got := indexedIDs(t, s, "space", 4); len(got) != len(facts) {
				t.Fatalf("index without migration = %v", got)
			}
		})
	}
}

func TestBoltMmapSizeMatchesBbolt(t *testing.T) {
	for _, tc := range []struct{ in, want uint64 }{
		{0, 1 << 15}, {1 << 15, 1 << 15}, {1<<15 + 1, 1 << 16},
		{600 << 20, 1 << 30}, {1 << 30, 1 << 30}, {1<<30 + 1, 2 << 30}, {5<<30 + 7, 6 << 30},
	} {
		if got := boltMmapSize(tc.in); got != tc.want {
			t.Fatalf("boltMmapSize(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func readNativeEntries(t *testing.T, s *Store, ns, id string) (vec, mark, row []byte) {
	t.Helper()
	if err := s.db.View(func(tx *bolt.Tx) error {
		v, m, _ := nativeVectorBuckets(tx, []byte(ns), false)
		if v != nil {
			vec = append([]byte(nil), v.Get([]byte(id))...)
		}
		if m != nil {
			mark = append([]byte(nil), m.Get([]byte(id))...)
		}
		if rows := tx.Bucket(bucketFacts).Bucket([]byte(ns)); rows != nil {
			row = append([]byte(nil), rows.Get([]byte(id))...)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return vec, mark, row
}

func TestWriteFactRowKeepsBinaryVectorAndIndexInStep(t *testing.T) {
	dir := t.TempDir()
	s := openNativeTestStore(t, dir, 4, nil)
	defer s.Close()
	facts := seedNativeFacts(t, s, "step", 3)

	vec, mark, row := readNativeEntries(t, s, "step", facts[0].ID)
	if !bytes.Equal(vec, encodeVector(facts[0].Embedding)) || !factRowMarkMatches(mark, row) {
		t.Fatal("Put did not write the binary vector and a matching mark")
	}

	// An access rewrite changes the row, so the mark follows it.
	s.touchFacts([]Fact{facts[0]})
	vec2, mark2, row2 := readNativeEntries(t, s, "step", facts[0].ID)
	if bytes.Equal(row, row2) || !factRowMarkMatches(mark2, row2) || !bytes.Equal(vec, vec2) {
		t.Fatal("access rewrite left a stale mark or changed the vector")
	}

	// Retirement removes the vector entry and the in-memory document.
	retired := facts[1]
	retired.SupersededBy = SupersededByAgent
	if err := s.UpdateFact("step", retired); err != nil {
		t.Fatal(err)
	}
	vec3, mark3, row3 := readNativeEntries(t, s, "step", retired.ID)
	if vec3 != nil || !factRowMarkMatches(mark3, row3) {
		t.Fatal("retirement kept a binary vector or left a stale mark")
	}
	if indexedIDs(t, s, "step", 4)[retired.ID] {
		t.Fatal("retired fact still in the in-memory index")
	}

	// Delete removes everything.
	if err := s.Delete("step", facts[2].ID); err != nil {
		t.Fatal(err)
	}
	vec4, mark4, row4 := readNativeEntries(t, s, "step", facts[2].ID)
	if vec4 != nil || mark4 != nil || row4 != nil {
		t.Fatal("delete left a binary vector or a mark")
	}
	if indexedIDs(t, s, "step", 4)[facts[2].ID] {
		t.Fatal("in-memory index still contains the removed ID")
	}
}

func TestNativeBuildIgnoresRowsChangedBehindTheWritePath(t *testing.T) {
	dir := t.TempDir()
	s := openNativeTestStore(t, dir, 4, nil)
	facts := seedNativeFacts(t, s, "bypass", 2)
	retired := facts[0]
	retired.SupersededBy = SupersededByAgent
	data, err := retired.marshal()
	if err != nil {
		t.Fatal(err)
	}
	// A raw write keeps the old binary vector but invalidates the mark.
	if err := s.DB().Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketFacts).Bucket([]byte("bypass")).Put([]byte(retired.ID), data)
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(StoreConfig{DataDir: dir, Embedder: lengthEmbedder{4}, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	st := s.nativeBuild["bypass"]
	if st.Fallbacks != 1 || st.Ineligible != 1 || st.Added != 1 {
		t.Fatalf("build stats = %+v", st)
	}
	if indexedIDs(t, s, "bypass", 4)[retired.ID] {
		t.Fatal("a row retired behind the write path entered the index")
	}
}

func TestNativeIndexGroupsByLength(t *testing.T) {
	idx := newMemoryVectorStore()
	ctx := context.Background()
	if err := idx.AddDocument(ctx, "ns", "a", "", []float32{1, 0}, nil); err != nil {
		t.Fatal(err)
	}
	if err := idx.AddDocument(ctx, "ns", "b", "", []float32{1, 0, 0}, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := idx.Query(ctx, "ns", []float32{1, 0, 0}, 5); err != nil || len(got) != 1 || got[0].ID != "b" {
		t.Fatalf("length-3 query = %+v, %v", got, err)
	}
	if got, err := idx.Query(ctx, "ns", []float32{1, 0, 0, 0}, 5); err != nil || len(got) != 0 {
		t.Fatalf("query with no group of its length = %+v, %v", got, err)
	}
	// An upsert with another length moves the ID out of its old group.
	if err := idx.AddDocument(ctx, "ns", "a", "", []float32{0, 1, 0}, nil); err != nil {
		t.Fatal(err)
	}
	sizes := idx.groupSizes("ns")
	if sizes[2] != 0 || sizes[3] != 2 {
		t.Fatalf("group sizes after a cross-length upsert = %v", sizes)
	}
}

func TestAddToVectorSkipsFactRetiredBeforeTheAdd(t *testing.T) {
	dir := t.TempDir()
	s := openNativeTestStore(t, dir, 4, nil)
	defer s.Close()
	f := seedNativeFacts(t, s, "late", 1)[0]
	retired := f
	retired.SupersededBy = SupersededByAgent
	if err := s.UpdateFact("late", retired); err != nil {
		t.Fatal(err)
	}
	// A reconciliation that read the fact before the retirement lands now.
	if err := s.addToVector(context.Background(), "late", f); err != nil {
		t.Fatal(err)
	}
	if indexedIDs(t, s, "late", 4)[f.ID] {
		t.Fatal("deferred add re-inserted a retired fact")
	}
}

func TestAddToVectorAndRetirementRaceLeavesIndexCorrect(t *testing.T) {
	dir := t.TempDir()
	s := openNativeTestStore(t, dir, 4, nil)
	defer s.Close()
	facts := seedNativeFacts(t, s, "race", 40)
	var wg sync.WaitGroup
	for i, f := range facts {
		wg.Add(2)
		go func(f Fact) {
			defer wg.Done()
			_ = s.addToVector(context.Background(), "race", f)
		}(f)
		go func(i int, f Fact) {
			defer wg.Done()
			if i%2 == 0 {
				f.SupersededBy = SupersededByAgent
				_ = s.UpdateFact("race", f)
			}
		}(i, f)
	}
	wg.Wait()
	got := indexedIDs(t, s, "race", 4)
	for i, f := range facts {
		if want := i%2 != 0; got[f.ID] != want {
			t.Fatalf("fact %d indexed=%v, want %v", i, got[f.ID], want)
		}
	}
}

func TestNativeMigrationWriteFailureFallsBackToJSON(t *testing.T) {
	oldBatch := nativeMigrationBatch
	nativeMigrationBatch = 4
	writes := 0
	nativeMigrationWriteHook = func() error {
		writes++
		if writes == 6 {
			return errors.New("no space left on device")
		}
		return nil
	}
	defer func() { nativeMigrationBatch = oldBatch; nativeMigrationWriteHook = nil }()

	dir := t.TempDir()
	s := openNativeTestStore(t, dir, 4, nil)
	seedNativeFacts(t, s, "full", 10)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	dropNativeVectorBuckets(t, dir)
	s = openNativeTestStore(t, dir, 4, nil)
	// The first batch of 4 committed; the second failed on its second row and
	// rolled back whole. Open still succeeds and builds the rest from JSON.
	if s.nativeMigration.Skipped != "error" || s.nativeMigration.Migrated != 4 {
		t.Fatalf("report = %+v", s.nativeMigration)
	}
	st := s.nativeBuild["full"]
	if st.Added != 10 || st.Fallbacks != 6 {
		t.Fatalf("build = %+v", st)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// The same process does not retry; the next writable open resumes.
	nativeMigrationWriteHook = nil
	s = openNativeTestStore(t, dir, 4, nil)
	defer s.Close()
	if s.nativeMigration.Missing != 6 || s.nativeMigration.Migrated != 6 || s.nativeBuild["full"].Fallbacks != 0 {
		t.Fatalf("resume after failure = %+v %+v", s.nativeMigration, s.nativeBuild["full"])
	}
}
