package memory

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/angelnicolasc/graymatter/pkg/embedding"
	bolt "go.etcd.io/bbolt"
)

var (
	vectorFamilies  = []byte("vector_families")
	familyKey       = []byte("embed_family")
	originKey       = []byte("embed_origin")
	dimensionKey    = []byte("embed_dims")
	conversionKey   = []byte("embed_converting")
	previousKey     = []byte("embed_previous")
	strictFamilyKey = []byte("embed_family_required")
)

// A store's declared dimension is a routing hint for older databases.
// Only a successful embedding write establishes the source of a vector.
type providerRecord struct {
	family, origin  string
	model           string
	previous        string
	targetConfirmed bool
	dims            int
	converting      bool
	strict          bool
}

func readProviderRecord(tx *bolt.Tx) providerRecord {
	b := tx.Bucket(bucketMeta)
	if b == nil {
		return providerRecord{}
	}
	r := providerRecord{
		family:          string(b.Get(familyKey)),
		origin:          string(b.Get(originKey)),
		model:           string(b.Get(modelKey)),
		previous:        string(b.Get(previousKey)),
		targetConfirmed: len(b.Get(targetModelKey)) > 0,
		converting:      b.Get(conversionKey) != nil,
		strict:          b.Get(strictFamilyKey) != nil,
	}
	_ = json.Unmarshal(b.Get(dimensionKey), &r.dims)
	return r
}

func (r providerRecord) route() string {
	if r.family != "" {
		return r.family
	}
	if r.origin == "custom" {
		// A caller-supplied embedder may use any of the standard dimensions.
		return ""
	}
	switch r.dims {
	case 768:
		return "ollama"
	case 1536:
		return "openai"
	case 1024:
		return "voyage"
	}
	return ""
}

func putProvider(b *bolt.Bucket, family, origin string, dims int) error {
	if b == nil || dims <= 0 {
		return errors.New("invalid embedding provider metadata")
	}
	if err := b.Put(dimensionKey, []byte(strconv.Itoa(dims))); err != nil {
		return err
	}
	if family == "" {
		return nil
	}
	if err := b.Put(familyKey, []byte(family)); err != nil {
		return err
	}
	return b.Put(originKey, []byte(origin))
}

func (r providerRecord) identity(live bool) embedding.StoreIdentity {
	bound := live || r.converting
	family := ""
	if bound {
		family = r.route()
	}
	identity := embedding.StoreIdentity{Family: family, Dimensions: r.dims, Bound: bound}
	if bound {
		identity.RegisteredModel = r.model
	}
	return identity
}

// A stale dimension alone must not trigger a conversion or make a new
// store stick to a provider that has never produced a vector.
func (s *Store) prepareEmptyStore(ctx context.Context, dims int) error {
	return s.updateSubjectReadMetadata(func(tx *bolt.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		b := tx.Bucket(bucketMeta)
		if err := s.clearEmptyProviderTx(tx); err != nil {
			return err
		}
		if err := putProvider(b, "", "", dims); err != nil {
			return err
		}
		if s.cfg.beforeProviderCommit != nil {
			s.cfg.beforeProviderCommit()
		}
		return ctx.Err()
	})
}

