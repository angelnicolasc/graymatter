package memory

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/angelnicolasc/graymatter/pkg/embedding"
	bolt "go.etcd.io/bbolt"
)

func TestProviderSwitchChecksBeforeAdoptionAndPausesAfterCommit(t *testing.T) {
	f, dir := newFamilyFixture(t), t.TempDir()
	s := openFamilyStore(t, f.config(dir, embedding.ModeOllama))
	facts := seedFamilyFacts(t, s)
	original := familyRecord(t, s)
	_ = s.Close()

	stop := errors.New("stop requested")
	for _, adopted := range []bool{false, true} {
		cfg := f.config(dir, embedding.ModeVoyage)
		var check, scanned, called, canceled bool
		cfg.OnOpenProgress = func(p OpenProgress) error {
			if p.Phase != "reembedding" {
				return nil
			}
			if p.Previous != "ollama" {
				t.Fatal("lost the recorded previous family")
			}
			switch {
			case !p.Deadline.IsZero() && !p.Adopted:
				check = true
				if !p.Scanning || p.Done != 0 || p.Total != 0 {
					t.Fatal("provider check reported a conversion count")
				}
			case p.Scanning && (p.Total != 0 || p.Done != 0):
				t.Fatal("scan reported an unconfirmed conversion or a premature total")
			case p.Scanning && !p.Adopted && p.Visited == len(facts):
				scanned = true
				if !adopted {
					canceled = true
					return stop
				}
			case p.Adopted && !p.Scanning:
				if p.Total != len(facts) {
					t.Fatal("queue total changed during conversion")
				}
				if !p.Deadline.IsZero() {
					called = true
				}
				if p.Deadline.IsZero() && p.Done == 1 {
					canceled = true
					return stop
				}
			}
			return nil
		}
		if store, err := Open(cfg); !errors.Is(err, stop) || !errors.Is(err, ErrOpenAborted) {
			if store != nil {
				_ = store.Close()
			}
			t.Fatal("a stop request did not end the open")
		}
		if !check || !scanned || !canceled || called != adopted {
			t.Fatal("missing check, scan, or per-call progress")
		}
		s = openFamilyStore(t, f.config(dir, embedding.ModeKeyword))
		r := familyRecord(t, s)
		if !adopted {
			if r != original || s.PendingVectorCount() != 0 {
				t.Fatal("canceling the queue transaction changed provider metadata")
			}
		} else {
			if r.previous != "ollama" || r.family != "voyage" || !r.converting || s.PendingVectorCount() != 2 {
				t.Fatal("pause lost the destination or confirmed work")
			}
			if err := s.Put(context.Background(), "sample", "New shipping policy."); err != nil {
				t.Fatal(err)
			}
		}
		_ = s.Close()
	}

	// Returning requires a check, the confirmed Voyage fact, and the new
	// keyword fact. The other two Ollama vectors remain valid.
	before := f.localCalls.Load()
	s = openFamilyStore(t, f.config(dir, embedding.ModeOllama))
	if f.localCalls.Load()-before != 3 || s.PendingVectorCount() != 0 || s.unembeddedCount("sample") != 0 {
		t.Fatal("return did not reuse exactly the compatible vectors")
	}
	if got := familyRecord(t, s); got.previous != "" || got.converting || got.family != "ollama" || got.dims != 768 {
		t.Fatal("incorrect provider identity after return")
	}
}

func TestResumeReportsFailedProviderBeforeAdvancing(t *testing.T) {
	f, dir := newFamilyFixture(t), t.TempDir()
	s := openFamilyStore(t, f.config(dir, embedding.ModeOllama))
	seedFamilyFacts(t, s)
	_ = s.Close()
	f.failAt.Store(2)
	s = openFamilyStore(t, f.config(dir, embedding.ModeVoyage))
	_ = s.Close()
	cfg := f.config(dir, embedding.ModeAuto)
	f.failAt.Store(3)
	paused := errors.New("keep paused")
	cfg.OnOpenProgress = func(p OpenProgress) error {
		if p.Unavailable && p.Adopted && p.Previous == "ollama" && p.Done == 0 && p.Deadline.IsZero() {
			return paused
		}
		return nil
	}
	if store, err := Open(cfg); !errors.Is(err, paused) {
		if store != nil {
			_ = store.Close()
		}
		t.Fatal("resume hid an unavailable destination")
	}
	s = openFamilyStore(t, f.config(dir, embedding.ModeKeyword))
	if s.PendingVectorCount() != 3 || !familyRecord(t, s).converting {
		t.Fatal("an unsuccessful resume changed the queue")
	}
}

func TestReusedOllamaProviderKeepsStartupDimension(t *testing.T) {
	f, dir := newFamilyFixture(t), t.TempDir()
	cfg := f.config(dir, embedding.ModeOllama)
	s := openFamilyStore(t, cfg)
	facts := seedFamilyFacts(t, s)
	if err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketVectorBin).Bucket([]byte("sample"))
		for _, fact := range facts {
			if err := b.Delete([]byte(fact.ID)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	before := f.localCalls.Load()
	s = openFamilyStore(t, cfg)
	h, err := s.EmbeddingHealth()
	if err != nil || h.EmbedDims != 768 || h.VectorSearchDegraded || !s.hasLiveVectors() || f.localCalls.Load() != before {
		t.Fatal("missing binary copies or a learned dimension triggered a provider change")
	}
	if err := s.db.Update(func(tx *bolt.Tx) error {
		return s.touchFactTx(tx, tx.Bucket(bucketFacts), "sample", facts[0].ID, s.now(), false)
	}); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	s = openFamilyStore(t, cfg)
	if f.localCalls.Load() != before || s.hasExcludedVectors() {
		t.Fatal("repairing a binary copy lost the original vector's provenance")
	}
	if budget := embedding.CallTimeout(cfg.Embedder); budget != 91500*time.Millisecond {
		t.Fatal("unexpected provider retry budget")
	}
}
