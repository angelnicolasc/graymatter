package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/angelnicolasc/graymatter/pkg/embedding"
)

var (
	bucketFacts         = []byte("facts")
	bucketSessions      = []byte("sessions")
	bucketMeta          = []byte("meta")
	bucketAgents        = []byte("agents")
	bucketPendingVector = []byte("pending_vector")
	// bucketKGExtracted is the extraction watermark (A7): key
	// "<agentID>\x00<factID>" → text signature of the last successfully
	// extracted version of the fact, so consolidation passes are incremental.
	bucketKGExtracted = []byte("kg_extracted")
	// bucketReformPending holds one pendingMiss per agent, for usage-alias
	// learning: the content
	// terms of the latest query whose match came back weak, waiting for the
	// strong query that answers it. Key agentID → JSON.
	bucketReformPending = []byte("reform_pending")
	// bucketReformPairs accumulates reformulation-pair evidence: key
	// "<agentID>\x00<termA>\x00<termB>" (terms sorted) → JSON count+lastAt.
	// A pair promoted at the pre-registered threshold becomes a usage alias.
	bucketReformPairs = []byte("reform_pairs")

	// ErrStoreReadOnly is returned by mutating methods when the store was opened
	// in read-only mode (e.g. another process holds the write lock).
	ErrStoreReadOnly = errors.New("store is read-only")
)

// boltOpenTimeout is the maximum time bolt.Open waits to acquire the file lock.
// Overridable in tests to speed up lock-contention scenarios.
var boltOpenTimeout = 2 * time.Second

// SharedAgentID is the reserved agent ID for the shared memory namespace.
// Facts stored here are readable by all agents via RecallShared and RecallAll.
//
// Concurrency note: bbolt serialises concurrent write access via a file-level
// lock. Multiple processes writing shared memory will serialise, not race.
// Concurrent reads are always safe.
const SharedAgentID = "__shared__"

// StoreConfig is passed to Open to configure the Store.
type StoreConfig struct {
	// MaxQuoteBytes limits new literal citations. Zero uses 2048 bytes.
	MaxQuoteBytes int
	DataDir       string
	Embedder      embedding.Provider
	DecayHalfLife time.Duration

	// VectorBackend overrides the default chromem-go vector store.
	// If nil, the native index is built in memory from the embeddings stored
	// in gray.db on every open, and never written to disk on its own.
	// Use this to plug in Qdrant, Weaviate, pgvector, or any VectorStore impl.
	VectorBackend VectorStore

	// OnOpenProgress, if set, receives the progress of the long steps of Open
	// (migration, index construction and provider reconciliation). Returning
	// an error stops Open at the next safe point, between two migration
	// batches or between two facts of the build, and Open returns an error
	// that wraps ErrOpenAborted. Committed migration batches stay.
	// The callback runs synchronously and can run inside a transaction.
	// It must not access this store. A writable open that fails after taking
	// the lock sends a final notification with Err set before releasing it.
	OnOpenProgress func(OpenProgress) error

	// MaxAsyncConsolidations bounds concurrent background consolidations.
	// 0 is normalised to 2 by Open().
	MaxAsyncConsolidations int

	// OnConsolidateError is called when an async consolidation goroutine errors.
	// If nil, errors are discarded. Must be safe for concurrent use.
	OnConsolidateError func(agentID string, err error)

	// OnVectorIndexError is called when an inline vector upsert fails after the
	// bbolt write has already committed. The fact remains in the pending-vector
	// queue and will be retried by the background reconciler. Must be safe for
	// concurrent use.
	OnVectorIndexError func(agentID, factID string, err error)

	// VectorReconcileInterval controls how often the background reconciler
	// drains the pending-vector queue. 0 disables the background loop entirely
	// (Open() still runs one drain at startup).
	VectorReconcileInterval time.Duration

	// ReadOnly opens the store in read-only mode from the start, skipping all
	// mutating operations. When false (default), Open() automatically falls back
	// to read-only if the write lock is held by another process.
	ReadOnly bool

	// StrictWrite disables the automatic read-only fallback: if the write lock
	// cannot be acquired, Open fails immediately with the lock-holder error
	// instead of degrading. The daemon uses this — a store owner that silently
	// came up read-only would break every connected client. Mutually exclusive
	// with ReadOnly (StrictWrite wins).
	StrictWrite bool

	// DeferSubjectViews skips preloading subject views during Open. The first
	// access that needs a namespace's view builds it in its own transaction
	// and reports any failure to start that read transaction.
	DeferSubjectViews bool

	// Overrides used to drive retries and cancellation at transaction boundaries.
	providerTicks          func(context.Context, time.Duration) <-chan time.Time
	beforeProviderCommit   func()
	beforeConversionCommit func(ns, id string) error
	afterConversionCommit  func(ns, id string) error

	// SignalWeights sets how much each retrieval signal contributes to the
	// fused ranking. nil — the zero value, and what every caller before
	// v0.10.0 passes — means DefaultSignalWeights(), which is bit-for-bit the
	// behaviour that was hardcoded until then.
	//
	// Set it to run the ranking as something other than a hybrid: all weight
	// on Recency turns Recall into a sliding window over the K most recent
	// facts, all weight on Keyword ignores age entirely. See
	// docs/decisions/006-configurable-signal-weights.md.
	SignalWeights *SignalWeights

	// ConfidenceWeight is the per-store default for confidence preference.
	// Zero preserves the legacy ranking. Valid values are finite in [0, 0.5].
	ConfidenceWeight float64

	// StemKeywords folds English morphology into the keyword signal, so a
	// question about "backups" reaches a fact about "backup retention" and one
	// about a "pager rotation" reaches "rotations were stretched". Three of the
	// eight probes the keyword ranker missed on the revision harness failed on
	// exactly that and nothing else.
	//
	// The zero value is off, and the PRODUCT default is on: graymatter.Config
	// sets it (GRAYMATTER_STEM_KEYWORDS=0 opts out). The two disagree on
	// purpose — a zero-value StoreConfig means "nothing configured", and every
	// suite in this package pins ranking against that unconfigured baseline.
	//
	// It ships on because the delta was measured on a corpus it was not
	// designed against: 25/35 -> 29/35 at 5k, 10k and 30k facts, winning four
	// queries and losing none. The strict-subset property is the revert
	// criterion (benchmarks/retrieval_quality/stem_ab_test.go).
	//
	// The cost is the scan path, measured at +61-90% across two machines. On
	// the candidate-set path it is free on both: the index stems the corpus at
	// write time and only the query at read time. Pure Go — no model, no download, no cgo
	// (pkg/memory/stem.go).
	StemKeywords bool

	// UsageAliasLearning lets the store promote its own vocabulary
	// from observed reformulation pairs (weak match followed by a strong one
	// from the same agent), with no agent action and no server-side semantics
	// — the LLM's reformulation is the semantic decision, the store only
	// counts evidence and promotes on the second independent observation.
	//
	// Off by default, and it stayed off where StemKeywords did not: measured
	// against real agent reformulations rather than a scripted one, opening
	// the affinity gate is worth +2 families out of 40 and promotes about one
	// junk pair in three. The mechanism earned its place in the tree; it did
	// not earn the default. See pkg/memory/usagealias.go
	// for the guardrails (k=2, one pending miss per agent, TTL, df filters,
	// AliasSource="usage" so autonomy cannot masquerade as curation).
	UsageAliasLearning bool

	// UsageAliasAffinityMin sets how much lexical affinity an unknown word
	// needs with the working word before a usage alias promotes: the minimum
	// common leading prefix, in characters.
	//
	// 0 (the zero value) normalizes to 3 at Open: the conservative
	// morphology-only gate, where co-occurrence evidence cannot distinguish a
	// real bridge from sentence scaffolding, so without affinity the store
	// would promote "who = payments" from a repeated question shape.
	// -1 disables the gate: the store then learns the synonym class from
	// single-gap evidence — the class real agents actually reformulate by,
	// at a pollution risk measured by classifying every promoted pair over a
	// blind evaluation corpus. Explicit positive values set a custom prefix
	// threshold.
	UsageAliasAffinityMin int

	// CandidateRetrieval routes recall through the candidate-set index
	// (pkg/memory/index.go) instead of loading and re-tokenising every fact
	// per query. The ranking is identical by construction and by test — the
	// index changes what gets read, never what gets scored — and the store
	// falls back to the scan whenever the index cannot answer.
	//
	// The zero value is off, and the PRODUCT default is on: both of its gates
	// went green on two machines (the numbers live on graymatter.Config). The
	// two disagree on purpose, as they do on StemKeywords — a zero-value
	// StoreConfig means "nothing configured", and every suite in this package
	// pins ranking against that unconfigured baseline.
	CandidateRetrieval bool

	// MinRelevance drops results scoring below this fraction of the best
	// score in the same result set. 0 — the zero value — disables the cut
	// and returns exactly topK, which is the pre-v0.10.0 contract.
	//
	// The threshold is relative because RRF scores are not comparable across
	// stores: the same fact scores differently depending on how many facts
	// were ranked alongside it, so an absolute cutoff would quietly mean
	// something different as a store grows. 0.5 keeps results at least half as
	// strong as the best match; the best match always survives.
	MinRelevance float64

	// OnRecall, if non-nil, is called after each Recall with timing and count.
	OnRecall func(agentID, query string, resultCount int, duration time.Duration)

	// OnPut, if non-nil, is called after each successful Put.
	OnPut func(agentID, factID string, duration time.Duration)

	// Logger receives structured log events. Uses log.Default() if nil.
	Logger interface {
		Printf(format string, v ...any)
	}
}

