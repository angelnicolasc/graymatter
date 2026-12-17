package memory

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/angelnicolasc/graymatter/pkg/embedding"
	bolt "go.etcd.io/bbolt"
)

// Embedding health is the store-observed truth about the vector channel:
// not what the configuration intends, but what actually happened to facts
// as they were written. The embeddings chain degrades silently by design —
// a fact whose embedder failed is stored keyword-only and Put still returns
// nil — so without a durable record, a broken backend looks identical to an
// empty store. These counters are that record.

const (
	metaKeyVectorDegraded     = "vector_degraded"
	metaKeyVectorDegradedLast = "vector_degraded_last"
	metaKeyKeywordWrites      = "keyword_writes"
	maxDegradedErrBytes       = 256
)

// EmbeddingHealth reports the store's observed embedding state.
type EmbeddingHealth struct {
	ProviderFamily  string `json:"provider_family,omitempty"`
	FamilyOrigin    string `json:"family_origin,omitempty"`
	GuardState      string `json:"guard_state,omitempty"`
	RegisteredModel string `json:"registered_model,omitempty"`
	ActiveModel     string `json:"active_model,omitempty"`
	// EmbedDims is the provider's declared startup dimension. Actual
	// response lengths are reported separately for each namespace.
	EmbedDims int `json:"embed_dims"`
	// DegradedFacts counts lifetime writes where the embedder returned an
	// error. Keyword providers that return (nil, nil) do not count: that is
	// supported configuration, not failure.
	DegradedFacts int `json:"degraded_facts"`
	// KeywordWrites counts content facts committed while automatic provider
	// selection temporarily used keyword search. A deliberate keyword choice
	// and a failed embedding request do not increment this lifetime count.
	KeywordWrites int `json:"keyword_writes,omitempty"`
	// LastDegradError is the most recent embedder error, truncated. Empty
	// when nothing has degraded.
	LastDegradError string `json:"last_degrade_error,omitempty"`
	// PendingVectors is the current size of the retry queue for facts whose
	// bbolt write succeeded but whose vector upsert has not landed yet.
	PendingVectors int `json:"pending_vectors"`
	// VectorSearchDegraded means affected namespaces use canonical keyword
	// and recency ranking while vectors are pending or unavailable, or that
	// some vectors cannot be compared with the provider's queries.
	VectorSearchDegraded bool `json:"vector_search_degraded,omitempty"`
	// VectorIndex describes the native vector index this process built at
	// open. Nil when the store uses an external VectorBackend, and from
	// ReadEmbeddingHealth, which reads gray.db without building anything.
	VectorIndex *VectorIndexHealth `json:"vector_index,omitempty"`
}

// VectorIndexHealth is the coverage of the in-memory native index.
type VectorIndexHealth struct {
	// State is "built", "disabled" without an embedding provider, or
	// "unavailable" if the build failed.
	State string `json:"state"`
	Error string `json:"error,omitempty"`
	// Namespaces lists every namespace the index knows, sorted by name.
	Namespaces []VectorNamespaceHealth `json:"namespaces,omitempty"`
	// Migration reports the one-time move of vectors into gray.db's binary
	// bucket, when this open had anything to migrate.
	Migration *VectorMigrationHealth `json:"migration,omitempty"`
}

// VectorNamespaceHealth is one namespace of the native index.
type VectorNamespaceHealth struct {
	Namespace string `json:"namespace"`
	// Groups maps each vector length to how many facts the index holds with
	// it now. A query only compares vectors of its own length.
	Groups map[int]int `json:"groups"`
	// Incomplete is set when the namespace holds vectors of more than one
	// length: a query cannot compare the facts outside its own group.
	Incomplete bool `json:"incomplete,omitempty"`
	// Unembedded counts live, nonblank content facts without an embedding.
	Unembedded int `json:"unembedded,omitempty"`
	// The counts below come from the build at open. Facts is every row
	// read; JSONFallbacks were read from their JSON because their binary
	// vector was missing or stale; Undecodable and IdentityMismatch rows were
	// left out of the index and out of recall.
	Facts            int `json:"facts"`
	JSONFallbacks    int `json:"json_fallbacks"`
	Undecodable      int `json:"undecodable"`
	IdentityMismatch int `json:"identity_mismatch"`
}

// VectorMigrationHealth reports what the first writable open did to move the
// vectors into gray.db's binary bucket.
type VectorMigrationHealth struct {
	// Remaining facts still read from their JSON on every open.
	Remaining int `json:"remaining"`
	Migrated  int `json:"migrated"`
	// Skipped is "disk_space", "disk_space_unknown" or "error" when the
	// migration did not run or stopped; the next writable open retries.
	Skipped   string `json:"skipped,omitempty"`
	NeedBytes uint64 `json:"need_bytes,omitempty"`
	FreeBytes uint64 `json:"free_bytes,omitempty"`
	Error     string `json:"error,omitempty"`
}

