package memory

import (
	"context"
	"testing"

	"github.com/angelnicolasc/graymatter/pkg/embedding"
	bolt "go.etcd.io/bbolt"
)

func TestEmptyStoreModelAfterAutomaticAdoption(t *testing.T) {
	for _, when := range []string{"immediate", "retry", "rollback"} {
		t.Run(when, func(t *testing.T) {
			f, dir := newFamilyFixture(t), t.TempDir()
			s := openFamilyStore(t, f.config(dir, embedding.ModeOpenAI))
			first, err := s.PutReturningFact(context.Background(), "sample", "Shipping by road.")
			if err != nil || len(first.Embedding) == 0 {
				t.Fatal("missing original vector")
			}
			if err := s.Delete("sample", first.ID); err != nil {
				t.Fatal(err)
			}
			old := familyRecord(t, s)
			if old.family != "openai" || old.model == "" {
				t.Fatal("missing historical identity")
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}

			f.cfg.OpenAIAPIKey, f.cfg.VoyageAPIKey = "", ""
			f.online.Store(when == "immediate")
			cfg := f.config(dir, embedding.ModeAuto)
			s = openFamilyStore(t, cfg)
			auto := cfg.Embedder.(*embedding.Automatic)
			if when != "immediate" {
				if !auto.NeedsRetry() || auto.Family() != "" || familyRecord(t, s) != old {
					t.Fatal("an offline open changed the recorded provider")
				}
				f.online.Store(true)
				if when == "rollback" {
					// Fail deletion of the last stale key after the tentative
					// model reset, then remove the obstruction and try again.
					if err := s.db.Update(func(tx *bolt.Tx) error {
						_, err := tx.Bucket(bucketMeta).CreateBucket(targetModelKey)
						return err
					}); err != nil {
						t.Fatal(err)
					}
					if err := s.retryAutomatic(context.Background(), auto); err == nil || !auto.NeedsRetry() ||
						auto.Family() != "" || s.model.get() != old.model || familyRecord(t, s) != old {
						t.Fatal("a failed adoption published a new provider or cleared the model")
					}
					if err := s.db.Update(func(tx *bolt.Tx) error {
						return tx.Bucket(bucketMeta).DeleteBucket(targetModelKey)
					}); err != nil {
						t.Fatal(err)
					}
				}
				if err := s.retryAutomatic(context.Background(), auto); err != nil {
					t.Fatal(err)
				}
			}
			if auto.Family() != "ollama" || s.model.get() != "" || familyRecord(t, s) != (providerRecord{dims: 768}) {
				t.Fatal("automatic adoption retained a model with no live vectors")
			}
			if err := s.Put(context.Background(), "sample", "Shipping by rail."); err != nil {
				t.Fatal(err)
			}
			for pass := range 2 {
				if pass == 1 {
					s = openFamilyStore(t, f.config(dir, embedding.ModeAuto))
				}
				r := familyRecord(t, s)
				if r.family != "ollama" || r.origin != "default" || r.model != "ollama:sample-large" || r.model != s.model.get() {
					t.Fatal("wrong model for the first new vector")
				}
				if _, fallback := recallFallback(t, s, "sample", "shipping", RecallOptions{}); fallback != "" {
					t.Fatalf("unexpected warning after adoption: %s", fallback)
				}
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
