package memory

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/angelnicolasc/graymatter/pkg/embedding"
	bolt "go.etcd.io/bbolt"
)

func TestAutomaticOpenSelectsOnceBeforeCreation(t *testing.T) {
	for _, mode := range []string{"ollama", "openai", "keyword"} {
		t.Run(mode, func(t *testing.T) {
			f, dir := newFamilyFixture(t), t.TempDir()
			if mode == "keyword" {
				f.cfg.OpenAIAPIKey, f.cfg.VoyageAPIKey = "", ""
			}
			auto := embedding.NewAutomaticWithProbe(f.cfg, func(context.Context, string) bool {
				f.probes.Add(1)
				if _, err := os.Lstat(filepath.Join(dir, "gray.db")); !errors.Is(err, os.ErrNotExist) {
					t.Error("database exists before the initial probe")
				}
				return mode == "ollama"
			})
			s, active, clock := openWithRetryClock(t, StoreConfig{DataDir: dir, Embedder: auto})
			if mode == "keyword" {
				// Hold the first scheduled retry until Close cancels it.
				clock.next(t)
				if !active.TemporaryKeyword() {
					t.Error("missing temporary keyword fallback")
				}
			} else if active.Family() != mode {
				t.Fatalf("selected %q, want %q", active.Family(), mode)
			}
			if f.probes.Load() != 1 || f.cloudCalls.Load()+f.localCalls.Load() != 0 || familyRecord(t, s).family != "" {
				t.Fatal("opening repeated the probe, inferred a vector, or recorded a family without a vector")
			}
			// bbolt reuses the file opener for both sides of a backup.
			copyPath := filepath.Join(dir, "backup.db")
			if err := s.db.View(func(tx *bolt.Tx) error { return tx.CopyFile(copyPath, 0600) }); err != nil {
				t.Fatal(err)
			}
			if f.probes.Load() != 1 {
				t.Fatal("copying the database selected a provider again")
			}
		})
	}
}

func TestAutomaticOpenRejectsConcurrentCreation(t *testing.T) {
	f, dir := newFamilyFixture(t), t.TempDir()
	probing, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	auto := embedding.NewAutomaticWithProbe(f.cfg, func(context.Context, string) bool {
		if f.probes.Add(1) == 1 {
			close(probing)
			<-resume
		}
		return true
	})
	result := make(chan error, 1)
	go func() {
		s, err := Open(StoreConfig{DataDir: dir, Embedder: auto})
		if s != nil {
			_ = s.Close()
		}
		result <- err
	}()
	select {
	case <-probing:
	case err := <-result:
		t.Fatalf("open returned before the probe: %v", err)
	}

	winner := openFamilyStore(t, f.config(dir, embedding.ModeOpenAI))
	fact, err := winner.PutReturningFact(context.Background(), "sample", "The warehouse opens on Tuesday.")
	if err != nil || len(fact.Embedding) == 0 {
		t.Fatalf("seed winning writer: %v", err)
	}
	original := familyRecord(t, winner)
	if original.family != "openai" {
		t.Fatal("winner did not bind its provider")
	}
	// Even an exclusive creator can lose the lock before bbolt opens.
	if err := verifyNewStore(winner.db); !errors.Is(err, ErrStoreCreated) {
		t.Fatalf("accepted a populated database: %v", err)
	}
	if err := winner.Close(); err != nil {
		t.Fatal(err)
	}
	snapshot := func() []byte {
		data, err := os.ReadFile(filepath.Join(dir, "gray.db"))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	before := snapshot()
	calls := f.cloudCalls.Load()
	release()
	if err := <-result; !errors.Is(err, ErrStoreCreated) {
		t.Fatalf("expected a retryable open error, got %v", err)
	}
	if !bytes.Equal(before, snapshot()) || auto.Family() != "" || f.probes.Load() != 1 || f.localCalls.Load() != 0 || f.cloudCalls.Load() != calls {
		t.Fatal("losing writer published its choice, made a request, or changed the database")
	}
	// A retry must consult the persisted identity without another probe.
	s := openFamilyStore(t, StoreConfig{DataDir: dir, Embedder: auto})
	if auto.Family() != "openai" || familyRecord(t, s) != original || f.probes.Load() != 1 || f.localCalls.Load() != 0 || f.cloudCalls.Load() != calls {
		t.Fatal("retry ignored the winning writer's provider")
	}
}