// writeNewFactTx counts an automatic keyword write in the same transaction
// as the new fact. Metadata changes and vector repairs never enter this path.
func (s *Store) writeNewFactTx(tx *bolt.Tx, rows *bolt.Bucket, namespace string, f Fact, keyword bool) error {
	if err := s.writeFactRowTx(tx, rows, namespace, f); err != nil {
		return err
	}
	if err := s.recordVectorTx(tx, namespace, f); err != nil {
		return err
	}
	if !keyword || !needsEmbedding(f) {
		return nil
	}
	meta := tx.Bucket(bucketMeta)
	key := []byte(metaKeyKeywordWrites)
	n, _ := strconv.Atoi(string(meta.Get(key)))
	return meta.Put(key, []byte(strconv.Itoa(n+1)))
}

// recordEmbedDegraded bumps the degradation counter and stores the last
// error for doctor --embeddings. A diagnostic must never be able to fail
// the write it is describing; callers ignore the error deliberately.
func recordEmbedDegraded(db *bolt.DB, embedErr error) {
	if embedErr == nil {
		return
	}
	msg := embedErr.Error()
	if len(msg) > maxDegradedErrBytes {
		msg = msg[:maxDegradedErrBytes]
	}
	_ = db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketMeta)
		if b == nil {
			return nil // read-only or pre-bucketing open: nothing to record into
		}
		cur := 0
		if v := b.Get([]byte(metaKeyVectorDegraded)); v != nil {
			n, err := strconv.Atoi(string(v))
			if err != nil {
				return fmt.Errorf("meta key %q: %w", metaKeyVectorDegraded, err)
			}
			cur = n
		}
		if err := b.Put([]byte(metaKeyVectorDegraded), []byte(strconv.Itoa(cur+1))); err != nil {
			return err
		}
		return b.Put([]byte(metaKeyVectorDegradedLast), []byte(
			strconv.Itoa(int(time.Now().Unix()))+"\x00"+msg))
	})
}

// ReadEmbeddingHealth reads the recorded embedding state from a database.
// Exported alongside ReadConsolidationCounters for the same reason: every
// surface that displays it reads the same numbers without owning the write
// logic.
func ReadEmbeddingHealth(db *bolt.DB) (EmbeddingHealth, error) {
	h := EmbeddingHealth{GuardState: "offline"}
	err := db.View(func(tx *bolt.Tx) error {
		r := readProviderRecord(tx)
		h.ProviderFamily, h.FamilyOrigin, h.RegisteredModel = r.family, r.origin, r.model
		if r.family == "" && r.route() != "" {
			h.ProviderFamily, h.FamilyOrigin = r.route(), "historical"
		}
		h.PendingVectors = pendingVectorCountTx(tx)
		h.VectorSearchDegraded = h.PendingVectors != 0
		b := tx.Bucket(bucketMeta)
		if b == nil {
			return nil
		}
		if v := b.Get([]byte("embed_dims")); v != nil {
			_ = json.Unmarshal(v, &h.EmbedDims)
		}
		if v := b.Get([]byte(metaKeyVectorDegraded)); v != nil {
			n, err := strconv.Atoi(string(v))
			if err == nil {
				h.DegradedFacts = n
			}
		}
		if v := b.Get([]byte(metaKeyVectorDegradedLast)); v != nil {
			h.LastDegradError = lastDegradedMessage(v)
		}
		if v := b.Get([]byte(metaKeyKeywordWrites)); v != nil {
			h.KeywordWrites, _ = strconv.Atoi(string(v))
		}
		return nil
	})
	if err != nil {
		return EmbeddingHealth{}, err
	}
	return h, nil
}

// lastDegradedMessage strips the timestamp prefix written by
// recordEmbedDegraded and returns the message part only.
func lastDegradedMessage(raw []byte) string {
	for i, c := range raw {
		if c == 0 {
			return string(raw[i+1:])
		}
	}
	return string(raw)
}

