package memory

import (
	"context"
	"math"
	"sort"
	"strconv"
	"sync"

	chromem "github.com/philippgille/chromem-go"
)

// VectorResult is a single result from a vector similarity query.
type VectorResult struct {
	ID         string
	Content    string
	Similarity float32
}

// VectorStore is the pluggable vector search backend.
// The default implementation is an in-memory chromem-go index that the store
// rebuilds from gray.db on every open; it never touches the disk itself.
// Other implementations can wrap Qdrant, Weaviate, pgvector, etc.
//
// Implementations must be safe for concurrent use.
type VectorStore interface {
	// AddDocument upserts a document with its pre-computed embedding.
	AddDocument(ctx context.Context, collection, id, content string, embedding []float32, metadata map[string]string) error

	// Query returns at most n documents ranked by cosine similarity to embedding.
	Query(ctx context.Context, collection string, embedding []float32, n int) ([]VectorResult, error)

	// EnsureCollection creates the collection if it does not exist.
	EnsureCollection(collection string) error

	// Close flushes and releases any resources held by the store.
	Close() error
}

// EligibleVectorStore optionally ranks only supplied canonical live IDs. When
// fewer than n unique eligible results are returned, exhausted must explicitly
// confirm there are no more matches. It must retain similarity/ID ordering and
// be safe for concurrent calls, like VectorStore.
type EligibleVectorStore interface {
	QueryEligible(ctx context.Context, collection string, embedding []float32, n int, eligible map[string]bool) (results []VectorResult, exhausted bool, err error)
}

// ExhaustiveVectorStore optionally exposes a complete ordered prefix and an
// explicit exhaustion signal. Increasing n must extend the same similarity/ID
// ordered prefix, not sample or cap it silently. Filtered retrieval reuses one
// embedding while expanding this prefix until its eligible budget is met.
type ExhaustiveVectorStore interface {
	QueryExhaustive(ctx context.Context, collection string, embedding []float32, n int) (results []VectorResult, exhausted bool, err error)
}

// RemovableVectorStore optionally removes a document from every group of a
// collection. The store calls it after a transaction that makes a fact
// ineligible (retired, alias, deleted or without an embedding) commits, so the
// index never keeps serving a fact the canonical row no longer allows.
type RemovableVectorStore interface {
	RemoveDocument(ctx context.Context, collection, id string) error
}

