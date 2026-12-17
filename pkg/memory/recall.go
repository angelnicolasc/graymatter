package memory

import (
	"context"
	"errors"
	"math"
	"sort"
	"strings"
	"time"
)

// Recall also fires the OnRecall observability hook if configured.

// recallPipeline is the intermediate ranking state one recall pass produces.
// Both Recall (bare texts) and RecallExplain (receipts) consume it, so the two
// can never disagree about what ranked where: there is exactly one pipeline,
// and explain is a read-out of it, not a second implementation.
type recallPipeline struct {
	policy     recallPolicy
	baseScores map[string]float64
	facts      []Fact // live facts, tombstones filtered out
	corpusSize int    // live facts eligible for ranking before top-k
	factByID   map[string]*Fact
	ranked     []scored // full fused ranking, best first, post MinRelevance cut
	vectorRank map[string]int
	kwRank     map[string]int
	recRank    map[string]int
	k          float64 // RRF constant in force
	nowT       time.Time

	activatedAliases []string
	activityOnly     bool // an expansion was useful but the ranking corpus is empty

	// feedback carries the weak-match vocabulary block (empty when the match
	// is strong enough that the weak-match trigger stays quiet). Additive
	// output only — nothing in the ranking reads it.
	feedback string
	// df is the corpus document frequency of every term, the statistics the
	// usage-alias learning hook reads to tell an unknown caller word from a known
	// store word. Same fold as the scorer.
	df map[string]int
	// supersededTexts holds the tombstoned texts the filter dropped, so the
	// KG enrichment step can keep a superseded fact's text out of the result.
	supersededTexts map[string]bool
	// retiredBy maps a replacement's ID to the facts it directly retired. The
	// filter loop below already visits every tombstone, so building it costs
	// one map write per tombstone and no extra read. It exists so a receipt
	// can answer "what did this value replace" — the ranking never reads it.
	retiredBy map[string][]string
}

// Recall performs hybrid retrieval for agentID given a query string.
// It fuses three signals via Reciprocal Rank Fusion (RRF):
//  1. Vector similarity (cosine, pluggable VectorStore) — when embeddings available
//  2. Keyword relevance (TF-IDF approximation over bbolt facts)
//  3. Recency score (exponential decay from CreatedAt)
//
// Returns the top-k fact texts, ready to inject into a system prompt.
func (s *Store) Recall(ctx context.Context, agentID, query string, topK int) ([]string, error) {
	texts, _, err := s.RecallDetailed(ctx, agentID, query, topK)
	return texts, err
}

// RecallDetailed is Recall plus the weak-match vocabulary block: when the
// query's vocabulary barely overlaps the store's (the weak-match trigger),
// the second return carries a short feedback
// block naming the store's nearby vocabulary and the memory_alias action. The
// facts and their order are identical to Recall's by construction — Recall
// delegates here and drops the block — and TestFeedbackAdditiveRanking pins
// it. The block is additive text; nothing in the ranking reads it.
func (s *Store) RecallDetailed(ctx context.Context, agentID, query string, topK int) ([]string, string, error) {
	p, err := s.resolveRecallPolicy(RecallOptions{})
	if err != nil {
		return nil, "", err
	}
	if topK < 0 {
		topK = 0
	}
	return s.recallDetailedWithPolicy(ctx, agentID, query, topK, p)
}

// RecallDetailedVectorFallback is RecallDetailed that also returns the most
// severe vector degradation the recall met, as in
// RetrievalMetadata.VectorFallback; empty when there was none. The facts and
// feedback are RecallDetailed's.
func (s *Store) RecallDetailedVectorFallback(ctx context.Context, agentID, query string, topK int) ([]string, string, string, error) {
	p, err := s.resolveRecallPolicy(RecallOptions{})
	if err != nil {
		return nil, "", "", err
	}
	var vectorFallback string
	p.vectorFallback = &vectorFallback
	if topK < 0 {
		topK = 0
	}
	facts, feedback, err := s.recallDetailedWithPolicy(ctx, agentID, query, topK, p)
	return facts, feedback, vectorFallback, err
}

