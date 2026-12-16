package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	graymatter "github.com/angelnicolasc/graymatter"
	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/audit"
	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/daemon"
	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/harness"
	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/kg"
	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/session"
	"github.com/angelnicolasc/graymatter/pkg/memory"
)

// cliStore is the persistence surface CLI commands and the TUI consume.
//
// There are exactly two implementations and one place that picks between
// them (openStore): the daemon client (default — concurrent-safe, issue #8)
// and the in-process direct store (--no-daemon / GRAYMATTER_NO_DAEMON=1,
// for debugging and air-gapped inspection). Commands never open bbolt
// themselves and never branch on the mode.
type cliStore interface {
	// Core memory surface.
	Remember(ctx context.Context, agentID, text string) error
	PutShared(ctx context.Context, text string) error
	RecallDefault(ctx context.Context, agentID, query string) ([]string, error)
	Recall(ctx context.Context, agentID, query string, topK int) ([]string, error)
	RecallShared(ctx context.Context, query string, topK int) ([]string, error)
	RecallAll(ctx context.Context, agentID, query string, topK int) ([]string, error)
	// RecallExplain is the Recall ranking with per-fact receipts (v0.17.0).
	// TopK<=0 uses the store's configured default, like Recall.
	RecallExplain(ctx context.Context, agentID, query string, topK int) ([]memory.RecallReceipt, error)
	// RecallDetailed is the Recall ranking plus the weak-match vocabulary
	// block (v0.18.0): identical facts, additive feedback text.
	RecallDetailed(ctx context.Context, agentID, query string, topK int) ([]string, string, error)
	// PutAlias teaches the store's vocabulary (v0.18.0): term ≡ equivalents.
	// Alias facts are never injectable.
	PutAlias(ctx context.Context, agentID, term string, equivalents []string) error
	List(agentID string) ([]memory.Fact, error)
	ListAgents() ([]string, error)
	Stats(agentID string) (memory.MemoryStats, error)
	Delete(agentID, factID string) error
	UpdateFact(agentID string, f memory.Fact) error
	// Consolidate runs with the store owner's own policy: through the daemon
	// that is the daemon's configuration, and clients cannot override it.
	Consolidate(ctx context.Context, agentID string) error

	// Host-level surface (checkpoints, sessions, KG, audit, tokens).
	CheckpointSave(cp session.Checkpoint) (session.Checkpoint, error)
	CheckpointLoad(agentID, checkpointID string) (*session.Checkpoint, error)
	CheckpointResume(agentID string) (*session.Checkpoint, error)
	CheckpointList(agentID string) ([]session.Checkpoint, error)
	SessionsList() ([]harness.HarnessSession, error)
	SessionKill(id string) error
	SessionResolve(agentID, sessionID string) (string, error)
	KGNodes() ([]kg.Node, error)
	KGEdges() ([]kg.Edge, error)
	KGLink(from, to, relation string) error
	ExportGraphObsidian(outDir string) error
	AuditWrite(e audit.Entry) error
	TokenSummary(days int) (harness.TokenUsageSummary, error)
	TokenRecord(agent, model string, input, output, cacheRead, cacheWrite uint64) error
	SessionSave(hs harness.HarnessSession) error
	// Aggregated views for status screens. Both are read-only snapshots.
	StoreOverview() (*daemon.StoreOverviewResponse, error)
	KGState() (*daemon.KGStateResponse, error)

	// IsReadOnly reports a degraded direct open (--no-daemon while another
	// process holds the write lock). Always false through the daemon.
	IsReadOnly() bool

	// Ready reports whether the store answers right now, reconnecting first if
	// the connection died. Long-lived callers use it to tell "serving" apart
	// from "serving nothing but errors".
	Ready() error

	Close() error
}

type returningFactStore interface {
	PutReturningFact(context.Context, string, string) (memory.Fact, error)
}

// daemonStore adapts *daemon.Client to cliStore (only the bits the client
// doesn't already satisfy structurally).
type daemonStore struct {
	*daemon.Client
	config *connectionConfig
}

func (d daemonStore) IsReadOnly() bool { return false }

// StoreOverview and KGState pass through to the host service; the daemon owns
// the aggregation because it owns the bbolt handle.
func (d daemonStore) StoreOverview() (*daemon.StoreOverviewResponse, error) {
	return d.Client.StoreOverview()
}

func (d daemonStore) KGState() (*daemon.KGStateResponse, error) {
	return d.Client.KGState()
}

