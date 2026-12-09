package memory

import (
	"testing"

	"github.com/angelnicolasc/graymatter/pkg/embedding"
	bolt "go.etcd.io/bbolt"
)

type lazyDimensions struct{ lengthEmbedder }

func (lazyDimensions) Dimensions() int { return 0 }

func TestNativeOpenRequiresEmbeddingProvider(t *testing.T) {
	for _, tc := range []struct {
		name     string
		provider embedding.Provider
		build    bool
	}{
		{"absent", nil, false},
		{"keyword", embedding.NewKeyword(), false},
		{"unknown dimensions", lazyDimensions{lengthEmbedder{4}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			s := openNativeTestStore(t, dir, 4, nil)
			fact := seedNativeFacts(t, s, "archive", 1)[0]
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			dropNativeVectorBuckets(t, dir)
			var migrated, built bool
			s, err := Open(StoreConfig{DataDir: dir, Embedder: tc.provider, StrictWrite: true,
				OnOpenProgress: func(p OpenProgress) error {
					migrated = migrated || p.Phase == "migrating"
					built = built || p.Phase == "building"
					return nil
				}})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if migrated != tc.build || built != tc.build || indexedIDs(t, s, "archive", 4)[fact.ID] != tc.build {
				t.Fatalf("migration=%v build=%v, want both %v", migrated, built, tc.build)
			}
			if err := s.db.View(func(tx *bolt.Tx) error {
				for _, name := range [][]byte{bucketVectorBin, bucketVectorMark} {
					if (tx.Bucket(name) != nil) != tc.build {
						t.Errorf("unexpected migration state for %q", name)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