// GraphAccessor is a narrow interface that pkg/memory uses to interact with
// the knowledge graph without importing pkg/kg (prevents import cycles).
type GraphAccessor interface {
	// Upsert inserts or updates a node in the graph.
	UpsertNode(id, label, entityType string) error
	// NeighborTexts returns text labels of nodes reachable from nodeID within depth hops.
	NeighborTexts(nodeID string, depth int) ([]string, error)
}

// EntityExtractorAccessor extracts entities from a text string.
// Implemented by pkg/kg.EntityExtractor.
type EntityExtractorAccessor interface {
	ExtractIDs(text string) ([]string, error) // returns canonical node IDs
}

// EntityRef carries the identity and classification of one extracted entity.
type EntityRef struct {
	ID         string
	Label      string
	EntityType string
}

// EntityLink is a co-mention relationship between two extracted entities.
// Sources carries the fact IDs that produced the link (set by consolidation).
type EntityLink struct {
	From     string
	To       string
	Relation string
	Sources  []string
}

// TypedEntityExtractor is an optional capability: extractors that preserve
// the label and entity type of each entity, and produce co-mention links,
// implement this in addition to EntityExtractorAccessor. Consolidation uses
// it when present; when absent, the legacy ID-only path runs unchanged.
//
// Added in v0.12.0.
type TypedEntityExtractor interface {
	ExtractTyped(text string) ([]EntityRef, []EntityLink, error)
}

// EdgeWriter is an optional graph capability: the ability to create edges.
// The knowledge-graph adapter implements it; consolidation uses it only when
// the extractor also implements TypedEntityExtractor.
//
// Added in v0.12.0.
type EdgeWriter interface {
	// LinkEdges persists the given co-mention links, attributing them to
	// sourceFactID so every connection keeps its receipts.
	LinkEdges(links []EntityLink, sourceFactID string) error
}

// Store is the central storage layer. It combines bbolt for durable
// structured storage with a pluggable VectorStore for similarity search.
// All public methods are safe for concurrent use.
type Store struct {
	// idxVerified remembers which agents this process has already checked the
	// expensive way (a full key count against the facts bucket). The check
	// exists to catch a write path that bypassed index maintenance — a
	// code-level mistake — so paying for it once per process is enough, and
	// paying for it per recall would reintroduce the O(N) the index removes.
	idxVerified   map[string]bool
	idxVerifiedMu sync.Mutex

	// spine caches each agent's ordered recency spine against the index write
	// counter. See recall_indexed.go.
	spine      map[string]spineSnapshot
	partitions map[string]partitionSnapshot
	spineMu    sync.RWMutex

	// Exact subject and short-ID projections for one committed bbolt snapshot.
	subjectReadMu    sync.Mutex
	subjectReadTx    int
	subjectReadViews map[string]subjectReadView

	db       *bolt.DB
	vectors  VectorStore
	embedder embedding.Provider
	cfg      StoreConfig
	readOnly bool

	// nativeVectors is set when the store uses the native index, which the
	// single fact-row write path keeps in step through the binary vector
	// bucket. nativeBuild and nativeMigration record what Open found.
	nativeVectors   bool
	nativeBuild     map[string]*nativeBuildStats
	nativeMigration nativeMigrationReport
	inventory       *vectorInventory
	route           vectorRoute
	model           modelRecord
	unboundReadOnly bool

	mu sync.RWMutex

	// now reads the wall clock. It exists so tests can freeze time.
	//
	// Three things the store computes are functions of "what time is it":
	// a new fact's CreatedAt/AccessedAt, the recency signal in Recall, and
	// the decay exponent in Consolidate. On the real clock all three drift
	// between runs, which makes byte-for-byte comparison of store output
	// impossible — and the drift is not float noise: decay is 2^(-dt/30d),
	// so a second of separation between writing a corpus and consolidating
	// it moves every weight by ~2.7e-7 relative. That is hundreds of times
	// larger than any plausible rounding tolerance, so a golden test would
	// flake rather than hold.
	//
	// Set to time.Now by Open() and never nil. Assign before any concurrent
	// use; it is not guarded, because production never writes it.
	//
	// Deliberately NOT used for the elapsed-time measurements that feed
	// OnRecall and OnPut. Those are stopwatches, not clock reads — a frozen
	// clock would report every operation as taking zero.
	now func() time.Time

	// debugRanking, if non-nil, receives the fused ranking from Recall before
	// topK truncation. Test-only seam; production never sets it, and nothing
	// reads it outside pkg/memory. See the call site in recall.go for why the
	// golden fixture needs the scores and not just the resulting order.
	debugRanking func(query string, ranked []scored)

	// graph and extractor are set via SetKG after Open().
	// They are optional; Consolidate and Recall work without them.
	graph            GraphAccessor
	extractor        EntityExtractorAccessor
	graphMaintenance GraphAccessor

	// Serializes delivery when the graph uses a separate database.
	graphDeliveryMu sync.Mutex

	// Goroutine lifecycle. All goroutines launched by Store must acquire sema
	// and register with wg before doing work. Close() cancels shutdownCtx,
	// then waits for wg to reach zero before closing bbolt.
	shutdownCtx    context.Context
	shutdownCancel context.CancelFunc
	wg             sync.WaitGroup
	sema           chan struct{} // bounded semaphore; cap = MaxAsyncConsolidations
}

