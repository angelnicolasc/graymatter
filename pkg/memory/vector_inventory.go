package memory

import (
	"strings"
	"sync"

	"github.com/angelnicolasc/graymatter/pkg/embedding"
	bolt "go.etcd.io/bbolt"
)

// The inventory covers canonical rows even while delivery to the in-memory
// index is pending. The build seeds it before any writes can be served.
type vectorInventory struct {
	mu         sync.RWMutex
	live       int
	unembedded map[string]int
}

func newVectorInventory(build map[string]*nativeBuildStats) *vectorInventory {
	if build == nil {
		return nil
	}
	v := &vectorInventory{unembedded: make(map[string]int)}
	for namespace, st := range build {
		v.live += st.Added
		if st.Unembedded > 0 {
			v.unembedded[namespace] = st.Unembedded
		}
	}
	return v
}

func (s *Store) hasLiveVectors() bool {
	v := s.inventory
	if v == nil {
		return false
	}
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.live > 0
}

func (s *Store) unembeddedCount(namespace string) int {
	v := s.inventory
	if v == nil {
		return 0
	}
	v.mu.RLock()
	defer v.mu.RUnlock()
	return max(0, v.unembedded[namespace])
}

func needsEmbedding(f Fact) bool {
	return len(f.Embedding) == 0 && f.Embeddable() && !f.IsSuperseded() && strings.TrimSpace(f.Text) != ""
}

// A temporary keyword fallback can recover while the store stays open.
// A deliberate keyword selection and a missing embedder are separate cases.
type automaticProvider interface {
	Family() string
	Reason() string
}

func automaticKeyword(provider embedding.Provider) bool {
	if auto, ok := provider.(*embedding.Automatic); ok {
		return auto.TemporaryKeyword()
	}
	p, ok := provider.(automaticProvider)
	return ok && provider.Dimensions() == 0 && p.Family() == ""
}

func (s *Store) hasEmbeddingProvider() bool {
	switch p := s.embedder.(type) {
	case nil, *embedding.KeywordProvider:
		return false
	case automaticProvider:
		return p.Family() != ""
	default:
		return true
	}
}

// A matching old mark without a status or binary vector is ambiguous.
// Decode only these rows, never an embedding on the normal binary path.
func markedVectorStatus(status byte, encoded, raw []byte, namespace string, key []byte) byte {
	switch status {
	case markUndecodable, markIdentityMismatch, markExcluded, markUnembedded:
		return status
	}
	if encoded != nil {
		if len(encoded) == 0 || len(encoded)%4 != 0 {
			return markUndecodable
		}
		return 0
	}
	f, err := unmarshalFact(raw)
	return rowStatus(f, err, namespace, key)
}

// Use the same evidence when routing an open and tracking a later write.
func storedVectorStatus(current bool, mark []byte, vectors *bolt.Bucket, raw []byte, namespace string, key []byte) byte {
	if !current {
		f, err := unmarshalFact(raw)
		return rowStatus(f, err, namespace, key)
	}
	var encoded []byte
	if vectors != nil {
		encoded = vectors.Get(key)
	}
	return markedVectorStatus(factRowMarkStatus(mark), encoded, raw, namespace, key)
}

// Inspect the old row before the writer replaces it. Taking differences
// inside the transaction handles repeated edits to one ID and avoids
// counting access, decay, or citation rewrites as new facts.
func (s *Store) trackVectorChange(tx *bolt.Tx, rows *bolt.Bucket, namespace, id string, next byte) {
	v := s.inventory
	if v == nil {
		return
	}
	key := []byte(id)
	prev := markExcluded
	if raw := rows.Get(key); raw != nil {
		vec, marks, _ := nativeVectorBuckets(tx, []byte(namespace), false)
		var m []byte
		if marks != nil {
			m = marks.Get(key)
		}
		prev = storedVectorStatus(factRowMarkMatches(m, raw), m, vec, raw, namespace, key)
	}
	if prev == next {
		return
	}
	tx.OnCommit(func() {
		v.mu.Lock()
		defer v.mu.Unlock()
		switch prev {
		case 0:
			v.live--
		case markUnembedded:
			v.unembedded[namespace]--
		}
		switch next {
		case 0:
			v.live++
		case markUnembedded:
			v.unembedded[namespace]++
		}
		if v.unembedded[namespace] == 0 {
			delete(v.unembedded, namespace)
		}
	})
}