// ExportGraphObsidian runs host-side: the graph lives on the daemon's bbolt
// handle, so only the destination path crosses the wire.
func (d daemonStore) ExportGraphObsidian(outDir string) error {
	return d.Client.KGExportObsidian(outDir)
}

// Ready uses the RPC protocol ping, which is the cheapest call that proves the
// daemon is both reachable and speaking a compatible protocol.
func (d daemonStore) Ready() error { return d.Ping() }

// compile-time checks: store implementations satisfy their internal contracts.
var (
	_ cliStore = daemonStore{}
	_ cliStore = (*directStore)(nil)
)

var (
	_ returningFactStore = daemonStore{}
	_ returningFactStore = (*directStore)(nil)
	_ returningFactStore = (*reconnectingStore)(nil)
)

// openStore is the single entry point commands use to reach the store.
//
// Daemon handles come wrapped so a daemon restart does not strand whoever is
// holding one. Short-lived commands never notice; the TUI and the REST server
// hold a handle for as long as they run, and used to die permanently when the
// daemon went away.
//
// The direct store is deliberately not wrapped: there is no connection to lose
// in-process, and a "reconnect" would re-open bbolt while the first handle is
// still live, which the single-writer lock would refuse.
func openStore() (cliStore, error) {
	if intent := initialIntent(false); intent.ExplicitFamily != "" {
		return openWithIntent(context.Background(), dataDir, intent, false)
	}
	if noDaemon || os.Getenv("GRAYMATTER_NO_DAEMON") == "1" {
		return openDirectStore()
	}
	s, err := reopenStore()
	if err != nil {
		return nil, err
	}
	return newReconnectingStore(s), nil
}

// openStoreAt binds a runtime invocation to one resolved directory. Unlike
// openStore, reconnects cannot pick up a later change to the CLI's global
// dataDir or process working directory.
func openStoreAt(dir string) (cliStore, error) {
	return openWithIntent(context.Background(), dir, initialIntent(false), false)
}

// --- direct (in-process) implementation --------------------------------------

// directStore wraps a Memory + raw db for --no-daemon operation. It is also
// what unit tests construct to exercise command logic without a daemon.
type directStore struct {
	mem   *graymatter.Memory
	store graymatter.AdvancedStore
}

func openDirectStore() (*directStore, error) {
	return openDirectStoreAt(dataDir)
}

func openDirectStoreAt(dir string) (*directStore, error) {
	return openDirectWithIntent(context.Background(), dir, initialIntent(false), false)
}

func openDirectWithIntent(ctx context.Context, dir string, intent daemon.OpenIntent, hook bool) (*directStore, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg := graymatter.DefaultConfig()
	if err := daemon.ValidateEmbedding(cfg); err != nil {
		return nil, err
	}
	if err := daemon.WaitForOpen(ctx, dir, intent); err != nil {
		return nil, err
	}
	cfg.DataDir = dir
	opening := newDirectOpening(ctx, dir, intent, hook)
	cfg.OnOpenProgress = opening.progress
	mem, err := graymatter.NewWithConfig(cfg)
	if err != nil {
		return nil, err
	}
	if err := opening.owner.Ready(); err != nil {
		_ = mem.Close()
		return nil, fmt.Errorf("publish store readiness: %w", err)
	}
	store := mem.Advanced()
	if store == nil {
		_ = mem.Close()
		return nil, fmt.Errorf("store not initialised")
	}
	ds := &directStore{mem: mem, store: store}
	if os.Getenv("GRAYMATTER_KG") == "1" {
		if err := maybeWireKG(store, mem.Config()); err != nil {
			_ = mem.Close()
			return nil, err
		}
	} else if err := wireExistingGraphMaintenance(store); err != nil {
		fmt.Fprintf(os.Stderr, "knowledge graph maintenance unavailable: %v\n", err)
	}
	return ds, nil
}

// maybeWireKG turns on knowledge-graph auto-population for an already-open
// advanced store: the graph opens on the same bbolt handle and the regex
// extractor feeds consolidation. Opt-in via GRAYMATTER_KG=1 (direct mode) or
// daemon --kg.
func maybeWireKG(adv graymatter.AdvancedStore, cfg graymatter.Config) error {
	g, err := kg.Open(adv.DB())
	if err != nil {
		return fmt.Errorf("knowledge graph: %w", err)
	}
	graphAdapter := kg.NewGraphAdapter(g)
	extractor := kg.NewExtractorAdapter(kg.ExtractorForStore(cfg.AnthropicAPIKey, cfg.AnthropicBaseURL))
	adv.SetKG(graphAdapter, extractor)
	return nil
}

