package memory

import (
	"errors"
	"testing"
	"time"

	"github.com/angelnicolasc/graymatter/pkg/embedding"
)

func TestOpenSwitchCancellationAndResume(t *testing.T) {
	dir := t.TempDir()
	s := openNativeTestStore(t, dir, 4, nil)
	seedNativeFacts(t, s, "switch", 2)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	stop := errors.New("stop")
	attempt := func(cancel func(OpenProgress) bool) {
		t.Helper()
		var terminal error
		store, err := Open(StoreConfig{DataDir: dir, Embedder: lengthEmbedder{8}, StrictWrite: true,
			OnOpenProgress: func(p OpenProgress) error {
				if p.Phase == "failed" {
					terminal = p.Err
				}
				if cancel(p) {
					return stop
				}
				return nil
			}})
		if store != nil {
			_ = store.Close()
		}
		if !errors.Is(err, ErrOpenAborted) || !errors.Is(err, stop) || !errors.Is(terminal, stop) {
			t.Fatalf("open: %v, terminal: %v", err, terminal)
		}
	}
	attempt(func(p OpenProgress) bool {
		return p.Phase == "reembedding" && p.Scanning && !p.Adopted && p.Done == 2
	})
	// Inspect without a provider. Opening with the old provider could
	// silently reverse an unintended switch and drain the evidence.
	s, err := Open(StoreConfig{DataDir: dir, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	dims, ok := s.storedEmbedDims()
	queued := s.PendingVectorCount()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if !ok || dims != 4 || queued != 0 {
		t.Fatalf("canceled switch: dims %d (%v), queue %d", dims, ok, queued)
	}

	attempt(func(p OpenProgress) bool {
		return p.Phase == "reembedding" && !p.Scanning && p.Adopted && p.Total == 2 && p.Done == 1 && p.Deadline.IsZero()
	})
	var started, finished int
	s = openNativeTestStore(t, dir, 8, func(p OpenProgress) error {
		if p.Phase != "reembedding" || p.Scanning {
			return nil
		}
		if !p.Adopted || p.Total != 1 || p.Provider != "length-test-8" {
			t.Errorf("resume: %+v", p)
		}
		if !p.Deadline.IsZero() {
			started++
			if p.Done != 0 || !p.Deadline.After(time.Now()) {
				t.Errorf("before call: %+v", p)
			}
		} else if p.Done == 1 {
			finished++
		}
		return nil
	})
	defer s.Close()
	if started != 1 || finished != 1 || s.PendingVectorCount() != 0 || len(indexedIDs(t, s, "switch", 8)) != 2 {
		t.Fatalf("calls %d, completions %d, pending %d", started, finished, s.PendingVectorCount())
	}
}

func TestOpenProviderTimeout(t *testing.T) {
	if got := openProviderTimeout(&embedding.OllamaProvider{}); got != 91500*time.Millisecond {
		t.Errorf("Ollama: %v", got)
	}
	if got := openProviderTimeout(lengthEmbedder{8}); got != 30*time.Second {
		t.Errorf("default: %v", got)
	}
}