// Open creates or opens the GrayMatter store at cfg.DataDir.
func Open(cfg StoreConfig) (_ *Store, openErr error) {
	if cfg.MaxQuoteBytes < 0 {
		return nil, errors.New("MaxQuoteBytes must not be negative")
	}
	if cfg.MaxQuoteBytes == 0 {
		cfg.MaxQuoteBytes = DefaultMaxQuoteBytes
	}
	if err := (RecallOptions{ConfidenceWeight: &cfg.ConfidenceWeight}).Validate(); err != nil {
		return nil, err
	}
	if cfg.MaxAsyncConsolidations <= 0 {
		cfg.MaxAsyncConsolidations = 2
	}

	dbPath := filepath.Join(cfg.DataDir, "gray.db")
	auto, automatic := cfg.Embedder.(*embedding.Automatic)
	var prepared *embedding.PreparedSelection
	var beforeCreate func() error
	if automatic {
		beforeCreate = func() error {
			choice, err := auto.Prepare(context.Background(), embedding.StoreIdentity{})
			if err != nil {
				return err
			}
			prepared = choice
			return nil
		}
	}
	db, readOnly, err := openBoltDB(dbPath, cfg.ReadOnly, cfg.StrictWrite, beforeCreate)
	if err != nil {
		return nil, err
	}

	if prepared != nil {
		// Exclusive creation protects the probe-to-create interval. A
		// different opener can still win the file lock after creation.
		if err := verifyNewStore(db); err != nil {
			_ = db.Close()
			return nil, err
		}
	}

	progress := openProgressFunc(cfg.OnOpenProgress)
	var opened *Store
	// Publish a failure while the writer still owns the database. A new
	// writer can replace the progress file as soon as Close releases it.
	defer func() {
		if openErr == nil {
			return
		}
		if !readOnly && progress != nil {
			if err := progress(OpenProgress{Phase: "failed", Err: openErr}); err != nil {
				openErr = errors.Join(openErr, err)
			}
		}
		if opened != nil {
			_ = opened.Close()
		} else {
			_ = db.Close()
		}
	}()
	if !readOnly {
		if err := progress.report(OpenProgress{Phase: "opening", Scanning: true}); err != nil {
			return nil, err
		}
	}

	// Use the caller-supplied vector backend, or build the native index in
	// memory from gray.db. A writable open first migrates whatever lacks a
	// current binary vector mark.
	record, route, err := routeAtOpen(db, cfg.Embedder)
	if err != nil {
		return nil, fmt.Errorf("read embedding provider: %w", err)
	}
	vectors := cfg.VectorBackend
	native := vectors == nil
	var nativeBuild map[string]*nativeBuildStats
	var nativeMigration nativeMigrationReport
	// A provider can learn its dimensions on the first request. Only the
	// built-in keyword provider and a missing provider rule out vectors.
	_, keywordOnly := cfg.Embedder.(*embedding.KeywordProvider)
	skipIndex := native && (cfg.Embedder == nil || keywordOnly)
	var live bool
	var migration migrationPlan
	if !readOnly {
		if automatic && prepared == nil {
			// The lock now protects the actual contents. Finish the read
			// transaction before probing, and validate before any update.
			if native {
				migration, err = scanMigration(db, progress, true)
				live = migration.live
			} else {
				live, err = storedProviderHistory(db)
			}
			if err != nil {
				return nil, fmt.Errorf("read vector history: %w", err)
			}
			prepared, err = auto.Prepare(context.Background(), record.identity(live))
			if err != nil {
				return nil, err
			}
		}
		// Ensure top-level buckets exist.
		if err := db.Update(func(tx *bolt.Tx) error {
			for _, name := range [][]byte{bucketFacts, bucketSessions, bucketMeta, bucketAgents, bucketPendingVector, bucketKGExtracted} {
				if _, err := tx.CreateBucketIfNotExists(name); err != nil {
					return err
				}
			}
			if err := walkLineageNamespaces(tx.Bucket(bucketCitations), "", func(ns string, _ *bolt.Bucket) error {
				_, err := pruneCitationsTx(tx, ns)
				return err
			}); err != nil {
				return err
			}
			return nil
		}); err != nil {
			return nil, fmt.Errorf("init buckets: %w", err)
		}
	}

	if skipIndex {
		// Keep an empty backend for the store's normal write and close paths.
		vectors = newMemoryVectorStore()
	} else if native {
		if !readOnly {
			if automatic {
				nativeMigration, err = migration.apply(cfg.DataDir, db, progress)
			} else {
				nativeMigration, err = migrateNativeVectors(cfg.DataDir, db, progress)
			}
			if err != nil {
				return nil, err
			}
		}
		index := newMemoryVectorStore()
		index.route = route
		buildProgress := progress
		if nativeMigration.Skipped != "" && progress != nil {
			buildProgress = func(p OpenProgress) error {
				p.JSONFallback = true
				return progress(p)
			}
		}
		nativeBuild, err = buildNativeIndex(db, index, buildProgress)
		switch {
		case errors.Is(err, ErrOpenAborted):
			return nil, err
		case err != nil:
			// A partial build cannot establish that the store is empty.
			nativeBuild = nil
			vectors = unavailableVectorStore{cause: fmt.Errorf("native vector index unavailable: %w", err)}
		default:
			vectors = index
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	// UsageAliasAffinityMin normalizes 0 (the zero value) to 3 — the measured
	// conservative gate — so the zero-value StoreConfig keeps the
	// morphology-only behaviour every evaluation run used. -1 disables the gate
	// entirely: the synonym-class measured mode, at a documented pollution
	// cost.
	if cfg.UsageAliasAffinityMin == 0 {
		cfg.UsageAliasAffinityMin = 3
	}
	s := &Store{
		db:             db,
		vectors:        vectors,
		embedder:       cfg.Embedder,
		cfg:            cfg,
		readOnly:       readOnly,
		now:            time.Now,
		shutdownCtx:    ctx,
		shutdownCancel: cancel,
		sema:           make(chan struct{}, cfg.MaxAsyncConsolidations),

		nativeVectors:   native,
		route:           route,
		nativeBuild:     nativeBuild,
		nativeMigration: nativeMigration,
		inventory:       newVectorInventory(nativeBuild),
	}

	opened = s
	s.model.current.Store(&record.model)
	_, vectorsUnavailable := vectors.(unavailableVectorStore)

	// The native index no longer reads vectors/. Retire it, and any
	// quarantine 0.21.0 left, before the store serves.
	if native && !readOnly {
		retireLegacyVectors(cfg.DataDir)
	}

	// Hydrate known agent IDs so collections are ready.
	if !readOnly && !skipIndex {
		_ = s.loadAgents()
	}

	var switched bool
	if automatic || route.family != "" {
		if !readOnly && vectorsUnavailable && record.converting {
			// There will be no drain or reconciliation pass. Keep a prior
			// pause in place until the index can accept confirmed vectors.
			if err := progress.report(OpenProgress{
				Phase: "reembedding", Provider: record.family, Previous: record.previous,
				Adopted: true, Unavailable: true,
			}); err != nil {
				return nil, err
			}
		}
		if prepared == nil {
			live, err = s.liveProviderHistory()
			if err != nil {
				return nil, fmt.Errorf("read vector history: %w", err)
			}
		}
		switched, err = s.prepareBuiltIn(record, route, live, prepared, progress)
		if err != nil {
			return nil, err
		}
	} else if !readOnly && !skipIndex && cfg.Embedder != nil {
		// Keep the dimension-based behavior of caller-supplied providers.
		switched, err = s.prepareEmbeddingProvider(cfg.Embedder, progress)
		if err != nil {
			return nil, err
		}
	}

	if !readOnly {
		// Drain any vector writes that did not complete on the previous run
		// (crash between bbolt commit and vector upsert, or transient failures)
		// - and, after a provider switch, the full re-index queued above.
		if !skipIndex && !vectorsUnavailable {
			if err := s.drainVectors(progress, switched); err != nil {
				return nil, err
			}
		}

		// Expire reformulation pairs that never reached the promotion
		// threshold within their evidence window: stale evidence must
		// not promote vocabulary months later.
		s.pruneReformPairs()
	}
	if !cfg.DeferSubjectViews {
		if err := s.initSubjectReadViews(); err != nil {
			return nil, fmt.Errorf("verify subject read views: %w", err)
		}
	}
	if !readOnly {
		// Background reconcile loop: retries pending vectors on a cadence so the
		// inconsistency window collapses to at most VectorReconcileInterval rather
		// than "until next process restart". Disabled when the interval is 0.
		if cfg.VectorReconcileInterval > 0 && !skipIndex && !vectorsUnavailable {
			s.wg.Add(1)
			go s.vectorReconcileLoop(cfg.VectorReconcileInterval)
		}
		// Delete the retired index in the background, so Open does not wait
		// for it. Close cancels it between files.
		if native {
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				purgeVectorTrash(s.shutdownCtx, cfg.DataDir)
			}()
		}
	}

	s.startProviderRetry()
	return s, nil
}

// openBoltDB opens the bbolt database at path. If forceRO is true it opens
// directly in read-only mode. Otherwise it attempts a normal write open; on
// lock timeout it falls back to read-only and returns isReadOnly=true —
// unless strictWrite is set, in which case the lock timeout is surfaced
// immediately (daemon mode must never come up degraded). If both modes fail
// a descriptive error is returned.
func openBoltDB(path string, forceRO, strictWrite bool, beforeCreate func() error) (db *bolt.DB, isReadOnly bool, err error) {
	// Read-only opens must never recreate a file that disappeared while
	// waiting for the writer, including on the timeout fallback path.
	readOptions := &bolt.Options{ReadOnly: true, Timeout: boltOpenTimeout,
		OpenFile: func(name string, _ int, _ os.FileMode) (*os.File, error) { return os.Open(name) },
	}
	if forceRO && !strictWrite {
		db, err = bolt.Open(path, 0o600, readOptions)
		if err != nil {
			return nil, false, fmt.Errorf("open bbolt read-only: %w", err)
		}
		return db, true, nil
	}

	options := &bolt.Options{Timeout: boltOpenTimeout}
	if beforeCreate != nil {
		options.OpenFile = createOnlyAfterProviderSelection(beforeCreate)
	}
	db, err = bolt.Open(path, 0o600, options)
	if err == nil {
		return db, false, nil
	}
	if !errors.Is(err, bolt.ErrTimeout) {
		return nil, false, fmt.Errorf("open bbolt: %w", err)
	}
	if strictWrite {
		return nil, false, fmt.Errorf(
			"gray.db is locked by another process (strict-write open refused to degrade): %w", err)
	}

	// Write lock held by another process; fall back to read-only.
	db, err = bolt.Open(path, 0o600, readOptions)
	if err != nil {
		return nil, false, fmt.Errorf(
			"gray.db is locked by another process and could not be opened read-only either: %w", err)
	}
	return db, true, nil
}

// NativeVectorIndexInMemory reports whether the store uses the native vector
// index, built in memory from gray.db at open, rather than a VectorBackend.
func (s *Store) NativeVectorIndexInMemory() bool { return s.nativeVectors }

// IsReadOnly reports whether the store was opened in read-only mode.
func (s *Store) IsReadOnly() bool { return s.readOnly }

// Put stores a new observation for agentID.
//
// Durability model:
//  1. Compute embedding (best-effort; on failure the fact is keyword-only
//     and the failure is recorded in the store's embedding health, so a
//     broken backend is visible via EmbeddingHealth / doctor --embeddings
//     instead of being indistinguishable from an empty store).
//  2. Single bbolt transaction commits the fact AND, if an embedding exists,
//     a marker in bucketPendingVector. The marker is the durable "this still
//     needs to land in the vector store" intent.
//  3. Inline vector upsert. On success the marker is cleared. On failure the
//     marker remains and the background reconciler will retry it; the caller
//     still sees nil because bbolt is the source of truth.
//
// PutConfident stores a fact with an explicit epistemic confidence:
// "verified", "inferred" or "unverified" ("" defaults to inferred). The
// Empty retains the legacy representation with effective inferred confidence.
// Confidence never affects decay or pruning.
//
// Added in v0.12.0.
func (s *Store) PutConfident(ctx context.Context, agentID, text, confidence string) error {
	switch confidence {
	case "", "verified", "inferred", "unverified":
	default:
		return fmt.Errorf("confidence must be verified|inferred|unverified, got %q", confidence)
	}
	options := WriteOptions{}
	if confidence != "" {
		options.Confidence = &confidence
	}
	_, err := s.PutWithOptionsReturningFact(ctx, agentID, text, options)
	return err
}

// This closes the crash window between the bbolt write and the vector write:
// after a crash, reconcileVectors() at Open() drains the pending bucket.
func (s *Store) Put(ctx context.Context, agentID, text string) error {
	_, err := s.PutReturningFact(ctx, agentID, text)
	return err
}

// PutReturningFact writes a fact and returns the exact value committed. It is
// the identity-preserving counterpart to Put for callers that must persist a
// reference to their own write without rediscovering it through List.
func (s *Store) PutReturningFact(ctx context.Context, agentID, text string) (Fact, error) {
	return s.PutWithOptionsReturningFact(ctx, agentID, text, WriteOptions{})
}

// PutWithOptionsReturningFact commits text and confidence together, returning
// the exact durable fact. Invalid options fail before embedding or store access.
func (s *Store) PutWithOptionsReturningFact(ctx context.Context, agentID, text string, options WriteOptions) (Fact, error) {
	if options.HasSubjectIntent() {
		facts, err := s.PutManyReturningFacts(ctx, agentID, []WriteFact{{Text: text, Options: options}})
		if err != nil {
			return Fact{}, err
		}
		return facts[0], nil
	}
	return s.putReturningFactPrepared(ctx, agentID, text, KindFact, "", options, nil)
}

// putReturningFact is the single durable write path: it commits the fact and
// returns exactly what landed, so callers never have to find their own write
// again by scanning.
func (s *Store) putReturningFact(ctx context.Context, agentID, text string) (Fact, error) {
	return s.putReturningFactKind(ctx, agentID, text, KindFact, "")
}

// putReturningFactKind is putReturningFact with the fact's kind and alias
// source. Alias facts skip the embedder on purpose: they are lexical glue,
// never injectable, and a vector entry for one could only ever contribute a
// rank nobody reads.
func (s *Store) putReturningFactKind(ctx context.Context, agentID, text, kind, source string) (Fact, error) {
	return s.putReturningFactPrepared(ctx, agentID, text, kind, source, WriteOptions{}, nil)
}

// prepare runs in the new fact's write transaction before the first durable
// write. Derived writes use it to validate their source snapshot and stamp the
// conservative label without a transient unlabeled fact.
func (s *Store) putReturningFactPrepared(ctx context.Context, agentID, text, kind, source string, options WriteOptions, prepare func(*bolt.Tx, *Fact) error) (Fact, error) {
	options = options.Clone()
	if err := s.validateCitationOptions(options); err != nil {
		return Fact{}, err
	}
	if s.readOnly {
		return Fact{}, ErrStoreReadOnly
	}
	if err := ctx.Err(); err != nil {
		return Fact{}, err
	}
	start := time.Now()

	var emb []float32
	var embedErr error
	keyword := automaticKeyword(s.embedder)
	if (Fact{Kind: kind}).Embeddable() && s.embedder != nil {
		emb, embedErr = s.embedder.Embed(ctx, text)
		if embedErr != nil {
			emb = nil
		}
	}

	f := newFact(agentID, text, emb, s.now())
	f.Kind = kind
	f.AliasSource = source
	if options.Confidence != nil {
		f.Confidence = *options.Confidence
	}
	hasEmbedding := len(emb) > 0

	if err := s.updateSubjectReadView(agentID, true, func(tx *bolt.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if prepare != nil {
			if err := prepare(tx, &f); err != nil {
				return err
			}
		}
		var citationAdded int64
		if err := s.recordCitationTx(tx, &f, options, &citationAdded); err != nil {
			return err
		}
		if options.HasEvidence() {
			if err := checkEvidenceQuotaTx(tx, agentID, citationAdded); err != nil {
				return err
			}
		}
		b, err := tx.Bucket(bucketFacts).CreateBucketIfNotExists([]byte(agentID))
		if err != nil {
			return err
		}
		if err := s.writeNewFactTx(tx, b, agentID, f, keyword && embedErr == nil); err != nil {
			return err
		}
		if err := tx.Bucket(bucketAgents).Put([]byte(agentID), []byte("1")); err != nil {
			return err
		}
		// Candidate-set index. Inside the fact's own transaction, so the
		// index can never be durable while the fact is not, or the reverse.
		//
		// Only when the store actually reads through it. Maintaining it
		// unconditionally would have been simpler and was the first shape,
		// but it made every write on every store pay for a path that is off
		// by default — measured at roughly double the Put latency — and a
		// store nobody opted in for should cost exactly what it cost before
		// this file existed. Invalidate any previous index when maintenance
		// is off: a delete followed by a put can preserve the old fact count,
		// so count checking alone cannot make re-enabling retrieval safe.
		if s.cfg.CandidateRetrieval {
			if err := idxAddFact(tx, f, s.cfg.StemKeywords); err != nil {
				return err
			}
			if err := idxBumpCount(tx, agentID, +1, s.cfg.StemKeywords); err != nil {
				return err
			}
		} else if err := idxInvalidate(tx, agentID); err != nil {
			return err
		}
		if hasEmbedding {
			pb, err := tx.Bucket(bucketPendingVector).CreateBucketIfNotExists([]byte(agentID))
			if err != nil {
				return err
			}
			if err := pb.Put([]byte(f.ID), []byte{1}); err != nil {
				return err
			}
		}
		return ctx.Err()
	}); err != nil {
		return Fact{}, fmt.Errorf("put fact: %w", err)
	}

	if hasEmbedding {
		if !s.builtInProvider() {
			s.recordEmbedDimensions(len(emb))
		}
		if err := s.addToVector(ctx, agentID, f); err != nil {
			if s.cfg.OnVectorIndexError != nil {
				s.cfg.OnVectorIndexError(agentID, f.ID, err)
			}
		} else {
			s.clearPendingVector(agentID, f.ID)
		}
	} else if embedErr != nil {
		// The fact is durably keyword-only. Record the degradation so the
		// failure surfaces in EmbeddingHealth instead of vanishing; a
		// diagnostic counter must never fail the write it describes.
		recordEmbedDegraded(s.db, embedErr)
	}

	if s.cfg.OnPut != nil {
		s.cfg.OnPut(agentID, f.ID, time.Since(start))
	}
	return f, nil
}

// Delete immediately removes the canonical row regardless of its weight, pin,
// or retirement status. It removes graph support and the extraction watermark.
// Other owners can retain an immutable evidence snapshot.
func (s *Store) Delete(agentID, factID string) error {
	if s.readOnly {
		return ErrStoreReadOnly
	}
	return s.updateSubjectReadView(agentID, true, func(tx *bolt.Tx) error {
		isLineageHead := lineageHeadKey(tx, agentID, factID) != ""
		if err := s.deleteFactTx(tx, agentID, factID); err != nil {
			return err
		}
		if isLineageHead {
			return collectLineageTx(tx, agentID, s.now().UTC())
		}
		return nil
	})
}

func (s *Store) deleteFactTx(tx *bolt.Tx, agentID, factID string) error {
	b := tx.Bucket(bucketFacts).Bucket([]byte(agentID))
	if b == nil || b.Get([]byte(factID)) == nil {
		return nil
	}
	if err := s.closeSubjectsForFactTx(tx, agentID, factID); err != nil {
		return err
	}
	if err := s.invalidateGraphSupportTx(tx, agentID, factID); err != nil {
		return err
	}
	// Erase derived entries before losing the canonical text.
	if s.cfg.CandidateRetrieval {
		old, err := unmarshalFactLite(b.Get([]byte(factID)))
		if err != nil {
			return err
		}
		if err := idxRemoveFact(tx, old, s.cfg.StemKeywords); err != nil {
			return err
		}
	}
	if err := s.deleteFactRowTx(tx, b, agentID, factID); err != nil {
		return err
	}
	if s.cfg.CandidateRetrieval {
		if err := idxBumpCount(tx, agentID, -1, s.cfg.StemKeywords); err != nil {
			return err
		}
	} else if err := idxInvalidate(tx, agentID); err != nil {
		return err
	}
	if kb := tx.Bucket(bucketKGExtracted); kb != nil {
		return kb.Delete([]byte(agentID + "\x00" + factID))
	}
	return nil
}

// List returns all facts for agentID, sorted newest first.
func (s *Store) List(agentID string) ([]Fact, error) {
	var facts []Fact
	if err := s.viewForSubjectRead(func(tx *bolt.Tx) error {
		parent := tx.Bucket(bucketFacts)
		if parent == nil {
			// Read-only open of an empty or pre-bucketing database: there are
			// no facts by definition, and a crash here would turn a harmless
			// inspection into a process kill.
			return s.hydrateSubjectFactsTx(tx, agentID, facts)
		}
		b := parent.Bucket([]byte(agentID))
		if b == nil {
			return s.hydrateSubjectFactsTx(tx, agentID, facts)
		}
		if err := b.ForEach(func(_, v []byte) error {
			f, err := unmarshalFact(v)
			if err != nil {
				return nil // skip corrupt entries
			}
			if err := hydrateLineageTx(tx, &f); err != nil {
				return err
			}
			if err := verifyLineageProjectionTx(context.Background(), tx, &f); err != nil {
				return err
			}
			facts = append(facts, f)
			return nil
		}); err != nil {
			return err
		}
		return s.hydrateSubjectFactsTx(tx, agentID, facts)
	}); err != nil {
		return nil, err
	}
	projectLegacyLineage(facts, legacyLineageIDs(facts))
	// Sort newest first.
	sortFactsByTime(facts)
	return facts, nil
}

// listLite is List for the recall pipeline: same facts, same order, decoded
// with the lite decoder that skips the fields ranking never reads (see
// factLite). Every caller is inside this package, so the lite/full agreement
// test in recall_lite_test.go is what keeps the two decoders honest.
func (s *Store) listLite(agentID string) ([]Fact, error) {
	facts, _, err := s.listLiteSnapshot(context.Background(), agentID)
	return facts, err
}

func (s *Store) listLiteSnapshot(ctx context.Context, agentID string) ([]Fact, recallVectorState, error) {
	if err := ctx.Err(); err != nil {
		return nil, recallVectorState{}, err
	}
	var facts []Fact
	var vectorState recallVectorState
	if err := s.viewForSubjectRead(func(tx *bolt.Tx) error {
		vectorState = recallVectorStateTx(tx, agentID)
		view := s.subjectReadView(tx, agentID)
		parent := tx.Bucket(bucketFacts)
		if parent == nil {
			return view.indexErr
		}
		b := parent.Bucket([]byte(agentID))
		if b == nil {
			return view.indexErr
		}
		if err := b.ForEach(func(key, v []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			f, err := unmarshalFactLite(v)
			if err != nil {
				return nil // skip corrupt entries, same as List
			}
			if f.ID != string(key) || f.AgentID != agentID {
				// A row whose identity does not match its key is outside the
				// vector index too; recall skips it rather than rank it by
				// keyword alone. doctor --embeddings counts it.
				return nil
			}
			if err := view.hydrateRankedFact(tx, agentID, key, &f); err != nil {
				return err
			}
			facts = append(facts, f)
			return nil
		}); err != nil {
			return err
		}
		return view.indexErr
	}); err != nil {
		return nil, recallVectorState{}, err
	}
	projectLegacyLineage(facts, legacyLineageIDs(facts))
	sortFactsByTime(facts)
	return facts, vectorState, ctx.Err()
}

// ListAgents returns all known agent IDs.
func (s *Store) ListAgents() ([]string, error) {
	var agents []string
	if err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketAgents)
		if b == nil {
			// A read-only open can land on an empty or pre-bucketing database
			// (no writer has run yet); "no agents" is the truth there, not a
			// reason to crash the process that merely looked.
			return nil
		}
		return b.ForEach(func(k, _ []byte) error {
			agents = append(agents, string(k))
			return nil
		})
	}); err != nil {
		return nil, err
	}
	return agents, nil
}