func (s *Store) clearEmptyProviderTx(tx *bolt.Tx) error {
	b := tx.Bucket(bucketMeta)
	s.model.setOnCommit(tx, "")
	for _, k := range [][]byte{familyKey, originKey, strictFamilyKey, modelKey, targetModelKey} {
		if err := b.Delete(k); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) retryAutomatic(ctx context.Context, auto *embedding.Automatic) error {
	return auto.Retry(ctx, func(_, _ string, dims int) error {
		// Keep the route established at open, including a historical
		// dimension hint. Only a stored vector can confirm its family.
		if s.readOnly || s.route != (vectorRoute{}) {
			return ctx.Err()
		}
		return s.prepareEmptyStore(ctx, dims)
	})
}

func (s *Store) startProviderRetry() {
	auto, ok := s.embedder.(*embedding.Automatic)
	if !ok || !auto.NeedsRetry() {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ticks := s.cfg.providerTicks
		if ticks == nil {
			ticks = func(_ context.Context, delay time.Duration) <-chan time.Time { return time.After(delay) }
		}
		for auto.NeedsRetry() {
			select {
			case <-s.shutdownCtx.Done():
				return
			case <-ticks(s.shutdownCtx, 30*time.Second):
				_ = s.retryAutomatic(s.shutdownCtx, auto)
			}
		}
	}()
}

// Bind the family to the exact vector bytes and the provider's declared
// dimension. A model can legitimately return a different vector length.
func vectorIdentity(family string, dims int, vector []byte) []byte {
	h := sha256.Sum256(vector)
	return append([]byte(family+"/"+strconv.Itoa(dims)+"/"), h[:]...)
}

func vectorSource(tx *bolt.Tx, namespace, id []byte) []byte {
	if root := tx.Bucket(vectorFamilies); root != nil {
		if b := root.Bucket(namespace); b != nil {
			return b.Get(id)
		}
	}
	return nil
}

func forgetVectorSource(tx *bolt.Tx, namespace, id []byte) error {
	if root := tx.Bucket(vectorFamilies); root != nil {
		if b := root.Bucket(namespace); b != nil {
			return b.Delete(id)
		}
	}
	return nil
}

// When the binary copy is missing, use the canonical vector to check
// provenance. This also covers stores with a caller-supplied index.
func syncVectorSource(tx *bolt.Tx, ns, key []byte, f *Fact) error {
	source := vectorSource(tx, ns, key)
	if len(source) == 0 {
		return nil
	}
	if len(source) > sha256.Size && f != nil && indexEligible(*f, string(ns), key) {
		hash := sha256.Sum256(encodeVector(f.Embedding))
		if bytes.Equal(source[len(source)-sha256.Size:], hash[:]) {
			return nil
		}
	}
	return forgetVectorSource(tx, ns, key)
}

func (s *Store) recordVectorTx(tx *bolt.Tx, namespace string, f Fact) error {
	if len(f.Embedding) == 0 {
		return nil
	}
	family := embedding.Family(s.embedder)
	if family == "" && s.embedder != nil {
		// Record negative evidence only. This does not identify a provider
		// or assign a family to a vector from an injected embedder.
		meta := tx.Bucket(bucketMeta)
		if meta.Get(familyKey) == nil {
			return meta.Put(originKey, []byte("custom"))
		}
	}
	if family == "" || family == "keyword" {
		return nil
	}
	r := readProviderRecord(tx)
	if r.dims <= 0 {
		return errors.New("embedding provider has no declared dimension")
	}
	if r.family == "" {
		origin := "explicit"
		if auto, ok := s.embedder.(*embedding.Automatic); ok {
			origin = auto.Origin()
			if s.hasLiveVectors() {
				origin = "historical"
			}
		}
		if err := putProvider(tx.Bucket(bucketMeta), family, origin, r.dims); err != nil {
			return err
		}
	} else if r.family != family {
		return errors.New("embedding provider changed during write")
	}
	if err := s.recordModelTx(tx, r.converting); err != nil {
		return err
	}
	root, err := tx.CreateBucketIfNotExists(vectorFamilies)
	if err != nil {
		return err
	}
	b, err := root.CreateBucketIfNotExists([]byte(namespace))
	if err != nil {
		return err
	}
	return b.Put([]byte(f.ID), vectorIdentity(family, r.dims, encodeVector(f.Embedding)))
}

type vectorRoute struct {
	family string
	dims   int
	strict bool
}

func (r vectorRoute) accepts(tx *bolt.Tx, ns, id, enc []byte) bool {
	if r.family == "" {
		return true
	}
	source := vectorSource(tx, ns, id)
	if len(source) == 0 {
		return !r.strict
	}
	return bytes.Equal(source, vectorIdentity(r.family, r.dims, enc))
}

func routeAtOpen(db *bolt.DB, provider embedding.Provider) (providerRecord, vectorRoute, error) {
	var record providerRecord
	err := db.View(func(tx *bolt.Tx) error {
		record = readProviderRecord(tx)
		return nil
	})
	route := vectorRoute{}
	if _, ok := provider.(*embedding.Automatic); ok {
		route = vectorRoute{record.route(), record.dims, record.strict}
	} else if family := embedding.Family(provider); family != "" && family != "keyword" {
		dims := provider.Dimensions()
		if o, ok := provider.(*embedding.OllamaProvider); ok {
			dims = o.DeclaredDimensions()
		}
		route = vectorRoute{family, dims, true}
	}
	return record, route, err
}

func (s *Store) prepareBuiltIn(r providerRecord, route vectorRoute, live bool, prepared *embedding.PreparedSelection, progress openProgressFunc) (bool, error) {
	// Read-only selection cannot clear stale metadata on disk. Ignore it
	// for this open only when neither live vectors nor a conversion need it.
	s.unboundReadOnly = s.readOnly && !live && !r.converting
	if auto, ok := s.embedder.(*embedding.Automatic); ok {
		if !live && !r.converting {
			s.route = vectorRoute{}
		}
		if prepared == nil {
			if err := auto.Select(s.shutdownCtx, r.identity(live), nil); err != nil {
				return false, err
			}
		} else if err := prepared.Commit(func(_, _ string, dims int) error {
			if s.readOnly || live || r.converting {
				return nil
			}
			return s.prepareEmptyStore(s.shutdownCtx, dims)
		}); err != nil {
			return false, err
		}
		if r.converting && !s.readOnly && s.providerOffline() {
			return true, progress.report(OpenProgress{
				Phase: "reembedding", Provider: r.family, Previous: r.previous,
				Adopted: true, Unavailable: true,
			})
		}
		return r.converting, nil
	}
	if s.readOnly || route.family == "" {
		return false, nil
	}
	if !live && !r.converting {
		return false, s.prepareEmptyStore(s.shutdownCtx, route.dims)
	}
	if r.family == route.family && r.dims == route.dims && (r.converting || !s.hasExcludedVectors()) {
		return r.converting, nil
	}
	// A committed destination with no confirmed vector is not an origin.
	previous := r.family
	if r.converting && !r.targetConfirmed {
		previous = r.previous
	}
	if previous == route.family {
		previous = ""
	}
	scan := OpenProgress{
		Phase: "reembedding", Provider: s.embedder.Name(), Previous: previous,
		Scanning: true, Deadline: s.now().Add(30 * time.Second),
	}
	if err := progress.report(scan); err != nil {
		return false, err
	}
	if err := embedding.Check(s.shutdownCtx, s.embedder); err != nil {
		return false, fmt.Errorf("check embedding provider: %w", err)
	}
	scan.Deadline = time.Time{}
	if err := progress.report(scan); err != nil {
		return false, err
	}
	err := s.updateSubjectReadMetadata(func(tx *bolt.Tx) error {
		meta := tx.Bucket(bucketMeta)
		if previous != "" {
			if err := meta.Put(previousKey, []byte(previous)); err != nil {
				return err
			}
		} else if err := meta.Delete(previousKey); err != nil {
			return err
		}
		if err := putProvider(meta, route.family, "explicit", route.dims); err != nil {
			return err
		}
		if err := meta.Delete(targetModelKey); err != nil {
			return err
		}
		for _, key := range [][]byte{conversionKey, strictFamilyKey} {
			if err := meta.Put(key, []byte{1}); err != nil {
				return err
			}
		}
		root := tx.Bucket(bucketPendingVector)
		err := forEachFactRow(tx, func(ns, id, raw []byte, _, _ *bolt.Bucket) error {
			scan.Visited++
			if scan.Visited%1000 == 0 {
				if err := progress.report(scan); err != nil {
					return err
				}
			}
			f, err := unmarshalFact(raw)
			switch rowStatus(f, err, string(ns), id) {
			case markUndecodable, markIdentityMismatch:
				return errors.New("cannot switch providers with an unreadable or mismatched fact")
			case markExcluded:
				return nil
			}
			pending, err := root.CreateBucketIfNotExists(ns)
			if err != nil {
				return err
			}
			// Ordinary writes retain their delivery guarantee through a switch.
			if v := pending.Get(id); v != nil && !isConversionIntent(v) {
				return nil
			}
			if len(f.Embedding) > 0 && route.accepts(tx, ns, id, encodeVector(f.Embedding)) {
				return pending.Delete(id)
			}
			return pending.Put(id, []byte{conversionIntent})
		})
		if err != nil {
			return err
		}
		return progress.report(scan)
	})
	return err == nil, err
}