func orderedEligibleVectors(results []VectorResult, eligible map[string]bool) []VectorResult {
	seen := make(map[string]VectorResult, len(results))
	for _, r := range results {
		if !eligible[r.ID] || math.IsNaN(float64(r.Similarity)) || math.IsInf(float64(r.Similarity), 0) {
			continue
		}
		if old, exists := seen[r.ID]; !exists || r.Similarity > old.Similarity {
			seen[r.ID] = r
		}
	}
	out := make([]VectorResult, 0, len(seen))
	for _, r := range seen {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Similarity != out[j].Similarity {
			return out[i].Similarity > out[j].Similarity
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// chromemVectorStore is the native index: chromem-go collections that live
// only in memory, one per namespace and real vector length. In memory chromem
// keys documents by their full ID, so two facts can never share a document.
//
// A namespace can hold vectors of more than one length (a model change with
// the same declared dimension, or facts written before and after a provider
// switch). Each length gets its own group, a query searches the group of its
// own length, and an upsert removes the ID from every other group of its
// namespace, so a fact is never in two groups.
//
// groups is a plain map behind mu. The interface contract above promises
// concurrent safety: Put calls addToVector outside any store lock, the daemon
// serves every RPC in its own goroutine, and the background reconcile loop
// touches the same map. Without mu, two agents writing at once hit
// "concurrent map read and map write", a fatal error no recover() can catch.
type chromemVectorStore struct {
	route    vectorRoute
	excluded excludedVectors
	db       *chromem.DB
	mu       sync.Mutex
	groups   map[string]map[int]*chromem.Collection
	// Every population change (add, cross-group delete, removal) holds the
	// write lock, and every query holds the read lock, so a query sees one
	// document population. chromem reads len(c.documents) before taking its
	// own lock in Delete, so the cross-group delete must run under this lock.
	populationMu sync.RWMutex
}

// newMemoryVectorStore returns an empty native index.
func newMemoryVectorStore() *chromemVectorStore {
	return &chromemVectorStore{db: chromem.NewDB(), groups: make(map[string]map[int]*chromem.Collection)}
}

// EnsureCollection registers the namespace. Groups are created by writes.
func (c *chromemVectorStore) EnsureCollection(name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.groups[name] == nil {
		c.groups[name] = make(map[int]*chromem.Collection)
	}
	return nil
}

// group returns the collection for (namespace, length), creating it when
// create is set. others lists the namespace's groups of every other length.
func (c *chromemVectorStore) group(name string, length int, create bool) (col *chromem.Collection, others []*chromem.Collection, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	g := c.groups[name]
	if g == nil {
		if !create {
			return nil, nil, nil
		}
		g = make(map[int]*chromem.Collection)
		c.groups[name] = g
	}
	col = g[length]
	if col == nil && create {
		col, err = c.db.GetOrCreateCollection(name+"#"+strconv.Itoa(length), nil, nil)
		if err != nil {
			return nil, nil, err
		}
		g[length] = col
	}
	for l, other := range g {
		if l != length {
			others = append(others, other)
		}
	}
	return col, others, nil
}

func (c *chromemVectorStore) allGroups(name string) []*chromem.Collection {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*chromem.Collection, 0, len(c.groups[name]))
	for _, col := range c.groups[name] {
		out = append(out, col)
	}
	return out
}

// AddDocument keeps only the ID and the vector. Content and metadata are not
// read by anything in the store; keeping them would only cost memory.
func (c *chromemVectorStore) AddDocument(ctx context.Context, collection, id, _ string, embedding []float32, _ map[string]string) error {
	c.populationMu.Lock()
	defer c.populationMu.Unlock()
	return c.addLocked(ctx, collection, id, embedding)
}

func (c *chromemVectorStore) addLocked(ctx context.Context, collection, id string, embedding []float32) error {
	if len(embedding) == 0 {
		return c.removeLocked(ctx, collection, id)
	}
	col, others, err := c.group(collection, len(embedding), true)
	if err != nil {
		return err
	}
	for _, other := range others {
		if err := other.Delete(ctx, nil, nil, id); err != nil {
			return err
		}
	}
	vector := make([]float32, len(embedding))
	copy(vector, embedding)
	if err := col.AddDocument(ctx, chromem.Document{ID: id, Embedding: vector}); err != nil {
		return err
	}
	c.excluded.remove(collection, id)
	return nil
}

// addIfCurrent adds the document only if current confirms, under the same
// population lock that removals take, that the fact is still eligible with
// this exact vector. A removal that commits before the check is seen by it; one
// that commits after runs after the add and removes it.
func (c *chromemVectorStore) addIfCurrent(ctx context.Context, collection, id string, embedding []float32, current func() (bool, error)) error {
	c.populationMu.Lock()
	defer c.populationMu.Unlock()
	ok, err := current()
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	return c.addLocked(ctx, collection, id, embedding)
}

// RemoveDocument deletes id from every group of the collection.
func (c *chromemVectorStore) RemoveDocument(ctx context.Context, collection, id string) error {
	c.populationMu.Lock()
	defer c.populationMu.Unlock()
	return c.removeLocked(ctx, collection, id)
}

func (c *chromemVectorStore) removeLocked(ctx context.Context, collection, id string) error {
	c.excluded.remove(collection, id)
	for _, col := range c.allGroups(collection) {
		if err := col.Delete(ctx, nil, nil, id); err != nil {
			return err
		}
	}
	return nil
}

// namespaces lists the namespaces the index knows.
func (c *chromemVectorStore) namespaces() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.groups))
	for name := range c.groups {
		out = append(out, name)
	}
	return out
}

