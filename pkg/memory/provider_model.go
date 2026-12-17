package memory

import (
	"strings"
	"sync/atomic"

	"github.com/angelnicolasc/graymatter/pkg/embedding"
	bolt "go.etcd.io/bbolt"
)

var (
	modelKey       = []byte("embed_model")
	targetModelKey = []byte("embed_target_model")
)

type modelRecord struct{ current atomic.Pointer[string] }

func (m *modelRecord) get() string {
	if current := m.current.Load(); current != nil {
		return *current
	}
	return ""
}

func (m *modelRecord) setOnCommit(tx *bolt.Tx, model string) {
	tx.OnCommit(func() { m.current.Store(&model) })
}

func (s *Store) activeModel() string {
	switch embedding.Family(s.embedder) {
	case "ollama":
		return strings.TrimSuffix(s.embedder.Name(), ":latest")
	case "openai", "voyage":
		return s.embedder.Name()
	}
	return ""
}

// The first successful write establishes a baseline. Keep that baseline
// through ordinary model changes and partial conversions, so a new write
// cannot hide older vectors that may use a different model.
func (s *Store) recordModelTx(tx *bolt.Tx, converting bool) error {
	model := s.activeModel()
	if model == "" {
		return nil
	}
	meta := tx.Bucket(bucketMeta)
	if converting {
		if meta.Get(targetModelKey) == nil {
			return meta.Put(targetModelKey, []byte(model))
		}
		return nil
	}
	if meta.Get(modelKey) != nil {
		return nil
	}
	if err := meta.Put(modelKey, []byte(model)); err != nil {
		return err
	}
	s.model.setOnCommit(tx, model)
	return nil
}

func (s *Store) finishModelTx(tx *bolt.Tx) error {
	meta := tx.Bucket(bucketMeta)
	if target := string(meta.Get(targetModelKey)); target != "" {
		if err := meta.Put(modelKey, []byte(target)); err != nil {
			return err
		}
		s.model.setOnCommit(tx, target)
	}
	return meta.Delete(targetModelKey)
}

func (s *Store) differentModel() bool {
	stored := s.model.get()
	if s.unboundReadOnly || stored == "" {
		return false
	}
	active := s.activeModel()
	return active != "" && active != stored
}
