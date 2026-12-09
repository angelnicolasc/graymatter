package memory

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	chromem "github.com/philippgille/chromem-go"
	bolt "go.etcd.io/bbolt"
)

var topicVocab = []string{"zebra", "harbor", "violin", "glacier", "copper", "lantern", "orchid", "falcon"}

// topicEmbedder gives each vocabulary word its own dimension, so a one-word
// query is closest to the facts that use that word. declared can differ from
// the real vector length, as with a model whose declared dimension is wrong.
type topicEmbedder struct {
	declared int
	length   int
	calls    atomic.Int32
}

func (e *topicEmbedder) size() int {
	if e.length != 0 {
		return e.length
	}
	return len(topicVocab)
}

func (e *topicEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	e.calls.Add(1)
	v := make([]float32, e.size())
	for _, w := range strings.Fields(strings.ToLower(text)) {
		for i, term := range topicVocab {
			if w == term {
				v[i]++
			}
		}
	}
	v[len(v)-1] += 0.01
	return v, nil
}

func (e *topicEmbedder) Dimensions() int {
	if e.declared != 0 {
		return e.declared
	}
	return e.size()
}
func (e *topicEmbedder) Name() string { return "topic-test" }

func openTopicStore(t *testing.T, dir string, e *topicEmbedder, readOnly bool) *Store {
	t.Helper()
	s, err := Open(StoreConfig{DataDir: dir, Embedder: e, DecayHalfLife: 720 * time.Hour, ReadOnly: readOnly})
	if err != nil {
		t.Fatalf("open %s: %v", dir, err)
	}
	return s
}

// seedTopicNamespace writes four distractors and a witness about "zebra". With
// revised set, it also revises one fact, so recall takes the eligible-query path.
func seedTopicNamespace(t *testing.T, s *Store, ns string, revised bool) Fact {
	t.Helper()
	ctx := context.Background()
	for _, text := range []string{"harbor violin notes", "glacier copper survey", "lantern orchid garden", "falcon harbor flight"} {
		if _, err := s.PutReturningFact(ctx, ns, text); err != nil {
			t.Fatal(err)
		}
	}
	if revised {
		old, err := s.PutReturningFact(ctx, ns, "copper lantern draft")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ReviseFactsWithOptions(ctx, ns, "copper lantern final", WriteOptions{}, old); err != nil {
			t.Fatal(err)
		}
	}
	witness, err := s.PutReturningFact(ctx, ns, "zebra crossing rules")
	if err != nil {
		t.Fatal(err)
	}
	return witness
}

func requireWitnessVectorRank(t *testing.T, s *Store, ns string, witness Fact) {
	t.Helper()
	res, err := s.RecallExplainWithOptions(context.Background(), ns, "zebra", 8, RecallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Retrieval != nil {
		t.Fatalf("%s: recall reported a degradation: %+v", ns, res.Retrieval)
	}
	for _, r := range res.Receipts {
		if r.Provenance.FactID == witness.ID {
			if r.Ranks.VectorRank != 1 {
				t.Fatalf("%s: witness vector rank = %d, want 1", ns, r.Ranks.VectorRank)
			}
			return
		}
	}
	t.Fatalf("%s: witness missing from recall: %+v", ns, res.Receipts)
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	src, err := os.Open(from)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := os.Create(to)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		t.Fatal(err)
	}
	if err := dst.Close(); err != nil {
		t.Fatal(err)
	}
}

// A cold copy of gray.db alone restores semantic search in both a
// revised and an unrevised namespace without calling the provider at open (#152).
func TestNativeIndexRestoredFromGrayDBAlone(t *testing.T) {
	src := t.TempDir()
	s := openTopicStore(t, src, &topicEmbedder{}, false)
	plain := seedTopicNamespace(t, s, "plain", false)
	revised := seedTopicNamespace(t, s, "revised", true)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	copyFile(t, filepath.Join(src, "gray.db"), filepath.Join(dst, "gray.db"))

	e := &topicEmbedder{}
	s = openTopicStore(t, dst, e, false)
	defer s.Close()
	if n := e.calls.Load(); n != 0 {
		t.Fatalf("open called Embed %d times", n)
	}
	requireWitnessVectorRank(t, s, "plain", plain)
	requireWitnessVectorRank(t, s, "revised", revised)
}