// RecallSharedVectorFallback is RecallShared that also returns the vector
// degradation of the recall.
func (s *Store) RecallSharedVectorFallback(ctx context.Context, query string, topK int) ([]string, string, error) {
	facts, _, vectorFallback, err := s.RecallDetailedVectorFallback(ctx, SharedAgentID, query, topK)
	return facts, vectorFallback, err
}

// RecallAllVectorFallback is RecallAll that also returns the most severe
// vector degradation of the two namespaces.
func (s *Store) RecallAllVectorFallback(ctx context.Context, agentID, query string, topK int) ([]string, string, error) {
	policy, err := s.resolveRecallPolicy(RecallOptions{})
	if err != nil {
		return nil, "", err
	}
	var vectorFallback string
	policy.vectorFallback = &vectorFallback
	if topK < 0 {
		topK = 0
	}
	result, err := s.recallAllWithPolicy(ctx, agentID, query, topK, policy)
	return result.Facts, vectorFallback, err
}

func (s *Store) recallDetailedWithPolicy(ctx context.Context, agentID, query string, topK int, policy recallPolicy) ([]string, string, error) {
	result, feedback, _, err := s.recallDetailedCollectWithPolicy(ctx, agentID, query, topK, policy, touchImmediately)
	return result, feedback, err
}

type recallTouchMode uint8

const (
	touchImmediately recallTouchMode = iota
	deferAliasActivity
	deferRecallActivity
)

type recallActivity struct {
	corpusSize int
	facts      []Fact
	aliases    []aliasActivity
	receipts   map[string]RecallReceipt
}

type aliasActivity struct {
	agentID string
	factIDs []string
	at      time.Time
}

func (p *recallPipeline) activity(agentID string) recallActivity {
	activity := recallActivity{corpusSize: p.corpusSize}
	if len(p.activatedAliases) != 0 {
		activity.aliases = []aliasActivity{{agentID: agentID, factIDs: p.activatedAliases, at: p.nowT.UTC()}}
	}
	return activity
}

func (s *Store) recordRecallActivity(activity recallActivity, mode recallTouchMode) {
	if mode == deferRecallActivity {
		return
	}
	if mode == deferAliasActivity {
		activity.aliases = nil
	}
	s.touchRecallActivity(activity)
}