func (s *Store) describeProvider(h *EmbeddingHealth) {
	if s.embedder == nil {
		return
	}
	if s.unboundReadOnly {
		h.ProviderFamily, h.FamilyOrigin, h.RegisteredModel = "", "", ""
	}
	if h.FamilyOrigin == "historical" && s.inventory != nil && !s.hasLiveVectors() {
		h.ProviderFamily, h.FamilyOrigin = "", ""
	}
	switch p := s.embedder.(type) {
	case *embedding.KeywordProvider:
		h.GuardState = "keyword"
		return
	case *embedding.Automatic:
		reason, family := p.Reason(), p.Family()
		if family == "" {
			h.GuardState = reason
			if h.GuardState == "" {
				h.GuardState = "keyword"
			} else {
				h.VectorSearchDegraded = true
			}
			return
		}
		if h.ProviderFamily == "" {
			h.ProviderFamily, h.FamilyOrigin = family, p.Origin()
		}
	default:
		if family := embedding.Family(p); family == "" {
			h.ProviderFamily, h.FamilyOrigin = "", ""
		} else if h.ProviderFamily == "" {
			h.ProviderFamily, h.FamilyOrigin = family, "explicit"
		}
	}
	h.GuardState = "adopted"
	h.ActiveModel = s.activeModel()
}

// EmbeddingHealth reads this store's observed embedding state.
func (s *Store) EmbeddingHealth() (EmbeddingHealth, error) {
	health, err := ReadEmbeddingHealth(s.db)
	if err != nil {
		return health, err
	}
	s.describeProvider(&health)
	if unavailable, ok := s.vectors.(unavailableVectorStore); ok {
		health.VectorSearchDegraded = true
		if s.nativeVectors {
			health.VectorIndex = &VectorIndexHealth{State: "unavailable", Error: unavailable.cause.Error()}
		}
		return health, nil
	}
	index, ok := s.vectors.(*chromemVectorStore)
	if !ok || !s.nativeVectors {
		return health, nil
	}
	if s.nativeBuild == nil {
		health.VectorIndex = &VectorIndexHealth{State: "disabled"}
		return health, nil
	}
	vi := &VectorIndexHealth{State: "built"}
	seen := map[string]bool{}
	var names []string
	for _, ns := range index.namespaces() {
		seen[ns] = true
		names = append(names, ns)
	}
	for ns := range s.nativeBuild {
		if !seen[ns] {
			seen[ns] = true
			names = append(names, ns)
		}
	}
	if v := s.inventory; v != nil {
		v.mu.RLock()
		for ns := range v.unembedded {
			if !seen[ns] {
				names = append(names, ns)
			}
		}
		v.mu.RUnlock()
	}
	sort.Strings(names)
	stored := health.EmbedDims
	declared := 0
	if s.route.dims > 0 && s.builtInProvider() {
		declared = s.route.dims
	} else if s.embedder != nil {
		declared = s.embedder.Dimensions()
	}
	for _, ns := range names {
		st := s.nativeBuild[ns]
		if st == nil {
			st = &nativeBuildStats{} // namespace first written after open
		}
		groups := index.groupSizes(ns)
		nh := VectorNamespaceHealth{
			Namespace: ns, Groups: groups, Incomplete: len(groups) > 1 || index.excluded.any(ns),
			Unembedded: s.unembeddedCount(ns),
			Facts:      st.Facts, JSONFallbacks: st.Fallbacks, Undecodable: st.Undecodable, IdentityMismatch: st.IdentityMismatch,
		}
		// A provider whose declared dimension differs from the one recorded
		// has not re-embedded this store yet (a read-only open after a
		// switch): its queries will not find the stored vectors' group.
		if len(groups) > 0 && declared > 0 && stored > 0 && declared != stored {
			nh.Incomplete = true
		}
		health.VectorSearchDegraded = health.VectorSearchDegraded || nh.Incomplete ||
			nh.Unembedded > 0 && s.hasEmbeddingProvider()
		vi.Namespaces = append(vi.Namespaces, nh)
	}
	if m := s.nativeMigration; m.Missing > 0 {
		vi.Migration = &VectorMigrationHealth{
			Remaining: m.Missing - m.Migrated, Migrated: m.Migrated, Skipped: m.Skipped,
			NeedBytes: m.NeedBytes, FreeBytes: m.FreeBytes,
		}
		if m.Err != nil {
			vi.Migration.Error = m.Err.Error()
		}
	}
	health.VectorIndex = vi
	return health, nil
}

// CountEmbeddings counts live, non-blank content facts across all agents
// and reports how many of those facts carry a vector.
func (s *Store) CountEmbeddings() (withVector, total int, err error) {
	agents, err := s.ListAgents()
	if err != nil {
		return 0, 0, err
	}
	for _, a := range agents {
		facts, err := s.List(a)
		if err != nil {
			return 0, 0, err
		}
		for _, f := range facts {
			if !f.Embeddable() || f.IsSuperseded() || strings.TrimSpace(f.Text) == "" {
				continue
			}
			total++
			if len(f.Embedding) > 0 {
				withVector++
			}
		}
	}
	return withVector, total, nil
}