// otherLengths reports whether the namespace holds documents of a length
// other than the query's: vectors a query of that length cannot compare.
func (c *chromemVectorStore) otherLengths(collection string, length int) bool {
	if c.excluded.any(collection) {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for l, col := range c.groups[collection] {
		if l != length && col.Count() > 0 {
			return true
		}
	}
	return false
}

// groupSizes reports, per vector length, how many documents the namespace has.
func (c *chromemVectorStore) groupSizes(collection string) map[int]int {
	c.populationMu.RLock()
	defer c.populationMu.RUnlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[int]int, len(c.groups[collection]))
	for l, col := range c.groups[collection] {
		if n := col.Count(); n > 0 {
			out[l] = n
		}
	}
	return out
}

func (c *chromemVectorStore) Query(ctx context.Context, collection string, embedding []float32, n int) ([]VectorResult, error) {
	col, _, err := c.group(collection, len(embedding), false)
	if err != nil || col == nil {
		return nil, err
	}
	c.populationMu.RLock()
	defer c.populationMu.RUnlock()
	count := col.Count()
	if count == 0 || n <= 0 {
		return nil, nil
	}
	// chromem-go v0.7.0 refuses nResults greater than the number of documents
	// (an error instead of "at most n"), which silently killed the vector
	// signal on young stores: a recall over three facts asks for 2*topK=16
	// results and got an error the pipeline swallows by design. And with tied
	// similarities chromem's top-n selection follows its internal map order,
	// so even WHICH documents came back differed call to call.
	//
	// QueryEmbedding scans every document regardless of n, so fetching all
	// and selecting here costs the same. Selection is the total order the
	// recall pipeline imposes everywhere else — similarity descending, then
	// ID ascending — truncated to n: identical to chromem's pick when
	// similarities are distinct, deterministic when they tie.
	raw, err := col.QueryEmbedding(ctx, embedding, count, nil, nil)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(raw, func(i, j int) bool {
		if raw[i].Similarity != raw[j].Similarity {
			return raw[i].Similarity > raw[j].Similarity
		}
		return raw[i].ID < raw[j].ID
	})
	if len(raw) > n {
		raw = raw[:n]
	}
	results := make([]VectorResult, len(raw))
	for i, r := range raw {
		results[i] = VectorResult{ID: r.ID, Similarity: r.Similarity}
	}
	return results, nil
}

// QueryEligible scans and orders the native population once, then intersects
// canonical eligibility before truncation. Aliases, tombstones and orphan IDs
// cannot occupy the budget.
func (c *chromemVectorStore) QueryEligible(ctx context.Context, collection string, embedding []float32, n int, eligible map[string]bool) ([]VectorResult, bool, error) {
	return c.queryEligible(ctx, collection, embedding, n, eligible, nil)
}

// afterCount is a deterministic test seam inside the same population snapshot
// used by the public capability; production calls leave it nil.
func (c *chromemVectorStore) queryEligible(ctx context.Context, collection string, embedding []float32, n int, eligible map[string]bool, afterCount func()) ([]VectorResult, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	col, _, err := c.group(collection, len(embedding), false)
	if err != nil {
		return nil, false, err
	}
	if col == nil {
		return nil, true, nil
	}
	c.populationMu.RLock()
	defer c.populationMu.RUnlock()
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	count := col.Count()
	if afterCount != nil {
		afterCount()
	}
	if count == 0 || n <= 0 {
		return nil, true, nil
	}
	raw, err := col.QueryEmbedding(ctx, embedding, count, nil, nil)
	if err != nil {
		return nil, false, err
	}
	results := make([]VectorResult, 0, len(raw))
	for _, r := range raw {
		results = append(results, VectorResult{ID: r.ID, Similarity: r.Similarity})
	}
	if err := validateConfidenceVectors(results); err != nil {
		return nil, false, err
	}
	results = orderedEligibleVectors(results, eligible)
	exhausted := len(results) <= n
	if len(results) > n {
		results = results[:n]
	}
	return results, exhausted, ctx.Err()
}

func (c *chromemVectorStore) Close() error { return nil }