// recallDetailedCollectWithPolicy can defer bookkeeping across a namespace
// merge or batch. Ranked facts and vocabulary activations travel separately.
func (s *Store) recallDetailedCollectWithPolicy(ctx context.Context, agentID, query string, topK int, policy recallPolicy, mode recallTouchMode) ([]string, string, recallActivity, error) {
	start := time.Now()
	p, err := s.runRecallPipelineWithPolicy(ctx, agentID, query, topK, policy)
	if err != nil || p == nil {
		return nil, "", recallActivity{}, err
	}

	activity := p.activity(agentID)
	if policy.collectReceipts {
		activity.receipts = make(map[string]RecallReceipt)
	}
	if p.activityOnly {
		if err := ctx.Err(); err != nil {
			return nil, "", recallActivity{}, err
		}
		s.recordRecallActivity(activity, mode)
		return nil, "", activity, nil
	}

	// Collect top-k, deduplicated by text (the documented contract), updating
	// access metadata along the way. The dedup pass walks the full ranking
	// rather than slicing first: with N identical texts inside the top-k, the
	// slice would spend budget on duplicates and return fewer distinct facts
	// than the caller asked for. Duplicates arise whenever a caller re-stores
	// the same sentence across sessions, so multiple rows may hold it.
	capacity := min(topK, len(p.ranked))
	result := make([]string, 0, capacity)
	seen := make(map[string]bool, capacity)
	touched := make([]Fact, 0, capacity)
	for _, sc := range p.ranked {
		if len(result) >= topK {
			break
		}
		f, ok := p.factByID[sc.id]
		if !ok {
			continue
		}
		key := policy.factKey(*f)
		if seen[key] {
			continue
		}
		result = append(result, f.Text)
		seen[key] = true
		if policy.collectReceipts {
			activity.receipts[f.AgentID+"\x00"+f.ID] = s.newReceipt(f, p, sc.score)
		}
		// Access metadata rides on one batched transaction after the loop.
		// The previous shape spawned one goroutine holding one bbolt write
		// transaction PER RETURNED FACT - up to eight write txns and eight
		// goroutines per recall, contending with writers under load for
		// bookkeeping. One txn for the batch carries the same information.
		f.AccessCount++
		f.AccessedAt = p.nowT.UTC()
		touched = append(touched, *f)
	}
	activity.facts = touched
	s.recordRecallActivity(activity, mode)

	// Usage-alias learning: the store learns its vocabulary from observed reformulations —
	// weak match leaves a pending miss, the strong match that answers it
	// records the evidence, the second observation promotes. Best-effort and
	// off by default (StoreConfig.UsageAliasLearning); a learning write must
	// never break a read.
	if !policy.filtered() {
		s.learnFromRecall(ctx, agentID, query, p)
	}

	// Enrich with knowledge graph neighbors (optional; graph may be nil).
	s.mu.RLock()
	graph := s.graph
	extractor := s.extractor
	s.mu.RUnlock()
	if !policy.filtered() && !policy.omitGraphHints && graph != nil && extractor != nil && len(touched) > 0 && touched[0].Extractable() {
		// Extract entity IDs from the top-ranked fact and surface neighbors.
		//
		// Budget (ADR-003 condition 2): at most kgMaxNeighbors entries are
		// appended in total. Enrichment is a hint, not a second result set —
		// an uncapped append would grow the prompt without bound on hub
		// entities and defeat the token discipline the rest of the system
		// enforces.
		ids, _ := extractor.ExtractIDs(result[0])
		appended := 0
		for _, id := range ids {
			if appended >= kgMaxNeighbors {
				break
			}
			neighborTexts, gErr := graph.NeighborTexts(id, 1)
			if gErr != nil {
				break
			}
			for _, nt := range neighborTexts {
				if appended >= kgMaxNeighbors {
					break
				}
				// The graph stores node labels, not fact IDs, so a superseded
				// fact's text can still be reachable as a neighbour. Skip it:
				// the tombstone has to hold on every path into the result.
				if !seen[nt] && !p.supersededTexts[nt] {
					seen[nt] = true
					result = append(result, nt)
					appended++
				}
			}
		}
	}

	if s.cfg.OnRecall != nil {
		s.cfg.OnRecall(agentID, query, len(result), time.Since(start))
	}
	return result, p.feedback, activity, nil
}

// RecallExplain performs the same hybrid retrieval as Recall and returns one
// RecallReceipt per returned fact instead of the bare texts (see explain.go).
func (s *Store) RecallExplain(ctx context.Context, agentID, query string, topK int) ([]RecallReceipt, error) {
	p, err := s.resolveRecallPolicy(RecallOptions{})
	if err != nil {
		return nil, err
	}
	if topK < 0 {
		topK = 0
	}
	return s.recallExplainWithPolicy(ctx, agentID, query, topK, p)
}

