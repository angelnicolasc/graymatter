package memory

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/angelnicolasc/graymatter/pkg/embedding"
	bolt "go.etcd.io/bbolt"
)

// Only the active family can be queried during a conversion. Keep the
// other groups as IDs for coverage, without loading a second vector index.
type excludedVectors struct {
	mu  sync.RWMutex
	ids map[string]map[string]struct{}
}

func (e *excludedVectors) add(ns, id string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ids == nil {
		e.ids = make(map[string]map[string]struct{})
	}
	if e.ids[ns] == nil {
		e.ids[ns] = make(map[string]struct{})
	}
	e.ids[ns][id] = struct{}{}
}

func (e *excludedVectors) remove(ns, id string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.ids[ns], id)
	if len(e.ids[ns]) == 0 {
		delete(e.ids, ns)
	}
}

func (e *excludedVectors) any(ns string) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if ns == "" {
		return len(e.ids) != 0
	}
	return len(e.ids[ns]) > 0
}

func (s *Store) hasExcludedVectors() bool {
	idx, ok := s.vectors.(*chromemVectorStore)
	return ok && idx.excluded.any("")
}

// A custom backend does not provide native build statistics. Never
// interpret an unavailable inventory as permission to try a new provider.
func (s *Store) liveProviderHistory() (bool, error) {
	if s.inventory != nil {
		for _, st := range s.nativeBuild {
			if st.Undecodable != 0 || st.IdentityMismatch != 0 {
				return true, nil
			}
		}
		return s.hasLiveVectors(), nil
	}
	live := false
	err := s.db.View(func(tx *bolt.Tx) error {
		return forEachFactRow(tx, func(ns, id, raw []byte, _, _ *bolt.Bucket) error {
			if !live {
				f, err := unmarshalFact(raw)
				live = err != nil || indexEligible(f, string(ns), id)
			}
			return nil
		})
	})
	return live, err
}

func (s *Store) builtInProvider() bool {
	_, auto := s.embedder.(*embedding.Automatic)
	return auto || s.route.family != ""
}

func (s *Store) providerUnavailable() bool {
	auto, ok := s.embedder.(*embedding.Automatic)
	return ok && auto.Unavailable()
}

func (s *Store) providerOffline() bool {
	auto, ok := s.embedder.(*embedding.Automatic)
	return ok && auto.Family() == ""
}

func (s *Store) pendingNeedsProvider(ns string, f Fact, dims int) bool {
	if s.embedder == nil || f.IsSuperseded() || !f.Embeddable() {
		return false
	}
	if s.route.family == "" {
		if _, auto := s.embedder.(*embedding.Automatic); auto {
			return len(f.Embedding) == 0
		}
		return dims > 0 && len(f.Embedding) != dims
	}
	if len(f.Embedding) == 0 {
		return true
	}
	if !s.route.strict {
		return false
	}
	var accepted bool
	err := s.db.View(func(tx *bolt.Tx) error {
		accepted = s.route.accepts(tx, []byte(ns), []byte(f.ID), encodeVector(f.Embedding))
		return nil
	})
	return err == nil && !accepted
}

// The request runs outside bbolt. Validate the previous vector as well as
// the text so a concurrent edit cannot be overwritten by a late reply.
func (s *Store) commitConversion(ctx context.Context, ns string, before Fact, fresh []float32) (Fact, error) {
	var confirmed Fact
	err := s.updateSubjectReadView(ns, true, func(tx *bolt.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		current, err := factInTx(tx, ns, before.ID)
		if err != nil {
			return err
		}
		if current.IsSuperseded() || !current.Embeddable() || current.Text != before.Text ||
			!bytes.Equal(encodeVector(current.Embedding), encodeVector(before.Embedding)) {
			return ErrFactChanged
		}
		current.Embedding = fresh
		if err := s.persistFactTx(tx, tx.Bucket(bucketFacts).Bucket([]byte(ns)), ns, current); err != nil {
			return err
		}
		if err := s.recordVectorTx(tx, ns, current); err != nil {
			return err
		}
		if pending := tx.Bucket(bucketPendingVector).Bucket([]byte(ns)); pending != nil && s.nativeVectors && s.builtInProvider() {
			if err := pending.Delete([]byte(before.ID)); err != nil {
				return err
			}
		}
		if s.builtInProvider() {
			if err := s.noteRevisionVectorTx(tx, ns); err != nil {
				return err
			}
		}
		confirmed = current
		return ctx.Err()
	})
	return confirmed, err
}

type conversionFailure struct{ cause error }

func (e *conversionFailure) Error() string { return "embedding provider failed during conversion" }
func (e *conversionFailure) Unwrap() error { return e.cause }

func (s *Store) reindexFact(ctx context.Context, agentID string, f *Fact, targetDims int) error {
	if s.pendingNeedsProvider(agentID, *f, targetDims) {
		fresh, err := s.embedder.Embed(ctx, f.Text)
		if err != nil {
			return &conversionFailure{err}
		}
		if len(fresh) == 0 {
			return &conversionFailure{errors.New("empty vector")}
		}
		updated, err := s.commitConversion(ctx, agentID, *f, fresh)
		if err != nil {
			return fmt.Errorf("persist re-embedded fact: %w", err)
		}
		*f = updated
	}
	return s.addToVector(ctx, agentID, *f)
}

func (s *Store) finishConversion() error {
	if !s.route.strict || s.providerOffline() {
		return nil
	}
	var ready bool
	if err := s.db.View(func(tx *bolt.Tx) error {
		ready = tx.Bucket(bucketMeta).Get(conversionKey) != nil && pendingVectorCountTx(tx) == 0
		return nil
	}); err != nil || !ready {
		return err
	}
	return s.updateSubjectReadMetadata(func(tx *bolt.Tx) error {
		if pendingVectorCountTx(tx) != 0 {
			return nil
		}
		if err := s.finishModelTx(tx); err != nil {
			return err
		}
		return tx.Bucket(bucketMeta).Delete(conversionKey)
	})
}
