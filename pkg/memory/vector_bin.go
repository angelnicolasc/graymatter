package memory

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"math"

	bolt "go.etcd.io/bbolt"
)

// The native index is rebuilt from gray.db on every open. Decoding every
// fact's JSON to reach its embedding is most of that cost, so each fact's
// vector also lives in binary form, next to a mark that ties it to the exact
// bytes of the fact row it was derived from.
//
//	vector_bin/<namespace>/<fact id>  = little-endian float32s, only while
//	                                    the fact is eligible (live, not an
//	                                    alias, with an embedding)
//	vector_mark/<namespace>/<fact id> = CRC-32C(row) | len(row), both
//	                                    little-endian uint32, for every fact,
//	                                    plus a status byte for rows that
//	                                    cannot enter the index
//
// A mark that matches the row means the binary entry (or its absence) is
// current. A missing or stale mark sends the build to the fact's JSON, which
// also decides eligibility, so a write path that bypasses writeFactRowTx costs
// speed and never puts an ineligible fact in the index. The mark lives apart
// from the vector so a rewrite that only touches access counters does not copy
// the vector.
var (
	bucketVectorBin  = []byte("vector_bin")
	bucketVectorMark = []byte("vector_mark")
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

const vectorMarkLen = 8

// Rows with a vector need no status byte. Older marks without a binary
// vector can describe a live fact, an alias, or a retired fact.
const (
	markUndecodable      byte = 1
	markIdentityMismatch byte = 2
	markUnembedded       byte = 3
	markExcluded         byte = 4
)

func factRowMark(raw []byte, status byte) []byte {
	m := make([]byte, vectorMarkLen, vectorMarkLen+1)
	binary.LittleEndian.PutUint32(m[0:], crc32.Checksum(raw, castagnoli))
	binary.LittleEndian.PutUint32(m[4:], uint32(len(raw)))
	if status != 0 {
		m = append(m, status)
	}
	return m
}

func factRowMarkMatches(mark, raw []byte) bool {
	return (len(mark) == vectorMarkLen || len(mark) == vectorMarkLen+1) &&
		binary.LittleEndian.Uint32(mark[4:]) == uint32(len(raw)) &&
		binary.LittleEndian.Uint32(mark[0:]) == crc32.Checksum(raw, castagnoli)
}

func factRowMarkStatus(mark []byte) byte {
	if len(mark) == vectorMarkLen+1 {
		return mark[vectorMarkLen]
	}
	return 0
}

// rowStatus classifies a decoded row of the namespace bucket under key.
func rowStatus(f Fact, decodeErr error, namespace string, key []byte) byte {
	switch {
	case decodeErr != nil:
		return markUndecodable
	case f.ID != string(key) || f.AgentID != namespace:
		return markIdentityMismatch
	case f.IsSuperseded() || !f.Embeddable():
		return markExcluded
	case len(f.Embedding) == 0:
		if needsEmbedding(f) {
			return markUnembedded
		}
		return markExcluded
	}
	return 0
}

func encodeVector(v []float32) []byte {
	out := make([]byte, 4*len(v))
	for i, x := range v {
		binary.LittleEndian.PutUint32(out[4*i:], math.Float32bits(x))
	}
	return out
}

// decodeVector copies the vector out of bbolt's memory map.
func decodeVector(raw []byte) ([]float32, bool) {
	if len(raw) == 0 || len(raw)%4 != 0 {
		return nil, false
	}
	out := make([]float32, len(raw)/4)
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[4*i:]))
	}
	return out, true
}

// indexEligible is the native index's admission rule for a decoded row.
func indexEligible(f Fact, namespace string, id []byte) bool {
	return f.ID == string(id) && f.AgentID == namespace &&
		!f.IsSuperseded() && !f.IsAlias() && len(f.Embedding) > 0
}

// nativeVectorBuckets returns the binary and mark buckets of a namespace,
// creating them in a writable transaction.
func nativeVectorBuckets(tx *bolt.Tx, namespace []byte, create bool) (vec, mark *bolt.Bucket, err error) {
	if !create {
		if root := tx.Bucket(bucketVectorBin); root != nil {
			vec = root.Bucket(namespace)
		}
		if root := tx.Bucket(bucketVectorMark); root != nil {
			mark = root.Bucket(namespace)
		}
		return vec, mark, nil
	}
	vroot, err := tx.CreateBucketIfNotExists(bucketVectorBin)
	if err != nil {
		return nil, nil, err
	}
	mroot, err := tx.CreateBucketIfNotExists(bucketVectorMark)
	if err != nil {
		return nil, nil, err
	}
	if vec, err = vroot.CreateBucketIfNotExists(namespace); err != nil {
		return nil, nil, err
	}
	if mark, err = mroot.CreateBucketIfNotExists(namespace); err != nil {
		return nil, nil, err
	}
	return vec, mark, nil
}