// Stats returns aggregate statistics for agentID.
func (s *Store) Stats(agentID string) (MemoryStats, error) {
	summary, err := s.SummarizeFacts(context.Background(), agentID)
	return summary.All, err
}

func (s *Store) touchFacts(facts []Fact) {
	s.touchRecallActivity(recallActivity{facts: facts})
}

// touchRecallActivity persists access metadata in one best-effort transaction.
// An activation identifies a namespace and canonical fact ID independently
// of the text returned from ranking.
func (s *Store) touchRecallActivity(activity recallActivity) {
	if s.readOnly || (len(activity.facts) == 0 && len(activity.aliases) == 0) {
		return
	}
	type aliasKey struct{ agentID, factID string }
	var aliases map[aliasKey]time.Time
	if len(activity.aliases) > 1 {
		aliases = make(map[aliasKey]time.Time)
		for _, activation := range activity.aliases {
			for _, id := range activation.factIDs {
				key := aliasKey{agentID: activation.agentID, factID: id}
				if at, seen := aliases[key]; !seen || activation.at.After(at) {
					aliases[key] = activation.at
				}
			}
		}
	}
	_ = s.updateSubjectReadMetadata(func(tx *bolt.Tx) error {
		parent := tx.Bucket(bucketFacts)
		if parent == nil {
			return nil
		}
		for _, f := range activity.facts {
			if err := s.touchFactTx(tx, parent, f.AgentID, f.ID, f.AccessedAt, false); err != nil {
				return err
			}
		}
		// A single namespace expansion already contains unique alias IDs.
		if len(activity.aliases) == 1 {
			a := activity.aliases[0]
			for _, id := range a.factIDs {
				if err := s.touchFactTx(tx, parent, a.agentID, id, a.at, true); err != nil {
					return err
				}
			}
		}
		for key, at := range aliases {
			if err := s.touchFactTx(tx, parent, key.agentID, key.factID, at, true); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) touchFactTx(tx *bolt.Tx, parent *bolt.Bucket, agentID, factID string, at time.Time, aliasOnly bool) error {
	b := parent.Bucket([]byte(agentID))
	if b == nil {
		return nil
	}
	key := []byte(factID)
	raw := b.Get(key)
	if raw == nil {
		return nil
	}
	// Apply the access to the current row. A concurrent retirement, delete or
	// reclassification can invalidate the retrieval-time alias activation.
	current, err := unmarshalFact(raw)
	if err != nil || current.IsSuperseded() || current.IsAlias() != aliasOnly {
		return nil
	}
	if err := hydrateLineageTx(tx, &current); err != nil {
		return err
	}
	current.AccessCount++
	// A recall can complete after one that captured a later timestamp.
	if at.After(current.AccessedAt) {
		current.AccessedAt = at
	}
	if aliasOnly && current.AliasSource == AliasSourceUsage && !current.Pinned {
		current.Weight = 1
	}
	data, err := current.marshal()
	if err != nil {
		return nil
	}
	return s.writeFactRowDataTx(tx, b, agentID, factID, current, data)
}

// UpdateFact persists an intentional full fact modification and maintains the
// retrieval index, including changes to confidence alone. Internal lifecycle
// operations use narrow transactional patches rather than replaying snapshots.
func (s *Store) UpdateFact(agentID string, f Fact) error {
	if s.readOnly {
		return ErrStoreReadOnly
	}
	return s.updateSubjectReadView(agentID, false, func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketFacts).Bucket([]byte(agentID))
		if b == nil {
			return nil
		}
		// Update, never create.
		//
		// Recall bumps the access counter of every fact it returns from a
		// detached goroutine, so a Delete can land between the caller reading
		// a fact and that write arriving. bolt's Put does not care whether the
		// key still exists, so the writeback used to bring the fact back —
		// after the store had already reported it deleted.
		//
		// That made forget unreliable on every path built on it: `graymatter
		// forget`, DELETE /forget, and memory_reflect's forget and update, all
		// of which recall or list before they delete. Nothing creates a fact
		// through here — Put is the creation path — so refusing to write a key
		// that is gone costs nothing and closes the window.
		//
		if b.Get([]byte(f.ID)) == nil {
			return nil
		}
		// Update, never resurrect (the tombstone half of the same race,
		// found by the agent-lifecycle simulation): decay and access-tracking
		// write back snapshots taken BEFORE the write, so a tombstone that
		// lands while a consolidation cycle is in flight used to be silently
		// overwritten by the cycle's decay pass — the superseded fact came
		// back from the dead with SupersededBy="". When the stored fact is
		// tombstoned and the incoming snapshot is not, the tombstone wins and
		// the stale write is dropped: every legitimate caller here either
		// carries the tombstone forward or operates on a live fact, and no
		// path is allowed to un-retire anything.
		current, err := factInTx(tx, agentID, f.ID)
		if err != nil {
			return err
		}
		if current.IsSuperseded() && !f.IsSuperseded() {
			return nil
		}
		if f.AgentID != agentID {
			return fmt.Errorf("%w: fact identity mismatch", ErrFactChanged)
		}
		if current.Text != f.Text || current.Kind != f.Kind || current.Confidence != f.Confidence {
			retained, err := hasLineageEvidenceTx(tx, current)
			if err != nil {
				return err
			}
			if retained {
				return fmt.Errorf("%w: fact %s", ErrRevisionRequired, f.ID)
			}
		}
		if err := hydrateLineageTx(tx, &f); err != nil {
			return err
		}
		// Candidate-set index. This is the path a revision takes — the
		// tombstone is an UpdateFact — and it is also the path a CreatedAt
		// rewrite takes, so both the term postings and the fact's place in the
		// recency spine can move here. Erase the entries derived from what is
		// stored, then write the ones the new version implies; doing it in
		// that order is what keeps a rewritten text from stranding postings
		// under its old vocabulary.
		if err := s.persistFactTx(tx, b, agentID, f); err != nil {
			return err
		}
		if !current.IsSuperseded() && f.IsSuperseded() && lineageHeadKey(tx, agentID, f.ID) != "" {
			return collectLineageTx(tx, agentID, s.now().UTC())
		}
		return nil
	})
}

// persistFactTx writes an existing fact and updates all derived index entries.
// The caller must read and validate the current fact in this same transaction.
func (s *Store) persistFactTx(tx *bolt.Tx, b *bolt.Bucket, agentID string, f Fact) error {
	if f.SupersededBy == SupersededByAgent {
		if raw := b.Get([]byte(f.ID)); raw != nil {
			old, err := unmarshalFactLite(raw)
			if err != nil {
				return err
			}
			if !old.IsSuperseded() {
				if err := s.closeSubjectsForFactTx(tx, agentID, f.ID); err != nil {
					return err
				}
			}
		}
	}
	raw := b.Get([]byte(f.ID))
	revisions := tx.Bucket(bucketGraphRevisions)
	tracked := revisions != nil && revisions.Get(graphSourceKey(agentID, f.ID)) != nil
	if raw != nil && (tracked || s.cfg.CandidateRetrieval) {
		prev, err := unmarshalFactLite(raw)
		if err != nil {
			return err
		}
		if tracked && (prev.Text != f.Text || prev.Kind != f.Kind || prev.SupersededBy != f.SupersededBy) {
			if err := s.invalidateGraphSupportTx(tx, agentID, f.ID); err != nil {
				return err
			}
		}
		if s.cfg.CandidateRetrieval {
			if err := idxRemoveFact(tx, prev, s.cfg.StemKeywords); err != nil {
				return err
			}
		}
	}
	if !s.cfg.CandidateRetrieval {
		if err := idxInvalidate(tx, agentID); err != nil {
			return err
		}
		return s.writeFactRowTx(tx, b, agentID, f)
	}
	if err := s.writeFactRowTx(tx, b, agentID, f); err != nil {
		return err
	}
	if err := idxAddFact(tx, f, s.cfg.StemKeywords); err != nil {
		return err
	}
	return idxBumpCount(tx, agentID, 0, s.cfg.StemKeywords)
}

// Close signals all background goroutines to stop, waits for them to exit,
// then flushes and closes the underlying stores.
func (s *Store) Close() error {
	s.shutdownCancel()
	s.wg.Wait()
	_ = s.vectors.Close()
	return s.db.Close()
}

// DB exposes the raw bbolt handle (used by session package).
func (s *Store) DB() *bolt.DB {
	return s.db
}

// PutShared stores a new observation in the shared memory namespace.
// Shared facts are accessible to all agents via RecallShared and RecallAll.
func (s *Store) PutShared(ctx context.Context, text string) error {
	return s.Put(ctx, SharedAgentID, text)
}

// PutSharedWithOptionsReturningFact commits an explicit shared observation and
// confidence together, returning the exact durable identity.
func (s *Store) PutSharedWithOptionsReturningFact(ctx context.Context, text string, options WriteOptions) (Fact, error) {
	return s.PutWithOptionsReturningFact(ctx, SharedAgentID, text, options)
}

// RecallShared returns the top-k most relevant shared facts for query.
func (s *Store) RecallShared(ctx context.Context, query string, topK int) ([]string, error) {
	return s.Recall(ctx, SharedAgentID, query, topK)
}

// RecallAll merges agent-scoped and shared-scoped results, deduplicates, and
// re-ranks by Reciprocal Rank Fusion. It returns at most topK combined facts.
//
// The two inputs are each a fused ranking (whatever Recall produced for that
// namespace); their ranks are combined with the same k=60 RRF constant Recall
// uses internally, so neither namespace structurally outranks the other: a
// shared fact ranked 1 for the query beats an agent fact ranked 8. Before
// this, results were concatenated agent-first and truncated, which starved
// the shared namespace whenever the agent list filled its topK.
func (s *Store) RecallAll(ctx context.Context, agentID, query string, topK int) ([]string, error) {
	policy, err := s.resolveRecallPolicy(RecallOptions{})
	if err != nil {
		return nil, err
	}
	if topK < 0 {
		topK = 0
	}
	result, err := s.recallAllWithPolicy(ctx, agentID, query, topK, policy)
	return result.Facts, err
}

// fuseRecallResults merges two recall rankings with Reciprocal Rank Fusion
// (k=60, Cormack/Clarke/Buettcher SIGIR 2009 — the same constant and
// rationale as the per-agent fusion in recall.go). A text appearing in both
// lists accumulates both contributions, which also deduplicates it.
//
// The result order is total, per the api-stability determinism guarantee:
// fused score descending, then agent-list position ascending (a tie means
// the agent-scoped copy is the more specific of the two), then shared-list
// position, then text — so equal scores resolve identically on every call.
func fuseRecallResults(agentResults, sharedResults []string, topK int) []string {
	const k = 60.0

	agentRank := make(map[string]int, len(agentResults))
	for i, t := range agentResults {
		agentRank[t] = i + 1
	}
	sharedRank := make(map[string]int, len(sharedResults))
	for i, t := range sharedResults {
		sharedRank[t] = i + 1
	}

	fused := make(map[string]float64, len(agentResults)+len(sharedResults))
	add := func(ranks map[string]int) {
		for t, r := range ranks {
			fused[t] += 1 / (k + float64(r))
		}
	}
	add(agentRank)
	add(sharedRank)

	type entry struct {
		text string
		in   map[string]int // which list(s) placed it, text → 1-based rank
		sc   float64
	}
	entries := make([]entry, 0, len(fused))
	for t, sc := range fused {
		e := entry{text: t, sc: sc, in: make(map[string]int, 2)}
		if r, ok := agentRank[t]; ok {
			e.in["agent"] = r
		}
		if r, ok := sharedRank[t]; ok {
			e.in["shared"] = r
		}
		entries = append(entries, e)
	}
	sort.Slice(entries, func(i, j int) bool {
		a, b := entries[i], entries[j]
		if a.sc != b.sc {
			return a.sc > b.sc
		}
		ra, oka := a.in["agent"]
		rb, okb := b.in["agent"]
		switch {
		case oka && okb && ra != rb:
			return ra < rb
		case oka != okb:
			return oka // agent-listed text wins ties over shared-only
		}
		sa, oksa := a.in["shared"]
		sb, oksb := b.in["shared"]
		switch {
		case oksa && oksb && sa != sb:
			return sa < sb
		case oksa != oksb:
			return oksa
		}
		return a.text < b.text
	})

	if topK > len(entries) {
		topK = len(entries)
	}
	result := make([]string, 0, topK)
	for _, e := range entries[:topK] {
		result = append(result, e.text)
	}
	return result
}

// SetKG wires an optional knowledge graph and entity extractor into the store.
// Call this after Open() to enable graph enrichment in Recall and Consolidate.
// Both arguments are optional; pass nil to disable the corresponding feature.
func (s *Store) SetKG(graph GraphAccessor, extractor EntityExtractorAccessor) {
	s.mu.Lock()
	s.graph = graph
	s.extractor = extractor
	s.graphMaintenance = graph
	s.mu.Unlock()
	s.retryGraphCleanup(graph)
}

// SetGraphMaintenance attaches lifecycle operations without enabling extraction
// or recall enrichment. Callers can maintain an existing graph with auto off.
func (s *Store) SetGraphMaintenance(graph GraphAccessor) {
	s.mu.Lock()
	s.graph, s.extractor = nil, nil
	s.graphMaintenance = graph
	s.mu.Unlock()
	s.retryGraphCleanup(graph)
}

func (s *Store) retryGraphCleanup(graph GraphAccessor) {
	// A canonical delete can commit while graph delivery is disabled.
	// Reattaching the same graph retries durable cleanup intents.
	if writer, ok := graph.(GraphProvenanceWriter); ok && !s.readOnly {
		if err := s.drainGraphCleanup(writer); err != nil && s.cfg.OnConsolidateError != nil {
			s.cfg.OnConsolidateError("", fmt.Errorf("graph cleanup: %w", err))
		}
	}
}

// --- internal helpers ---

func (s *Store) loadAgents() error {
	agents, err := s.ListAgents()
	if err != nil {
		return err
	}
	for _, id := range agents {
		_ = s.vectors.EnsureCollection(id)
	}
	return nil
}

// reconcileVectors drains the pending-vector bucket: for every (agentID, factID)
// marker, it loads the fact from bbolt and re-attempts the vector upsert. On
// success the marker is cleared; on failure it stays and the next tick retries.
//
// O(pending) rather than O(total): callers that never crash see this as a no-op.
// AddDocument is idempotent so retries are safe even after partial successes.
func (s *Store) reconcileVectors() {
	_ = s.drainVectors(nil, false)
}

func (s *Store) drainVectors(progress openProgressFunc, switched bool) error {
	if s.providerOffline() {
		return nil
	}
	scan := OpenProgress{Phase: "draining", Scanning: true}
	if switched {
		scan.Phase, scan.Provider, scan.Adopted = "reembedding", s.embedder.Name(), true
		if err := s.db.View(func(tx *bolt.Tx) error {
			scan.Previous = readProviderRecord(tx).previous
			return nil
		}); err != nil {
			return err
		}
	}
	pending, err := s.scanPendingVectors(progress, scan)
	if err != nil {
		return err
	}
	if len(pending) == 0 {
		if switched {
			scan.Scanning = false
			if err := progress.report(scan); err != nil {
				return err
			}
		}
		return s.finishConversion()
	}
	// Built-in providers use provenance. Custom providers still use length.
	targetDims, _ := s.storedEmbedDims()
	ctx := s.shutdownCtx
	work := OpenProgress{Phase: "draining"}
	for _, ids := range pending {
		work.Total += len(ids)
	}
	// During open the writer is exclusive, so this pass gives the exact
	// number of provider calls without retaining decoded fact bodies.
	var calls int
	if progress != nil && targetDims > 0 && s.embedder != nil {
		// The number of pending markers is not the conversion total.
		if err := progress.report(scan); err != nil {
			return err
		}
		for agent, ids := range pending {
			for _, id := range ids {
				_, _, convert, err := s.pendingFact(agent, id, targetDims)
				if err == nil && convert {
					calls++
					if scan.Phase != "reembedding" {
						scan.Phase, scan.Provider, scan.Adopted = "reembedding", s.embedder.Name(), true
						if err := progress.report(scan); err != nil {
							return err
						}
					}
				}
				scan.Visited++
				if scan.Visited%1000 == 0 {
					if err := progress.report(scan); err != nil {
						return err
					}
				}
			}
		}
	}
	if calls > 0 || switched && progress != nil {
		work = OpenProgress{Phase: "reembedding", Provider: s.embedder.Name(), Previous: scan.Previous, Adopted: true, Total: calls}
	}
	if err := progress.report(work); err != nil {
		return err
	}
	failed := false
	for agentID, factIDs := range pending {
		for _, factID := range factIDs {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// Queue entries that do not require a provider call still
			// advance the open, but must not inflate the conversion count.
			if work.Visited > 0 && work.Visited%100 == 0 {
				if err := progress.report(work); err != nil {
					return err
				}
			}
			work.Visited++
			if work.Phase == "draining" {
				work.Done++
			}
			f, ok, needsProvider, readErr := s.pendingFact(agentID, factID, targetDims)
			if readErr != nil {
				if s.cfg.OnVectorIndexError != nil {
					s.cfg.OnVectorIndexError(agentID, factID, readErr)
				}
				continue
			}
			if !ok {
				// Fact was deleted between marker write and reconcile; drop the marker.
				s.clearPendingVector(agentID, factID)
				continue
			}
			if f.IsSuperseded() || !f.Embeddable() {
				// Drop stale vector intents for retired facts and aliases.
				s.clearPendingVector(agentID, factID)
				continue
			}
			if len(f.Embedding) == 0 && (targetDims <= 0 || s.embedder == nil) {
				s.clearPendingVector(agentID, factID)
				continue
			}
			if failed && needsProvider {
				continue
			}
			call := work.Phase == "reembedding" && needsProvider
			requestCtx := ctx
			if call {
				var budget time.Duration
				requestCtx, budget = embedding.PlanCall(ctx, s.embedder)
				work.Deadline = s.now().Add(budget)
				if err := progress.report(work); err != nil {
					return err
				}
			}
			confirmed, err := s.deliverPending(requestCtx, agentID, &f, needsProvider)
			if err == nil {
				if !needsProvider || !s.nativeVectors || !s.builtInProvider() {
					s.clearPendingVector(agentID, factID)
				}
			} else {
				var failure *conversionFailure
				if s.builtInProvider() && errors.As(err, &failure) {
					failed = true
				}
				if s.cfg.OnVectorIndexError != nil {
					s.cfg.OnVectorIndexError(agentID, factID, err)
				}
			}
			if call {
				work.Deadline = time.Time{}
				if confirmed {
					work.Done++
				}
				if err := progress.report(work); err != nil {
					return err
				}
			}
		}
	}
	if switched && work.Done == 0 && progress != nil {
		work.Unavailable = failed
		if !failed && s.route.strict {
			// An unreadable row can leave the call count at zero. Check
			// durable work so a removed fact does not prolong a pause.
			if err := s.db.View(func(tx *bolt.Tx) error {
				work.Blocked = tx.Bucket(bucketMeta).Get(conversionKey) != nil && pendingVectorCountTx(tx) > 0
				return nil
			}); err != nil {
				return err
			}
		}
		if work.Unavailable || work.Blocked {
			if err := progress.report(work); err != nil {
				return err
			}
		}
	}
	if work.Phase == "draining" {
		if err := progress.report(work); err != nil {
			return err
		}
	}
	return s.finishConversion()
}

func openProviderTimeout(provider embedding.Provider) time.Duration {
	return embedding.CallTimeout(provider)
}

// storedEmbedDims returns the dimension recorded for this store and whether
// one has been recorded at all.
func (s *Store) storedEmbedDims() (int, bool) {
	const metaKeyDims = "embed_dims"
	var dims int
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketMeta)
		if b == nil {
			return nil
		}
		if v := b.Get([]byte(metaKeyDims)); v != nil {
			return json.Unmarshal(v, &dims)
		}
		return nil
	})
	if err != nil || dims <= 0 {
		return 0, false
	}
	return dims, true
}