func (s *Store) recallExplainWithPolicy(ctx context.Context, agentID, query string, topK int, policy recallPolicy) ([]RecallReceipt, error) {
	start := time.Now()
	p, err := s.runRecallPipelineWithPolicy(ctx, agentID, query, topK, policy)
	if err != nil || p == nil {
		return nil, err
	}

	activity := p.activity(agentID)
	if p.activityOnly {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !policy.preview {
			s.touchRecallActivity(activity)
		}
		return nil, nil
	}

	// Identical walk to Recall's collection loop — same dedup contract, same
	// access-metadata side effects — accumulating receipts instead of texts,
	// read straight out of the pipeline's ranking state. No second pass.
	capacity := min(topK, len(p.ranked))
	receipts := make([]RecallReceipt, 0, capacity)
	seen := make(map[string]bool, capacity)
	touched := make([]Fact, 0, capacity)
	for _, sc := range p.ranked {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(receipts) >= topK {
			break
		}
		f, ok := p.factByID[sc.id]
		if !ok {
			continue
		}
		if seen[f.Text] {
			continue
		}
		seen[f.Text] = true
		receipts = append(receipts, s.newReceipt(f, p, sc.score))
		f.AccessCount++
		f.AccessedAt = p.nowT.UTC()
		touched = append(touched, *f)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !policy.preview {
		activity.facts = touched
		s.touchRecallActivity(activity)
	}

	if !policy.preview && s.cfg.OnRecall != nil {
		s.cfg.OnRecall(agentID, query, len(receipts), time.Since(start))
	}
	if err := s.annotateLineageReceipts(ctx, receipts, agentID); err != nil {
		return nil, err
	}
	s.annotateReviewReceipts(ctx, receipts, touched)
	return receipts, nil
}

// runRecallPipeline performs every scoring pass of one recall: list, tombstone
// filter, the three signal rankings, RRF fusion, the debugRanking seam and the
// optional MinRelevance cut. Both Recall and RecallExplain consume the result.
//
// An empty corpus can still yield alias activity. The empty-result path fires
// the OnRecall hook for an existing namespace, and an absent namespace has
// neither a ranking nor activity.
func (s *Store) runRecallPipeline(ctx context.Context, agentID, query string, topK int) (*recallPipeline, error) {
	policy, err := s.resolveRecallPolicy(RecallOptions{})
	if err != nil {
		return nil, err
	}
	return s.runRecallPipelineWithPolicy(ctx, agentID, query, topK, policy)
}

func (s *Store) runRecallPipelineWithPolicy(ctx context.Context, agentID, query string, topK int, policy recallPolicy) (*recallPipeline, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.differentModel() {
		policy.noteVectorFallback(vectorModelMismatch)
	}
	// A gap in coverage still allows ranking the available vectors.
	// Record it even when a confidence filter selects no rows.
	if s.unembeddedCount(agentID) > 0 && s.hasEmbeddingProvider() {
		policy.noteVectorFallback(vectorIndexUnembedded)
	}
	if policy.metadata {
		policy.embedding = &confidenceEmbeddingCache{}
	}
	if s.cfg.CandidateRetrieval {
		p, err := s.runRecallPipelineIndexedWithPolicy(ctx, agentID, query, topK, policy)
		if err == nil {
			return p, nil
		}
		// Only "this index cannot answer" falls through to the scan. A real
		// storage error must surface, not be laundered into a slow success
		// that hides a broken store.
		if !errors.Is(err, errIndexUnusable) {
			return nil, err
		}
	}
	return s.runRecallPipelineScanWithPolicy(ctx, agentID, query, topK, policy)
}

// runRecallPipelineScan is the original path: load every fact the agent owns,
// score all of them, fuse. It is the reference implementation the indexed path
// is tested against, and the fallback whenever the index cannot answer.
func (s *Store) runRecallPipelineScan(ctx context.Context, agentID, query string, topK int) (*recallPipeline, error) {
	policy, err := s.resolveRecallPolicy(RecallOptions{})
	if err != nil {
		return nil, err
	}
	return s.runRecallPipelineScanWithPolicy(ctx, agentID, query, topK, policy)
}

func (s *Store) runRecallPipelineScanWithPolicy(ctx context.Context, agentID, query string, topK int, policy recallPolicy) (*recallPipeline, error) {
	start := time.Now()
	stored, vectorState, err := s.listLiteSnapshot(ctx, agentID)
	if err != nil {
		return nil, err
	}
	if len(stored) == 0 {
		if vectorState.pending {
			policy.noteVectorFallback(s.snapshotVectorFallback(vectorState))
		}
		return nil, nil
	}

	// Alias facts carry vocabulary mapping, not content: they never
	// enter the ranking corpus, the document frequencies or any result set —
	// non-injectable by construction. A superseded alias stops expanding and
	// dies like any fact, inheriting memory_reflect's machinery.
	var aliases []Fact
	content := make([]Fact, 0, len(stored))
	for _, f := range stored {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if f.Kind == KindAlias {
			if !f.IsSuperseded() {
				aliases = append(aliases, f)
			}
			continue
		}
		content = append(content, f)
	}
	effectiveQuery, activated := expandQuery(query, parseAliasFacts(aliases))

	// Drop superseded facts from the ranking corpus. Known tombstones also
	// require canonical vector eligibility before truncation, since their
	// external documents can outlive the canonical revision.
	facts := make([]Fact, 0, len(content))
	var supersededTexts map[string]bool
	var retiredBy map[string][]string
	for _, f := range content {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if f.IsSuperseded() {
			if supersededTexts == nil {
				supersededTexts = make(map[string]bool)
				retiredBy = make(map[string][]string)
			}
			supersededTexts[f.Text] = true
			// SupersededByAgent means "retired with nothing in its place", so
			// there is no replacement to hang the lineage off.
			if f.SupersededBy != SupersededByAgent {
				retiredBy[f.SupersededBy] = append(retiredBy[f.SupersededBy], f.ID)
			}
			continue
		}
		if policy.eligible(f.Confidence) {
			facts = append(facts, f)
		}
	}
	if len(facts) == 0 {
		if vectorState.pending {
			policy.noteVectorFallback(s.snapshotVectorFallback(vectorState))
		}
		if !policy.preview && s.cfg.OnRecall != nil {
			s.cfg.OnRecall(agentID, query, 0, time.Since(start))
		}
		if len(activated) != 0 {
			return &recallPipeline{activatedAliases: activated, activityOnly: true, nowT: s.now()}, nil
		}
		return nil, nil
	}

	factByID := make(map[string]*Fact, len(facts))
	factIndex := make(map[string]int, len(facts))
	for i := range facts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		factByID[facts[i].ID] = &facts[i]
		factIndex[facts[i].ID] = i
	}

	// rankBefore is the total order every ranking below uses: score
	// descending, then oldest first, then fact ID.
	//
	// Each of the three signal rankings turns scores into ranks, and those
	// ranks are what the RRF fusion actually reads. Sorting them with a
	// comparator that only looks at the score leaves the order of equal
	// scores unspecified — sort.Slice is not stable — so tied facts received
	// arbitrary ranks, arbitrary ranks produced different fused scores, and
	// the same query against the same store returned different facts from one
	// call to the next. With six facts written in the same instant, all six
	// rotations of the result were observable.
	//
	// CreatedAt comes before ID because it is meaningful: when two facts score
	// the same, the older one has been in the store longer and is the more
	// established of the two. ID is the final fallback, so the order is total
	// even for facts created in the same instant.
	rankBefore := func(aID string, aScore float64, bID string, bScore float64) bool {
		if aScore != bScore {
			return aScore > bScore
		}
		if fa, fb := factByID[aID], factByID[bID]; fa != nil && fb != nil && !fa.CreatedAt.Equal(fb.CreatedAt) {
			return fa.CreatedAt.Before(fb.CreatedAt)
		}
		return aID < bID
	}

	// --- Signal 1: vector similarity ---
	vectorRank := make(map[string]int, min(vectorBudget(topK), len(facts))) // factID → rank (1-based)
	vecResults, vectorFallback, vecErr := s.searchSnapshotVectors(ctx, agentID, effectiveQuery, vectorBudget(topK), factIndex, policy, vectorState, len(supersededTexts) != 0)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if vecErr != nil && (policy.filtered() || errors.Is(vecErr, errConfidenceQueryChanged)) {
		return nil, vecErr
	}
	if vecErr != nil {
		// The recall goes on without vectors, as it always has, and now says so.
		vectorFallback = MoreSevereVectorFallback(vectorFallback, vectorIndexUnavailable)
	}
	// Impose the same total order rankBefore uses everywhere else — score
	// descending, then ID ascending — before turning results into ranks. The
	// backend's own ordering is unspecified for equal similarities (chromem
	// iterates an internal map, so tied vectors came back in a different
	// order on every call), and an arbitrary order here fed arbitrary ranks
	// into the fusion: the same query returned different facts from one call
	// to the next whenever two embeddings tied.
	sort.SliceStable(vecResults, func(i, j int) bool {
		if vecResults[i].Similarity != vecResults[j].Similarity {
			return vecResults[i].Similarity > vecResults[j].Similarity
		}
		return vecResults[i].ID < vecResults[j].ID
	})
	for i, r := range vecResults {
		vectorRank[r.ID] = i + 1
	}

	// --- Signal 2: keyword relevance ---
	//
	// The detailed variant also returns the corpus statistics the weak-match
	// trigger and the vocabulary neighbourhood read — the specification
	// requires the trigger to cost no extra pass, so this is the same single
	// pass with the same scores.
	kwScores, df, perFactTf, err := keywordScoreDetailedContext(ctx, effectiveQuery, facts, s.cfg.StemKeywords)
	if err != nil {
		return nil, err
	}
	type kwEntry struct {
		id    string
		score float64
	}
	kwSorted := make([]kwEntry, 0, len(kwScores))
	for id, sc := range kwScores {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		kwSorted = append(kwSorted, kwEntry{id, sc})
	}
	sort.Slice(kwSorted, func(i, j int) bool {
		return rankBefore(kwSorted[i].id, kwSorted[i].score, kwSorted[j].id, kwSorted[j].score)
	})
	kwRank := make(map[string]int, len(kwSorted))
	for i, e := range kwSorted {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		kwRank[e.id] = i + 1
	}

	// --- Signal 3: recency score ---
	//
	// The recency score is exp(-λ·age) with λ = ln2 / DecayHalfLife (30-day
	// default) — strictly monotonic in CreatedAt, so a fact's recency rank is
	// its position in the newest-first list, and listLite already returns
	// exactly that order (CreatedAt desc, with bbolt's ID-asc key order
	// surviving the stable sort for equal stamps). That is precisely
	// rankBefore's recency order, so this signal needs no sort of its own —
	// and equal-CreatedAt facts (same clock tick; Windows ticks at ~15.6 ms)
	// resolve by ID deterministically instead of by sort.Slice's unspecified
	// tie order. One less O(n log n) pass per recall, on top of the
	// determinism.
	recRank := make(map[string]int, len(facts))
	for i := range facts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		recRank[facts[i].ID] = i + 1
	}
	nowT := s.now()

	// --- RRF fusion ---
	//
	// k=60 is the constant from Cormack, Clarke & Buettcher (SIGIR 2009). It
	// stays fixed: it damps the difference between adjacent ranks, and with a
	// single signal enabled it cannot change the ordering at all, so making it
	// configurable would add a knob with no reachable effect.
	const k = 60.0
	w := s.cfg.SignalWeights
	if w == nil {
		d := DefaultSignalWeights()
		w = &d
	}
	candidates := make(map[string]float64, len(facts))
	var baseScores map[string]float64
	if policy.weight != 0 {
		baseScores = make(map[string]float64, len(facts))
	}
	for _, f := range facts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rrf := 0.0
		if r, ok := vectorRank[f.ID]; ok {
			rrf += w.Vector / (k + float64(r))
		}
		if r, ok := kwRank[f.ID]; ok {
			rrf += w.Keyword / (k + float64(r))
		}
		if r, ok := recRank[f.ID]; ok {
			rrf += w.Recency / (k + float64(r))
		}
		if baseScores != nil {
			baseScores[f.ID] = rrf
		}
		candidates[f.ID] = rrf * policy.factor(f.Confidence)
	}

	allScored := make([]scored, 0, len(candidates))
	for id, sc := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		allScored = append(allScored, scored{id, sc})
	}
	sort.Slice(allScored, func(i, j int) bool {
		return rankBefore(allScored[i].id, allScored[i].score, allScored[j].id, allScored[j].score)
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Test-only seam. Nil in production; the golden fixture sets it to freeze
	// the fused scores themselves rather than only their argmax.
	//
	// Recording just the returned order proved far too weak: mutation testing
	// showed a golden built on order alone passing with the default recency
	// weight changed from 0.5 to 0.6, and with the RRF constant k changed from
	// 60 to 50. Both alter every score; neither reordered the head of this
	// corpus. A gate on ranking knobs has to observe the ranking arithmetic.
	if !policy.preview && s.debugRanking != nil {
		snapshot := make([]scored, len(allScored))
		copy(snapshot, allScored)
		s.debugRanking(query, snapshot)
	}

	// Optional relevance floor, relative to the best score in this result set.
	// At the default of 0 every score clears the bar and the slice is
	// untouched, which is the pre-v0.10.0 contract of returning exactly topK.
	if s.cfg.MinRelevance > 0 && len(allScored) > 0 {
		floor := s.cfg.MinRelevance * allScored[0].score
		cut := len(allScored)
		for i, sc := range allScored {
			if sc.score < floor {
				cut = i
				break
			}
		}
		allScored = allScored[:cut]
	}

	// The scan path answers the diagnostic's three questions from the arrays
	// it already built; the candidate-set path answers them from the index.
	// Same spec, one implementation.
	feedback := weakMatchFeedback(weakMatchInput{
		originalQuery:  query,
		effectiveQuery: effectiveQuery,
		doStem:         s.cfg.StemKeywords,
		n:              len(facts),
		df:             func(t string) int { return df[t] },
		tf: func(id string) map[string]int {
			if idx, ok := factIndex[id]; ok {
				return perFactTf[idx]
			}
			return nil
		},
		seedDocs: func(seeds map[string]bool) []map[string]int {
			out := make([]map[string]int, 0, len(perFactTf))
			for _, tf := range perFactTf {
				if ctx.Err() != nil {
					return nil
				}
				for t := range tf {
					if seeds[t] {
						out = append(out, tf)
						break
					}
				}
			}
			return out
		},
		ranked: allScored,
		topK:   topK,
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	policy.noteVectorFallback(vectorFallback)
	return &recallPipeline{
		corpusSize:       len(facts),
		activatedAliases: activated,

		policy:          policy,
		baseScores:      baseScores,
		facts:           facts,
		factByID:        factByID,
		ranked:          allScored,
		vectorRank:      vectorRank,
		kwRank:          kwRank,
		recRank:         recRank,
		k:               k,
		nowT:            nowT,
		supersededTexts: supersededTexts,
		retiredBy:       retiredBy,
		feedback:        feedback,
		df:              df,
	}, nil
}

// lineage walks retained tombstones to find reachable predecessor IDs.
// Removing an intermediate tombstone can shorten the chain.
//
// The walk carries its own visited set. A supersede cycle is already a doctor
// finding rather than an impossibility, and a receipt is not the place to
// discover it by hanging.
func (p *recallPipeline) lineage(id string) []string {
	if len(p.retiredBy) == 0 {
		return nil
	}
	var out []string
	seen := map[string]bool{id: true}
	queue := []string{id}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, retired := range p.retiredBy[cur] {
			if seen[retired] {
				continue
			}
			seen[retired] = true
			out = append(out, retired)
			queue = append(queue, retired)
		}
	}
	return out
}

// keywordScore returns a TF-IDF-like score for each fact against the query.
// It uses simple term frequency over token overlap — no external deps.
//
// One tokenize pass per fact: each fact's term frequencies are computed once
// and reused for both the document-frequency counts and the scoring pass. The
// two-pass version re-tokenized every fact (10k facts ≈ 11 ms per pass, which
// showed up directly in the hook latency gate), with byte-identical scores.
func keywordScore(query string, facts []Fact) map[string]float64 {
	return keywordScoreStem(query, facts, false)
}

// keywordScoreStem retains the pre-feedback signature: the plain scores.
func keywordScoreStem(query string, facts []Fact, doStem bool) map[string]float64 {
	scores, _, _ := keywordScoreDetailed(query, facts, doStem)
	return scores
}

// keywordScoreDetailed is keywordScoreStem plus the corpus statistics the
// weak-match trigger and the vocabulary neighbourhood read: the document
// frequency of every corpus term (not just the query's) and each fact's
// token→frequency map. One tokenize pass per fact — the same pass the two-
// pass comment above describes — so the feedback costs nothing extra over
// the plain scorer, and the scores are byte-identical.
func keywordScoreDetailed(query string, facts []Fact, doStem bool) (map[string]float64, map[string]int, []map[string]int) {
	scores, df, tf, _ := keywordScoreDetailedContext(context.Background(), query, facts, doStem)
	return scores, df, tf
}

func keywordScoreDetailedContext(ctx context.Context, query string, facts []Fact, doStem bool) (map[string]float64, map[string]int, []map[string]int, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}
	queryTerms := tokenizeStem(query, doStem)
	if len(queryTerms) == 0 {
		return nil, nil, nil, nil
	}

	perFactTf := make([]map[string]int, len(facts))
	factLen := make([]int, len(facts))
	df := make(map[string]int, len(queryTerms)*8)
	for i, f := range facts {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		terms := tokenizeStem(factLexicalText(f), doStem)
		tf := make(map[string]int, len(terms))
		for _, t := range terms {
			tf[t]++
		}
		// DF: how many facts contain each term — exactly the set of unique
		// terms in the fact, which the tf map already holds. Computed for
		// every corpus term, because the vocabulary neighbourhood's idf needs
		// document frequencies for candidate terms the query never mentioned.
		for t := range tf {
			df[t]++
		}
		perFactTf[i] = tf
		factLen[i] = len(terms)
	}

	n := float64(len(facts))
	scores := make(map[string]float64, len(facts))
	for i := range facts {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		var score float64
		for _, qt := range queryTerms {
			if count, ok := perFactTf[i][qt]; ok {
				idf := math.Log((n + 1) / (float64(df[qt]) + 1))
				score += float64(count) * idf
			}
		}
		if score > 0 {
			scores[facts[i].ID] = score / float64(factLen[i]+1)
		}
	}
	return scores, df, perFactTf, ctx.Err()
}

// stopWordSet is allocated once at package init time and shared across all calls.
var stopWordSet = func() map[string]bool {
	words := []string{
		"a", "an", "the", "is", "it", "in", "on", "at", "to", "for",
		"of", "and", "or", "but", "not", "with", "this", "that", "was",
		"are", "be", "by", "as", "from", "up", "has", "had", "have",
		"its", "my", "me", "we", "he", "she", "they", "you", "i",
	}
	m := make(map[string]bool, len(words))
	for _, w := range words {
		m[w] = true
	}
	return m
}()

// tokenize splits text into lowercase tokens, removing stop words.
func tokenize(text string) []string { return tokenizeStem(text, false) }

// tokenizeStem is tokenize with the morphology fold made explicit. Stopwords
// are matched before stemming, against the word as written: the stop list is a
// list of surface forms, and stemming it first would let "does" survive as
// "doe" while "do" is dropped.
func tokenizeStem(text string, doStem bool) []string {
	words := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !('a' <= r && r <= 'z') && !('0' <= r && r <= '9')
	})
	result := make([]string, 0, len(words))
	for _, w := range words {
		if len(w) > 1 && !stopWordSet[w] {
			if doStem {
				w = stem(w)
			}
			result = append(result, w)
		}
	}
	return result
}

