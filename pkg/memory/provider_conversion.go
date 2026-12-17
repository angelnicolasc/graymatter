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
	return storedProviderHistory(s.db)
}

func storedProviderHistory(db *bolt.DB) (bool, error) {
	live := false
	err := db.View(func(tx *bolt.Tx) error {
		return forEachFactRow(tx, func(ns, id, raw []byte, _, _ *bolt.Bucket) error {
			if !live {
				f, err := unmarshalFact(raw)
				switch rowStatus(f, err, string(ns), id) {
				case 0, markUndecodable, markIdentityMismatch:
					live = true
				}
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

// Read the fact and its provenance in one snapshot. Only a missing row
// permits dropping an intent without inspecting the fact.
func (s *Store) pendingFact(ns, id string, dims int) (f Fact, found, convert bool, err error) {
	err = s.db.View(func(tx *bolt.Tx) error {
		root := tx.Bucket(bucketFacts)
		if root == nil {
			return errors.New("missing fact bucket")
		}
		rows := root.Bucket([]byte(ns))
		if rows == nil || rows.Get([]byte(id)) == nil {
			return nil
		}
		current, readErr := factInTx(tx, ns, id)
		if readErr != nil {
			return errors.New("cannot read a pending fact or its history")
		}
		f, found = current, true
		convert = s.pendingNeedsProvider(tx, ns, current, dims)
		return nil
	})
	return
}

func (s *Store) pendingNeedsProvider(tx *bolt.Tx, ns string, f Fact, dims int) bool {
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
	if _, auto := s.embedder.(*embedding.Automatic); auto && !readProviderRecord(tx).converting {
		// A normal retry cannot authorize a new conversion of existing vectors.
		return false
	}
	return !s.route.accepts(tx, []byte(ns), []byte(f.ID), encodeVector(f.Embedding))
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
		if barrier := s.cfg.beforeConversionCommit; barrier != nil {
			if err := barrier(ns, before.ID); err != nil {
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
	var convert bool
	if err := s.db.View(func(tx *bolt.Tx) error {
		convert = s.pendingNeedsProvider(tx, agentID, *f, targetDims)
		return nil
	}); err != nil {
		return err
	}
	_, err := s.deliverPending(ctx, agentID, f, convert)
	return err
}

// Report durable progress independently of delivery to the volatile index.
func (s *Store) deliverPending(ctx context.Context, ns string, f *Fact, convert bool) (bool, error) {
	if !convert {
		return false, s.addToVector(ctx, ns, *f)
	}
	fresh, err := s.embedder.Embed(ctx, f.Text)
	if err != nil {
		return false, &conversionFailure{err}
	}
	if len(fresh) == 0 {
		return false, &conversionFailure{errors.New("empty vector")}
	}
	updated, err := s.commitConversion(ctx, ns, *f, fresh)
	if err != nil {
		return false, fmt.Errorf("persist re-embedded fact: %w", err)
	}
	*f = updated
	if barrier := s.cfg.afterConversionCommit; barrier != nil {
		if err := barrier(ns, f.ID); err != nil {
			return true, err
		}
	}
	err = s.addToVector(ctx, ns, updated)
	if err != nil && s.nativeVectors && s.builtInProvider() {
		// A crash before this repair still leaves a complete canonical
		// vector for the next build. Never repeat the provider call.
		queueErr := s.updateSubjectReadMetadata(func(tx *bolt.Tx) error {
			current, err := factInTx(tx, ns, f.ID)
			if errors.Is(err, ErrFactChanged) {
				return nil
			}
			if err != nil || current.IsSuperseded() || !current.Embeddable() {
				return err
			}
			b, err := tx.Bucket(bucketPendingVector).CreateBucketIfNotExists([]byte(ns))
			if err != nil {
				return err
			}
			return b.Put([]byte(f.ID), []byte{1})
		})
		return true, errors.Join(err, queueErr)
	}
	return true, err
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
		meta := tx.Bucket(bucketMeta)
		if err := meta.Delete(previousKey); err != nil {
			return err
		}
		return meta.Delete(conversionKey)
	})
}