func wireExistingGraphMaintenance(adv graymatter.AdvancedStore) error {
	maintainer, ok := adv.(interface{ SetGraphMaintenance(memory.GraphAccessor) })
	if !ok || adv.IsReadOnly() {
		return nil
	}
	// Ordinary memory commands leave a store without graph state alone.
	if _, err := kg.OpenRead(adv.DB()); err != nil {
		if errors.Is(err, kg.ErrNoGraph) {
			return nil
		}
		return err
	}
	graph, err := kg.Open(adv.DB())
	if err != nil {
		return err
	}
	maintainer.SetGraphMaintenance(kg.NewGraphAdapter(graph))
	return nil
}

func (d *directStore) Remember(ctx context.Context, agentID, text string) error {
	return d.mem.Remember(ctx, agentID, text)
}

// PutReturningFact preserves Remember semantics and returns the durable identity.
func (d *directStore) PutReturningFact(ctx context.Context, agentID, text string) (memory.Fact, error) {
	store, ok := d.store.(interface {
		PutReturningFact(context.Context, string, string) (memory.Fact, error)
		LaunchAsyncConsolidate(string, memory.ConsolidateConfig)
	})
	if !ok {
		return memory.Fact{}, fmt.Errorf("memory store does not expose PutReturningFact")
	}
	fact, err := store.PutReturningFact(ctx, agentID, text)
	if err != nil {
		return memory.Fact{}, fmt.Errorf("graymatter: remember: %w", err)
	}
	cfg := d.mem.Config()
	if cfg.AsyncConsolidate {
		store.LaunchAsyncConsolidate(agentID, cfg)
	}
	return fact, nil
}

func (d *directStore) PutShared(ctx context.Context, text string) error {
	return d.mem.RememberShared(ctx, text)
}

func (d *directStore) RecallDefault(ctx context.Context, agentID, query string) ([]string, error) {
	return d.mem.Recall(ctx, agentID, query)
}

func (d *directStore) Recall(ctx context.Context, agentID, query string, topK int) ([]string, error) {
	if topK <= 0 {
		return d.mem.Recall(ctx, agentID, query)
	}
	return d.store.Recall(ctx, agentID, query, topK)
}

func (d *directStore) RecallShared(ctx context.Context, query string, topK int) ([]string, error) {
	if topK <= 0 {
		return d.mem.RecallShared(ctx, query)
	}
	return d.store.RecallShared(ctx, query, topK)
}

func (d *directStore) RecallAll(ctx context.Context, agentID, query string, topK int) ([]string, error) {
	if topK <= 0 {
		return d.mem.RecallAll(ctx, agentID, query)
	}
	if ra, ok := d.store.(interface {
		RecallAll(ctx context.Context, agentID, query string, topK int) ([]string, error)
	}); ok {
		return ra.RecallAll(ctx, agentID, query, topK)
	}
	return d.mem.RecallAll(ctx, agentID, query)
}

// RecallExplain reaches the concrete store the same way RecallAll does:
// AdvancedStore deliberately does not grow a method for every retrieval
// variant, and the concrete store implements this one.
func (d *directStore) RecallExplain(ctx context.Context, agentID, query string, topK int) ([]memory.RecallReceipt, error) {
	if topK <= 0 {
		topK = d.mem.Config().TopK
	}
	if re, ok := d.store.(interface {
		RecallExplain(ctx context.Context, agentID, query string, topK int) ([]memory.RecallReceipt, error)
	}); ok {
		return re.RecallExplain(ctx, agentID, query, topK)
	}
	return nil, fmt.Errorf("memory store does not expose RecallExplain")
}

// RecallDetailed reaches the concrete store the same way RecallExplain does.
func (d *directStore) RecallDetailed(ctx context.Context, agentID, query string, topK int) ([]string, string, error) {
	if topK <= 0 {
		topK = d.mem.Config().TopK
	}
	if rd, ok := d.store.(interface {
		RecallDetailed(ctx context.Context, agentID, query string, topK int) ([]string, string, error)
	}); ok {
		return rd.RecallDetailed(ctx, agentID, query, topK)
	}
	return nil, "", fmt.Errorf("memory store does not expose RecallDetailed")
}

