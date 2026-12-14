package memory

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/angelnicolasc/graymatter/internal/testhook"
	bolt "go.etcd.io/bbolt"
)

func TestSubjectViewScansOnceAcrossOpenAndSearch(t *testing.T) {
	for _, tc := range []struct {
		name     string
		deferred bool
		atOpen   int64
	}{
		{"preload", false, 1},
		{"defer with external write", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := StoreConfig{DataDir: t.TempDir(), CandidateRetrieval: true}
			seed, err := Open(cfg)
			if err != nil {
				t.Fatal(err)
			}
			fact := putSubject(t, seed, "routing", "routing policy").Fact
			if tc.deferred {
				if err := seed.Put(context.Background(), "unrelated", "another namespace"); err != nil {
					t.Fatal(err)
				}
			}
			if err := seed.Close(); err != nil {
				t.Fatal(err)
			}

			count, stop := testhook.CountCanonicalFacts()
			defer stop()
			cfg.DeferSubjectViews = tc.deferred
			s, err := Open(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if n := count(); n != tc.atOpen {
				t.Fatalf("scans at open = %d, want %d", n, tc.atOpen)
			}
			if tc.deferred {
				if err := s.DB().Update(func(*bolt.Tx) error { return nil }); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				got, err := s.SearchScoped(context.Background(), subjectNS, []string{"routing"}, 1, false, RecallOptions{})
				if err != nil || len(got.Facts) != 1 || got.Facts[0].ID != fact.ID ||
					got.Facts[0].ShortID == "" || len(got.Facts[0].Subjects) != 1 || got.Facts[0].Subjects[0].Name != "routing" {
					t.Fatalf("search = %+v, %v", got, err)
				}
				if n := count(); n != 1 {
					t.Fatalf("scans after search = %d, want 1", n)
				}
			}
		})
	}
}

func TestDeferredSubjectViewPreservesUncachedErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		bucket []byte
		row    string
	}{
		{"malformed fact", bucketFacts, "{"},
		{"wrong ID", bucketFacts, `{"id":"other","agent_id":"subjects-test"}`},
		{"wrong namespace", bucketFacts, `{"id":"bad","agent_id":"other"}`},
		{"invalid subject head", bucketSubjectHeads, "{}"},
		{"malformed evidence", bucketEvidenceSnapshots, "{"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := StoreConfig{DataDir: t.TempDir()}
			s, err := Open(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Put(context.Background(), subjectNS, "routing policy"); err != nil {
				t.Fatal(err)
			}
			// A raw transaction invalidates the cached view, forcing a fresh
			// validation on the reference search.
			if err := s.DB().Update(func(tx *bolt.Tx) error {
				rows, err := evidenceNamespace(tx, tc.bucket, subjectNS, true)
				if err != nil {
					return err
				}
				return rows.Put([]byte("bad"), []byte(tc.row))
			}); err != nil {
				t.Fatal(err)
			}
			search := func(s *Store) error {
				_, err := s.SearchScoped(context.Background(), subjectNS, []string{"routing"}, 1, false, RecallOptions{})
				return err
			}
			want := search(s)
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			if want == nil {
				t.Fatal("uncached search accepted a damaged row")
			}
			cfg.DeferSubjectViews = true
			reopened, err := Open(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			if got := search(reopened); got == nil || reflect.TypeOf(got) != reflect.TypeOf(want) || got.Error() != want.Error() ||
				errors.Is(got, ErrFactChanged) != errors.Is(want, ErrFactChanged) {
				t.Fatalf("first search error = %T %v, want %T %v", got, got, want, want)
			}
		})
	}
}

func TestDeferredSubjectViewReportsTransactionFailure(t *testing.T) {
	for _, indexed := range []bool{false, true} {
		s, err := Open(StoreConfig{DataDir: t.TempDir(), DeferSubjectViews: true, CandidateRetrieval: indexed})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		_, err = s.Recall(context.Background(), subjectNS, "routing", 1)
		if !errors.Is(err, bolt.ErrDatabaseNotOpen) || !strings.Contains(err.Error(), "verify subject read views") {
			t.Fatalf("indexed=%t: unexpected read error: %v", indexed, err)
		}
	}
}