// vectorReconcileLoop runs reconcileVectors on a fixed cadence until shutdown.
func (s *Store) vectorReconcileLoop(interval time.Duration) {
	defer s.wg.Done()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-s.shutdownCtx.Done():
			return
		case <-t.C:
			s.reconcileVectors()
		}
	}
}

// PendingVectorCount returns the number of facts currently waiting to be
// indexed in the vector store. A non-zero value after a quiescent period
// indicates a persistent embedder/vector-store failure worth investigating.
func (s *Store) PendingVectorCount() int {
	count := 0
	_ = s.db.View(func(tx *bolt.Tx) error {
		count = pendingVectorCountTx(tx)
		return nil
	})
	return count
}

func pendingVectorCountTx(tx *bolt.Tx) int {
	root := tx.Bucket(bucketPendingVector)
	if root == nil {
		return 0
	}
	count := 0
	_ = root.ForEach(func(k, v []byte) error {
		if v == nil {
			if sub := root.Bucket(k); sub != nil {
				count += sub.Stats().KeyN
			}
		}
		return nil
	})
	return count
}

func (s *Store) clearPendingVector(agentID, factID string) {
	_ = s.updateSubjectReadMetadata(func(tx *bolt.Tx) error {
		root := tx.Bucket(bucketPendingVector)
		if root == nil {
			return nil
		}
		sub := root.Bucket([]byte(agentID))
		if sub == nil {
			return nil
		}
		return sub.Delete([]byte(factID))
	})
}