// RecallDetailedVectorFallback is RecallDetailed plus the vector degradation
// of the recall; a store that cannot report it answers like RecallDetailed.
func (d *directStore) RecallDetailedVectorFallback(ctx context.Context, agentID, query string, topK int) ([]string, string, string, error) {
	rd, ok := d.store.(interface {
		RecallDetailedVectorFallback(ctx context.Context, agentID, query string, topK int) ([]string, string, string, error)
	})
	if !ok {
		facts, feedback, err := d.RecallDetailed(ctx, agentID, query, topK)
		return facts, feedback, "", err
	}
	if topK <= 0 {
		topK = d.mem.Config().TopK
	}
	return rd.RecallDetailedVectorFallback(ctx, agentID, query, topK)
}

// RecallSharedVectorFallback is RecallShared plus the vector degradation.
func (d *directStore) RecallSharedVectorFallback(ctx context.Context, query string, topK int) ([]string, string, error) {
	rs, ok := d.store.(interface {
		RecallSharedVectorFallback(ctx context.Context, query string, topK int) ([]string, string, error)
	})
	if !ok {
		facts, err := d.RecallShared(ctx, query, topK)
		return facts, "", err
	}
	if topK > 0 {
		return rs.RecallSharedVectorFallback(ctx, query, topK)
	}
	facts, fallback, err := rs.RecallSharedVectorFallback(ctx, query, d.mem.Config().TopK)
	if err != nil {
		return nil, "", fmt.Errorf("graymatter: recall shared: %w", err)
	}
	return facts, fallback, nil
}

// RecallAllVectorFallback is RecallAll plus the vector degradation of the two
// namespaces.
func (d *directStore) RecallAllVectorFallback(ctx context.Context, agentID, query string, topK int) ([]string, string, error) {
	ra, ok := d.store.(interface {
		RecallAllVectorFallback(ctx context.Context, agentID, query string, topK int) ([]string, string, error)
	})
	if !ok {
		facts, err := d.RecallAll(ctx, agentID, query, topK)
		return facts, "", err
	}
	if topK > 0 {
		return ra.RecallAllVectorFallback(ctx, agentID, query, topK)
	}
	facts, fallback, err := ra.RecallAllVectorFallback(ctx, agentID, query, d.mem.Config().TopK)
	if err != nil {
		return nil, "", fmt.Errorf("graymatter: recall all: %w", err)
	}
	return facts, fallback, nil
}

// PutAlias writes an alias fact through the concrete store.
func (d *directStore) PutAlias(ctx context.Context, agentID, term string, equivalents []string) error {
	if pa, ok := d.store.(interface {
		PutAlias(ctx context.Context, agentID, term string, equivalents []string) (memory.Fact, error)
	}); ok {
		_, err := pa.PutAlias(ctx, agentID, term, equivalents)
		return err
	}
	return fmt.Errorf("memory store does not expose PutAlias")
}

func (d *directStore) List(agentID string) ([]memory.Fact, error) { return d.store.List(agentID) }
func (d *directStore) ListAgents() ([]string, error)              { return d.store.ListAgents() }
func (d *directStore) Stats(agentID string) (memory.MemoryStats, error) {
	return d.store.Stats(agentID)
}
func (d *directStore) Delete(agentID, factID string) error { return d.store.Delete(agentID, factID) }
func (d *directStore) Consolidate(ctx context.Context, agentID string) error {
	return d.mem.Consolidate(ctx, agentID)
}

// Ready round-trips to bbolt. In-process there is no connection to lose, but
// the caller should not have to know which implementation it holds.
func (d *directStore) Ready() error {
	_, err := d.store.ListAgents()
	return err
}
func (d *directStore) UpdateFact(agentID string, f memory.Fact) error {
	return d.store.UpdateFact(agentID, f)
}

func (d *directStore) CheckpointSave(cp session.Checkpoint) (session.Checkpoint, error) {
	return session.Save(d.store.DB(), cp)
}

func (d *directStore) CheckpointLoad(agentID, checkpointID string) (*session.Checkpoint, error) {
	return session.Load(d.store.DB(), agentID, checkpointID)
}

func (d *directStore) CheckpointResume(agentID string) (*session.Checkpoint, error) {
	return session.Resume(d.store.DB(), agentID)
}

func (d *directStore) CheckpointList(agentID string) ([]session.Checkpoint, error) {
	return session.List(d.store.DB(), agentID)
}

func (d *directStore) SessionsList() ([]harness.HarnessSession, error) {
	return harness.ListSessionsDB(d.store.DB())
}

func (d *directStore) SessionKill(id string) error {
	return harness.KillSessionDB(d.store.DB(), id)
}

func (d *directStore) SessionResolve(agentID, sessionID string) (string, error) {
	return harness.ResolveSessionIDDB(d.store.DB(), agentID, sessionID)
}