// scored is one fact's fused RRF score. Package-level so the debugRanking
// seam can hand it to a test without exporting anything.
type scored struct {
	id    string
	score float64
}

// SignalWeights sets the relative contribution of each retrieval signal to the
// fused ranking. Zero disables a signal entirely.
//
// The defaults are the values that were compile-time constants before v0.10.0.
// Recency is deliberately weighted below the other two: it is a tie-breaker
// that keeps fresh context ahead of equally-relevant stale context, not a
// ranking criterion of its own. Weighted at parity it drowns relevance out on
// any store with a steady write rate.
type SignalWeights struct {
	// Vector weights cosine similarity from the vector store. Ignored when no
	// embedder is configured, since there are no vector ranks to weight.
	Vector float64
	// Keyword weights the TF-IDF approximation over stored text.
	Keyword float64
	// Recency weights the exponential decay from CreatedAt.
	Recency float64
}

// DefaultSignalWeights returns the weights Recall uses when StoreConfig leaves
// SignalWeights nil: vector 1.0, keyword 1.0, recency 0.5.
func DefaultSignalWeights() SignalWeights {
	return SignalWeights{Vector: 1.0, Keyword: 1.0, Recency: 0.5}
}

// kgMaxNeighbors caps how many knowledge-graph neighbour labels Recall may
// append after the ranked facts (ADR-003 condition 2). A constant, not a
// setting: enrichment is a hint with a fixed budget.
const kgMaxNeighbors = 3