// writeFactRowTx is the single write path for the value of a fact row. It
// stores the row and, for the native index, keeps the binary vector and the
// mark in the same transaction. When the fact stops being eligible its vector
// entry goes away, and the in-memory index drops it once the transaction
// commits.
//
// rows is the bucket of namespace; the row goes under f.ID.
func (s *Store) writeFactRowTx(tx *bolt.Tx, rows *bolt.Bucket, namespace string, f Fact) error {
	data, err := f.marshal()
	if err != nil {
		return err
	}
	return s.writeFactRowDataTx(tx, rows, namespace, f.ID, f, data)
}

// writeFactRowDataTx is writeFactRowTx for a caller that already holds the
// marshaled row and the key it was read from.
func (s *Store) writeFactRowDataTx(tx *bolt.Tx, rows *bolt.Bucket, namespace, key string, f Fact, data []byte) error {
	s.trackVectorChange(tx, rows, namespace, key, rowStatus(f, nil, namespace, []byte(key)))
	if err := rows.Put([]byte(key), data); err != nil {
		return err
	}
	return s.syncNativeVectorTx(tx, namespace, key, data, &f)
}

// deleteFactRowTx removes a fact row together with its binary vector and mark.
func (s *Store) deleteFactRowTx(tx *bolt.Tx, rows *bolt.Bucket, namespace, id string) error {
	s.trackVectorChange(tx, rows, namespace, id, markExcluded)
	if err := rows.Delete([]byte(id)); err != nil {
		return err
	}
	return s.syncNativeVectorTx(tx, namespace, id, nil, nil)
}

// syncNativeVectorTx brings the binary entry and the mark of one fact in line
// with raw, the row as stored (nil when the row was deleted).
func (s *Store) syncNativeVectorTx(tx *bolt.Tx, namespace, id string, raw []byte, f *Fact) error {
	ns, key := []byte(namespace), []byte(id)
	if !s.nativeVectors {
		return syncVectorSource(tx, ns, key, f)
	}
	vec, mark, err := nativeVectorBuckets(tx, ns, true)
	if err != nil {
		return err
	}
	if raw != nil && f != nil && indexEligible(*f, namespace, key) {
		enc := encodeVector(f.Embedding)
		if !bytes.Equal(vec.Get(key), enc) {
			if err := syncVectorSource(tx, ns, key, f); err != nil {
				return err
			}
			if vec.Get(key) != nil {
				s.removeFromIndexOnCommit(tx, namespace, id)
			}
			if err := vec.Put(key, enc); err != nil {
				return err
			}
		}
	} else {
		if err := forgetVectorSource(tx, ns, key); err != nil {
			return err
		}
		if vec.Get(key) != nil {
			if err := vec.Delete(key); err != nil {
				return err
			}
		}
		s.removeFromIndexOnCommit(tx, namespace, id)
	}
	if raw == nil {
		return mark.Delete(key)
	}
	var status byte
	if f != nil {
		status = rowStatus(*f, nil, namespace, key)
	}
	return mark.Put(key, factRowMark(raw, status))
}

// removeFromIndexOnCommit drops the fact from the in-memory index after the
// transaction commits. A rollback leaves the index alone.
func (s *Store) removeFromIndexOnCommit(tx *bolt.Tx, namespace, id string) {
	remover, ok := s.vectors.(RemovableVectorStore)
	if !ok {
		return
	}
	tx.OnCommit(func() {
		_ = remover.RemoveDocument(s.shutdownCtx, namespace, id)
	})
}

// currentNativeVector reports whether the fact is still eligible with exactly
// this vector. For a row whose mark matches, the binary entry that
// writeFactRowTx keeps in the fact's own transaction decides, without
// decoding JSON. A row without a current mark (written before the migration,
// or by a path that bypasses writeFactRowTx) is checked against the canonical vector.
func (s *Store) currentNativeVector(namespace, id string, embedding []float32) (bool, error) {
	key := []byte(id)
	current := false
	err := s.db.View(func(tx *bolt.Tx) error {
		facts := tx.Bucket(bucketFacts)
		if facts == nil {
			return nil
		}
		rows := facts.Bucket([]byte(namespace))
		if rows == nil {
			return nil
		}
		raw := rows.Get(key)
		if raw == nil {
			return nil
		}
		vec, mark, err := nativeVectorBuckets(tx, []byte(namespace), false)
		if err != nil {
			return err
		}
		var m []byte
		if mark != nil {
			m = mark.Get(key)
		}
		if !s.route.accepts(tx, []byte(namespace), key, encodeVector(embedding)) {
			return nil
		}
		if factRowMarkMatches(m, raw) && vec != nil && vec.Get(key) != nil {
			current = factRowMarkStatus(m) == 0 && bytes.Equal(vec.Get(key), encodeVector(embedding))
			return nil
		}
		f, err := unmarshalFact(raw)
		if err != nil {
			return nil
		}
		current = indexEligible(f, namespace, key) && bytes.Equal(encodeVector(f.Embedding), encodeVector(embedding))
		return nil
	})
	return current, err
}