// A backup restored with RestoreLineageBackup also supports semantic search.
func TestNativeIndexRestoredFromBackup(t *testing.T) {
	src := t.TempDir()
	s := openTopicStore(t, src, &topicEmbedder{}, false)
	plain := seedTopicNamespace(t, s, "plain", false)
	revised := seedTopicNamespace(t, s, "revised", true)
	var image bytes.Buffer
	if err := s.Backup(context.Background(), &image); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	if err := RestoreLineageBackup(context.Background(), &image, filepath.Join(dst, "gray.db")); err != nil {
		t.Fatal(err)
	}
	e := &topicEmbedder{}
	s = openTopicStore(t, dst, e, false)
	defer s.Close()
	if n := e.calls.Load(); n != 0 {
		t.Fatalf("open called Embed %d times", n)
	}
	requireWitnessVectorRank(t, s, "plain", plain)
	requireWitnessVectorRank(t, s, "revised", revised)
}

// The first two IDs share the four-byte SHA-256 prefix used for legacy
// index filenames. Both and a control ID must remain searchable on reopen.
func TestNativeIndexKeepsCollidingIDsAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	s := openNativeTestStore(t, dir, 4, nil)
	ids := []string{"01M9E2B0000000000000003N9D", "01M9E2B0000000000000003YEN", "01M9E2B0000000000000003YEP"}
	if err := s.db.Update(func(tx *bolt.Tx) error {
		rows, err := tx.Bucket(bucketFacts).CreateBucketIfNotExists([]byte("collision"))
		if err != nil {
			return err
		}
		for i, id := range ids {
			f := newFact("collision", fmt.Sprintf("pair member %d", i), []float32{1, float32(i), 0, 1}, time.Now())
			f.ID = id
			if err := s.writeFactRowTx(tx, rows, "collision", f); err != nil {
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
	s = openNativeTestStore(t, dir, 4, nil)
	defer s.Close()
	got := indexedIDs(t, s, "collision", 4)
	for _, id := range ids {
		if !got[id] {
			t.Fatalf("%s lost across reopen: %v", id, got)
		}
	}
}

type dirEntryState struct {
	size int64
	mod  time.Time
}

func snapshotTree(t *testing.T, dir string) map[string]dirEntryState {
	t.Helper()
	out := map[string]dirEntryState{}
	if err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		out[rel] = dirEntryState{size: info.Size(), mod: info.ModTime()}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// A read-only open builds the index and creates, renames or changes no file.
func TestNativeIndexReadOnlyOpenBuildsWithoutWriting(t *testing.T) {
	dir := t.TempDir()
	s := openTopicStore(t, dir, &topicEmbedder{}, false)
	witness := seedTopicNamespace(t, s, "plain", false)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	before := snapshotTree(t, dir)
	s = openTopicStore(t, dir, &topicEmbedder{}, true)
	if !s.IsReadOnly() {
		t.Fatal("store is not read-only")
	}
	requireWitnessVectorRank(t, s, "plain", witness)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	after := snapshotTree(t, dir)
	if len(after) != len(before) {
		t.Fatalf("read-only open changed the tree: %v -> %v", before, after)
	}
	for name, b := range before {
		if a, ok := after[name]; !ok || a.size != b.size || !a.mod.Equal(b.mod) {
			t.Fatalf("read-only open changed %s: %+v -> %+v", name, b, a)
		}
	}
}

// On the same vectors the native index returns the same top 16, in the
// same order, as a persistent chromem index ordered by similarity then ID.
func TestNativeIndexMatchesPersistentChromemTop16(t *testing.T) {
	rng := rand.New(rand.NewSource(152))
	ctx := context.Background()
	persistent, err := chromem.NewPersistentDB(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	col, err := persistent.GetOrCreateCollection("parity", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	native := newMemoryVectorStore()
	for i := 0; i < 64; i++ {
		v := make([]float32, 8)
		for j := range v {
			v[j] = float32(rng.Intn(5))
		}
		v[0]++ // never the zero vector
		id := fmt.Sprintf("fact-%02d", i)
		if err := col.AddDocument(ctx, chromem.Document{ID: id, Embedding: append([]float32(nil), v...)}); err != nil {
			t.Fatal(err)
		}
		if err := native.AddDocument(ctx, "parity", id, "", v, nil); err != nil {
			t.Fatal(err)
		}
	}
	query := []float32{1, 2, 0, 1, 3, 0, 1, 1}
	raw, err := col.QueryEmbedding(ctx, query, col.Count(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	sort.SliceStable(raw, func(i, j int) bool {
		if raw[i].Similarity != raw[j].Similarity {
			return raw[i].Similarity > raw[j].Similarity
		}
		return raw[i].ID < raw[j].ID
	})
	got, err := native.Query(ctx, "parity", query, 16)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 16 {
		t.Fatalf("native top-16 has %d results", len(got))
	}
	for i := range got {
		if got[i].ID != raw[i].ID || got[i].Similarity != raw[i].Similarity {
			t.Fatalf("rank %d: native %s/%g, persistent %s/%g", i+1, got[i].ID, got[i].Similarity, raw[i].ID, raw[i].Similarity)
		}
	}
}

// The index holds exactly the eligible facts. Aliases and facts without
// an embedding stay out, a rolled-back retirement leaves the index alone, and
// the group size matches a full count.
func TestNativeIndexHoldsExactlyTheEligibleFacts(t *testing.T) {
	dir := t.TempDir()
	s := openNativeTestStore(t, dir, 4, nil)
	defer s.Close()
	ctx := context.Background()
	facts := seedNativeFacts(t, s, "exact", 5)
	alias, err := s.PutAlias(ctx, "exact", "fact", []string{"entry", "record"})
	if err != nil {
		t.Fatal(err)
	}
	bare := newFact("exact", "no embedding here", nil, time.Now())
	if err := s.db.Update(func(tx *bolt.Tx) error {
		return s.writeFactRowTx(tx, tx.Bucket(bucketFacts).Bucket([]byte("exact")), "exact", bare)
	}); err != nil {
		t.Fatal(err)
	}

	// A retirement whose transaction rolls back must not leave the index.
	rolledBack := errors.New("roll back")
	retired := facts[0]
	retired.SupersededBy = SupersededByAgent
	if err := s.db.Update(func(tx *bolt.Tx) error {
		if err := s.writeFactRowTx(tx, tx.Bucket(bucketFacts).Bucket([]byte("exact")), "exact", retired); err != nil {
			return err
		}
		return rolledBack
	}); !errors.Is(err, rolledBack) {
		t.Fatalf("rollback fixture: %v", err)
	}

	got := indexedIDs(t, s, "exact", 4)
	for _, f := range facts {
		if !got[f.ID] {
			t.Fatalf("eligible fact %s missing from the index", f.ID)
		}
	}
	if got[alias.ID] || got[bare.ID] || len(got) != len(facts) {
		t.Fatalf("index holds ineligible facts: %v", got)
	}
	for _, id := range []string{alias.ID, bare.ID} {
		if vec, mark, row := readNativeEntries(t, s, "exact", id); vec != nil || !factRowMarkMatches(mark, row) {
			t.Fatalf("ineligible fact %s: binary entry %v, mark current %v", id, vec != nil, factRowMarkMatches(mark, row))
		}
	}
	if sizes := nativeIndex(t, s).groupSizes("exact"); sizes[4] != len(facts) || len(sizes) != 1 {
		t.Fatalf("group sizes = %v, want {4: %d}", sizes, len(facts))
	}
}

// After every kind of write, the binary vectors match the JSON bit for
// bit, the ineligible facts have none, removed rows leave no mark, and the
// next build reads no JSON.
func TestNativeBinaryVectorsFollowEveryWritePath(t *testing.T) {
	dir := t.TempDir()
	open := func(dims int) *Store {
		s, err := Open(StoreConfig{DataDir: dir, Embedder: lengthEmbedder{dims}, DecayHalfLife: 720 * time.Hour,
			StrictWrite: true, CandidateRetrieval: true})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	ctx := context.Background()
	const ns = "paths"
	s := open(4)
	facts := seedNativeFacts(t, s, ns, 6)
	if _, err := s.PutManyReturningFacts(ctx, ns, []WriteFact{{Text: "batch one"}, {Text: "batch two"}}); err != nil {
		t.Fatal(err)
	}
	retired := facts[0]
	retired.SupersededBy = SupersededByAgent
	if err := s.UpdateFact(ns, retired); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReviseFactsWithOptions(ctx, ns, "revised text", WriteOptions{}, facts[1]); err != nil {
		t.Fatal(err)
	}
	s.touchFacts([]Fact{facts[2]})
	if _, err := s.patchFact(ns, facts[3].ID, func(f *Fact) error { f.Pinned = true; return nil }); err != nil {
		t.Fatal(err)
	}
	live, err := s.List(ns)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.decayBatch(ctx, ns, live, time.Now().Add(30*24*time.Hour), math.Log(2)/720); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ns, facts[4].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutAlias(ctx, ns, "batch", []string{"group", "lot"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	requireBinaryMatchesJSON := func(dims int) {
		t.Helper()
		s := open(dims)
		defer s.Close()
		st := s.nativeBuild[ns]
		if st == nil || st.Fallbacks != 0 || st.Undecodable != 0 || st.IdentityMismatch != 0 {
			t.Fatalf("build after writes read JSON: %+v", st)
		}
		if err := s.db.View(func(tx *bolt.Tx) error {
			rows := tx.Bucket(bucketFacts).Bucket([]byte(ns))
			vec, mark, _ := nativeVectorBuckets(tx, []byte(ns), false)
			if rows.Stats().KeyN != mark.Stats().KeyN {
				t.Fatalf("%d rows, %d marks", rows.Stats().KeyN, mark.Stats().KeyN)
			}
			if raw := rows.Get([]byte(facts[4].ID)); raw != nil || mark.Get([]byte(facts[4].ID)) != nil || vec.Get([]byte(facts[4].ID)) != nil {
				t.Fatal("deletion left a row, a mark or a vector")
			}
			return rows.ForEach(func(id, raw []byte) error {
				f, err := unmarshalFact(raw)
				if err != nil {
					return err
				}
				if !factRowMarkMatches(mark.Get(id), raw) {
					t.Fatalf("%s: stale mark", id)
				}
				enc := vec.Get(id)
				if indexEligible(f, ns, id) {
					if !bytes.Equal(enc, encodeVector(f.Embedding)) || len(f.Embedding) != dims {
						t.Fatalf("%s: binary vector differs from the JSON", id)
					}
				} else if enc != nil {
					t.Fatalf("%s: ineligible fact (retired %v, alias %v) has a binary vector", id, f.IsSuperseded(), f.IsAlias())
				}
				return nil
			})
		}); err != nil {
			t.Fatal(err)
		}
	}
	requireBinaryMatchesJSON(4)

	// A provider switch re-embeds every live fact through patchFact; the
	// binary vectors follow and the next build still reads no JSON.
	s = open(6)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	requireBinaryMatchesJSON(6)
}