func (s *Store) scanPendingVectors(progress openProgressFunc, scan OpenProgress) (map[string][]string, error) {
	out := make(map[string][]string)
	err := s.db.View(func(tx *bolt.Tx) error {
		root := tx.Bucket(bucketPendingVector)
		if root == nil {
			return nil
		}
		return root.ForEach(func(k, v []byte) error {
			if v != nil {
				return nil
			}
			sub := root.Bucket(k)
			if sub == nil {
				return nil
			}
			agentID := string(k)
			return sub.ForEach(func(fk, _ []byte) error {
				out[agentID] = append(out[agentID], string(fk))
				scan.Visited++
				if scan.Visited%1000 == 0 {
					return progress.report(scan)
				}
				return nil
			})
		})
	})
	return out, err
}

func (s *Store) loadFact(agentID, factID string) (Fact, bool) {
	var f Fact
	var ok bool
	_ = s.db.View(func(tx *bolt.Tx) error {
		parsed, err := factInTx(tx, agentID, factID)
		if err != nil {
			return nil
		}
		f = parsed
		ok = true
		return nil
	})
	return f, ok
}

// prepareEmbeddingProvider reconciles the active provider with the store's
// recorded embedding state. First provider ever seen: record its dimensions.
// Same dimensions as before: nothing to do. Different dimensions - the
// signature of a provider switch: queue every live fact for re-indexing and
// adopt the new dimension durably. The caller's synchronous reconcileVectors
// drain then re-embeds the queue before the store serves a single query, so
// stale vectors from the old provider can never poison search results.
func (s *Store) prepareEmbeddingProvider(emb embedding.Provider, progress openProgressFunc) (bool, error) {
	const metaKeyDims = "embed_dims"
	current := emb.Dimensions()
	if current <= 0 {
		return false, nil // provider doesn't know its dims yet (e.g. Ollama before first call)
	}

	var stored int
	haveStored := false
	_ = s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketMeta)
		if b == nil {
			return nil
		}
		if v := b.Get([]byte(metaKeyDims)); v != nil {
			if err := json.Unmarshal(v, &stored); err == nil {
				haveStored = true
			}
		}
		return nil
	})
	if !haveStored {
		s.recordEmbedDimensions(current)
		return false, nil
	}
	if stored == current {
		return false, nil
	}

	log.Printf("graymatter: embedding provider switch detected (stored dims %d -> %d via %s). "+
		"Re-indexing all live facts under the new provider before serving.",
		stored, current, emb.Name())

	scan := OpenProgress{Phase: "reembedding", Provider: emb.Name(), Scanning: true}
	if err := progress.report(scan); err != nil {
		return false, err
	}
	queued := 0
	err := s.updateSubjectReadMetadata(func(tx *bolt.Tx) error {
		mb := tx.Bucket(bucketMeta)
		if mb == nil {
			return fmt.Errorf("meta bucket missing")
		}
		val, _ := json.Marshal(current)
		// The dimension and the work queue become durable together.
		if err := mb.Put([]byte(metaKeyDims), val); err != nil {
			return err
		}
		parent := tx.Bucket(bucketFacts)
		pendingRoot := tx.Bucket(bucketPendingVector)
		if parent == nil || pendingRoot == nil {
			return nil // nothing stored yet
		}
		err := parent.ForEach(func(agentKey, _ []byte) error {
			agentBucket := parent.Bucket(agentKey)
			if agentBucket == nil {
				return nil
			}
			pending, err := pendingRoot.CreateBucketIfNotExists(agentKey)
			if err != nil {
				return err
			}
			return agentBucket.ForEach(func(factKey, factVal []byte) error {
				if factVal == nil {
					return nil
				}
				scan.Done++
				if scan.Done%1000 == 0 {
					if err := progress.report(scan); err != nil {
						return err
					}
				}
				f, err := unmarshalFact(factVal)
				if err != nil || f.IsSuperseded() || !f.Embeddable() {
					return nil // retired facts and aliases are ineligible
				}
				queued++
				return pending.Put(factKey, []byte{1})
			})
		})
		if err != nil {
			return err
		}
		// Returning an error here rolls back both the new dimension and
		// every queue entry. Conversion starts only after this commit.
		return progress.report(scan)
	})
	if err != nil {
		return false, fmt.Errorf("prepare embedding provider: %w", err)
	}
	log.Printf("graymatter: %d fact(s) queued for re-index under %s", queued, emb.Name())
	return true, nil
}