func (d *directStore) KGNodes() ([]kg.Node, error) {
	g, err := kg.OpenRead(d.store.DB())
	if err != nil {
		if errors.Is(err, kg.ErrNoGraph) {
			return nil, nil
		}
		return nil, err
	}
	return g.AllNodes()
}

// KGEdges returns every edge in the graph (empty when no graph exists).
func (d *directStore) KGEdges() ([]kg.Edge, error) {
	g, err := kg.OpenRead(d.store.DB())
	if err != nil {
		if errors.Is(err, kg.ErrNoGraph) {
			return nil, nil
		}
		return nil, err
	}
	return g.AllEdges()
}

func (d *directStore) KGLink(from, to, relation string) error {
	g, err := kg.Open(d.store.DB())
	if err != nil {
		return fmt.Errorf("knowledge graph not available: %w", err)
	}
	return kg.NewGraphAdapter(g).LinkNodes(from, to, relation)
}

// ExportGraphObsidian writes the graph's entity notes and canvas into outDir.
// Direct mode opens the graph on this process's bbolt handle.
func (d *directStore) ExportGraphObsidian(outDir string) error {
	g, err := kg.Open(d.store.DB())
	if err != nil {
		return fmt.Errorf("knowledge graph not available: %w", err)
	}
	return g.ExportObsidian(outDir)
}

func (d *directStore) AuditWrite(e audit.Entry) error {
	return audit.Write(d.store.DB(), e)
}

func (d *directStore) TokenSummary(days int) (harness.TokenUsageSummary, error) {
	return harness.LoadTokenUsageSummary(d.store.DB(), days)
}

func (d *directStore) TokenRecord(agent, model string, input, output, cacheRead, cacheWrite uint64) error {
	return harness.RecordTokenUsage(d.store.DB(), agent, model, input, output, cacheRead, cacheWrite)
}

func (d *directStore) SessionSave(hs harness.HarnessSession) error {
	return harness.SaveSessionDB(d.store.DB(), hs)
}

// StoreOverview computes the same aggregates the daemon's Host.StoreOverview
// returns, in-process. The two implementations must stay semantically
// identical; each is tested against ground truth on a seeded store — the
// daemon side in TestHostService_CoreSurface, this side by cmd_status_test.go.
func (d *directStore) StoreOverview() (*daemon.StoreOverviewResponse, error) {
	agents, err := d.store.ListAgents()
	if err != nil {
		return nil, err
	}
	resp := &daemon.StoreOverviewResponse{MaintenanceMode: daemon.MaintenanceOnly, Agents: make([]daemon.AgentSummary, 0, len(agents))}
	for _, a := range agents {
		facts, err := memory.ReadFactSummary(context.Background(), d.store, a)
		if err != nil {
			return nil, err
		}
		sum := daemon.AgentSummary{Agent: a, LiveFacts: facts.Live.FactCount, Recalls: facts.Recalls, AvgWeight: facts.Live.AvgWeight, OldestAt: facts.Live.OldestAt, NewestAt: facts.Live.NewestAt}
		resp.TotalTombstones += facts.Tombstones
		resp.TotalAgents++
		resp.TotalLiveFacts += sum.LiveFacts
		resp.Agents = append(resp.Agents, sum)
	}
	resp.PendingVectorOps = d.store.PendingVectorCount()
	resp.Consolidations, resp.FactsConsumed = memory.ReadConsolidationCounters(d.store.DB())
	if err := daemon.ReadStoreReviewOverview(d.store.DB(), resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// KGState mirrors the daemon's view: the graph is openable on any bbolt
// handle; auto-population in direct mode is env-gated.
func (d *directStore) KGState() (*daemon.KGStateResponse, error) {
	resp := &daemon.KGStateResponse{AutoPopulate: os.Getenv("GRAYMATTER_KG") == "1"}
	g, err := kg.OpenRead(d.store.DB())
	if err != nil {
		if errors.Is(err, kg.ErrNoGraph) {
			return resp, nil
		}
		return nil, err
	}
	nodes, err := g.AllNodes()
	if err != nil {
		return nil, err
	}
	resp.Nodes = len(nodes)
	report, err := g.ProvenanceReport()
	if err != nil {
		return nil, err
	}
	resp.Edges = report.Complete + report.Incomplete
	resp.Provenance = &report
	return resp, nil
}

func (d *directStore) IsReadOnly() bool { return d.store.IsReadOnly() }

func (d *directStore) Close() error { return d.mem.Close() }