// recordEmbedDimensions writes the embedding dimension to meta if not already set.
// Called the first time a fact with an embedding is persisted.
func (s *Store) recordEmbedDimensions(dims int) {
	const metaKeyDims = "embed_dims"
	_ = s.updateSubjectReadMetadata(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketMeta)
		if b.Get([]byte(metaKeyDims)) != nil {
			return nil // already recorded
		}
		val, _ := json.Marshal(dims)
		return b.Put([]byte(metaKeyDims), val)
	})
}

func (s *Store) addToVector(ctx context.Context, agentID string, f Fact) error {
	if !f.Embeddable() {
		return nil
	}
	if native, ok := s.vectors.(*chromemVectorStore); ok {
		// The add runs after the fact's transaction, so a retirement or a
		// delete can commit and remove the fact from the index in between.
		// Re-check under the population lock that removals also take.
		return native.addIfCurrent(ctx, agentID, f.ID, f.Embedding, func() (bool, error) {
			return s.currentNativeVector(agentID, f.ID, f.Embedding)
		})
	}
	metadata := map[string]string{
		"agent_id":   agentID,
		"created_at": f.CreatedAt.Format(time.RFC3339),
	}
	return s.vectors.AddDocument(ctx, agentID, f.ID, f.Text, f.Embedding, metadata)
}

// marshalJSON helper for meta bucket.
func marshalJSON(v any) ([]byte, error) {
	return json.Marshal(v)
}

func sortFactsByTime(facts []Fact) {
	sort.SliceStable(facts, func(i, j int) bool {
		return facts[i].CreatedAt.After(facts[j].CreatedAt)
	})
}
