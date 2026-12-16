package rpc

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"net/rpc"
	"net/rpc/jsonrpc"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/angelnicolasc/graymatter/pkg/memory"
)

// Backend is the in-process surface the RPC server wraps.
//
// It is deliberately a strict subset of graymatter.AdvancedStore: DB()
// is excluded because raw bbolt handles cannot cross a process
// boundary, and Consolidate keeps the in-process signature so
// *memory.Store satisfies us directly.
//
// The concrete *memory.Store satisfies this interface (verified by the
// compile-time assertion below). Tests may supply their own minimal
// implementation.
type Backend interface {
	Put(ctx context.Context, agentID, text string) error
	PutShared(ctx context.Context, text string) error
	Recall(ctx context.Context, agentID, query string, topK int) ([]string, error)
	RecallDetailed(ctx context.Context, agentID, query string, topK int) ([]string, string, error)
	PutAlias(ctx context.Context, agentID, term string, equivalents []string) (memory.Fact, error)
	RecallShared(ctx context.Context, query string, topK int) ([]string, error)
	RecallAll(ctx context.Context, agentID, query string, topK int) ([]string, error)
	RecallExplain(ctx context.Context, agentID, query string, topK int) ([]memory.RecallReceipt, error)
	List(agentID string) ([]memory.Fact, error)
	ListAgents() ([]string, error)
	Stats(agentID string) (memory.MemoryStats, error)
	Delete(agentID, factID string) error
	UpdateFact(agentID string, f memory.Fact) error
	Consolidate(ctx context.Context, agentID string, cfg memory.ConsolidateConfig) error
	PendingVectorCount() int
}

// returningFactWriter keeps the additive capability out of public Backend.
type returningFactWriter interface {
	PutReturningFact(ctx context.Context, agentID, text string) (memory.Fact, error)
}

// compile-time guarantee that *memory.Store satisfies Backend.
var _ Backend = (*memory.Store)(nil)

// Server exposes a Backend over net/rpc + JSON.
//
// One Server instance handles many concurrent client connections; net/rpc
// dispatches each call on its own goroutine. The underlying Backend is
// expected to be safe for concurrent use (memory.Store is).
//
// Server tracks a "last activity" timestamp updated on every successful
// dispatch. Daemon mode uses this to drive idle-exit; standalone callers
// can ignore it.
type Server struct {
	backend          Backend
	consolidateCfg   memory.ConsolidateConfig
	lastActivityUnix int64 // atomic; UnixNano
	activeConns      int64 // atomic
	token            string
	extra            map[string]any // additional net/rpc services, by name
	startedBy        string
	daemonConfig     func() []ConfigEntry

	stop      chan struct{}
	stopOnce  sync.Once
	wg        sync.WaitGroup
	listener  net.Listener
	listenErr atomic.Value // error

	connsMu         sync.Mutex
	conns           map[net.Conn]struct{}
	inspectionMu    sync.Mutex
	inspectionCalls map[string]inspectionCallState
}

// NewServer constructs a Server wrapping backend. The consolidateCfg is
// used when handling RPC ConsolidateRequest calls; pass the same Config
// the daemon uses elsewhere so consolidation policy is consistent.
func NewServer(backend Backend, consolidateCfg memory.ConsolidateConfig) *Server {
	// Capability probes must only call methods on an available backend.
	if isNilValue(backend) {
		backend = nil
	}
	s := &Server{
		backend:        backend,
		consolidateCfg: consolidateCfg,
		stop:           make(chan struct{}),
		conns:          make(map[net.Conn]struct{}),
	}
	s.touch()
	return s
}

// admitConn makes shutdown responsible for the connection before authentication.
func (s *Server) admitConn(c net.Conn) bool {
	s.connsMu.Lock()
	defer s.connsMu.Unlock()
	select {
	case <-s.stop:
		return false
	default:
	}
	s.conns[c] = struct{}{}
	s.wg.Add(1)
	return true
}

// untrackConn releases a connection once its handler has closed it.
func (s *Server) untrackConn(c net.Conn) {
	s.connsMu.Lock()
	delete(s.conns, c)
	s.connsMu.Unlock()
	s.wg.Done()
}

// touch updates the last-activity timestamp to now.
func (s *Server) touch() {
	atomic.StoreInt64(&s.lastActivityUnix, time.Now().UnixNano())
}

// LastActivity returns the wall-clock time of the most recent successful RPC
// dispatch or connection close. Useful for idle-exit timers.
func (s *Server) LastActivity() time.Time {
	return time.Unix(0, atomic.LoadInt64(&s.lastActivityUnix))
}

// ActiveConns returns the number of currently connected clients. Idle-exit
// logic must check this is zero in addition to LastActivity — a TUI sitting
// open without making calls still holds a connection and must keep the
// daemon alive.
func (s *Server) ActiveConns() int {
	return int(atomic.LoadInt64(&s.activeConns))
}

// SetAuthToken installs the shared-secret token clients must present as a
// connection preamble. An empty token disables authentication (tests only —
// the daemon always sets one). Must be called before Serve.
func (s *Server) SetAuthToken(token string) { s.token = token }

// RegisterExtra registers an additional net/rpc service on this server under
// name. The daemon uses this to expose host-level services (checkpoints,
// sessions, knowledge graph) next to the core store service without the
// library package needing to know about them. Must be called before Serve.
func (s *Server) RegisterExtra(name string, rcvr any) {
	if s.extra == nil {
		s.extra = map[string]any{}
	}
	s.extra[name] = rcvr
}

// maxTokenLine bounds the auth preamble read: 64 hex chars + newline slack.
const maxTokenLine = 256

// authenticate reads the token preamble (a single line) from conn and
// compares it in constant time. The read is deadline-bounded so a client
// that connects and sends nothing cannot pin a goroutine forever.
func (s *Server) authenticate(conn net.Conn) bool {
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		return false
	}
	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()

	line := make([]byte, 0, len(s.token)+1)
	buf := [1]byte{}
	for len(line) < maxTokenLine {
		n, err := conn.Read(buf[:])
		if err != nil {
			return false
		}
		if n == 0 {
			continue
		}
		if buf[0] == '\n' {
			return subtle.ConstantTimeCompare(line, []byte(s.token)) == 1
		}
		line = append(line, buf[0])
	}
	return false
}

// Serve registers the service on a fresh net/rpc.Server, accepts connections
// from listener until Stop is called or listener errors out, and returns
// the first non-nil error encountered.
//
// Serve blocks; run it in its own goroutine.
func (s *Server) Serve(listener net.Listener) error {
	// Count the accept loop as well. Stop must wait for a connection returned
	// by Accept even if shutdown won the race to admit it.
	s.connsMu.Lock()
	select {
	case <-s.stop:
		s.connsMu.Unlock()
		_ = listener.Close()
		return nil
	default:
	}
	s.wg.Add(1)
	s.listener = listener
	s.connsMu.Unlock()
	defer func() {
		s.wg.Done()
		s.wg.Wait()
	}()

	rpcSrv := rpc.NewServer()
	if err := rpcSrv.RegisterName(ServiceName, s); err != nil {
		return fmt.Errorf("rpc.RegisterName: %w", err)
	}
	for name, rcvr := range s.extra {
		if err := rpcSrv.RegisterName(name, rcvr); err != nil {
			return fmt.Errorf("rpc.RegisterName %s: %w", name, err)
		}
	}

	for {
		conn, err := listener.Accept()
		if err != nil {
			select {
			case <-s.stop:
				// Graceful shutdown — listener was closed by Stop.
				return nil
			default:
			}
			// Surfaceable error.
			s.listenErr.Store(err)
			return err
		}

		if !s.admitConn(conn) {
			_ = conn.Close()
			return nil
		}
		go func(c net.Conn) {
			defer s.untrackConn(c)
			defer func() { _ = c.Close() }()

			if s.token != "" && !s.authenticate(c) {
				return // wrong or missing token: drop before any dispatch
			}

			atomic.AddInt64(&s.activeConns, 1)
			defer func() {
				atomic.AddInt64(&s.activeConns, -1)
				// Idle countdown starts when the last client leaves, not at
				// its last RPC — otherwise a long-lived quiet client could
				// outlive the timeout and get its daemon killed under it.
				s.touch()
			}()

			rpcSrv.ServeCodec(jsonrpc.NewServerCodec(c))
		}(conn)
	}
}

// Stop closes the listener and all admitted connections, including those
// authenticating, then waits for the accept loop and handlers to finish.
// In-flight calls already dispatched to the backend complete. Safe to repeat.
func (s *Server) Stop() {
	s.stopOnce.Do(func() {
		s.connsMu.Lock()
		close(s.stop)
		listener, conns := s.listener, s.conns
		s.conns = nil // Stop owns this map. Subsequent admissions are closed.
		s.connsMu.Unlock()

		s.cancelInspections()
		if listener != nil {
			_ = listener.Close()
		}
		for c := range conns {
			_ = c.Close()
		}
	})
	s.wg.Wait()
}

// --- RPC method handlers ---
//
// Each handler matches net/rpc's required signature:
//   func (s *Server) Method(req *Req, resp *Resp) error
//
// On error, we return the error to net/rpc which wraps and ships its
// .Error() string to the client. There are no sentinel errors in
// pkg/memory at this point, so plain string round-trip is sufficient.
// When PR #7 lands ErrStoreReadOnly, this is the place to add a kind
// prefix (e.g. "[read_only] ...") and a client-side mapper.

// Put handles a remote AdvancedStore.Put.
func (s *Server) Put(req *PutRequest, resp *PutResponse) error {
	defer s.touch()
	return s.backend.Put(context.Background(), req.AgentID, req.Text)
}

// PutReturningFact handles an identity-preserving write when supported.
func (s *Server) PutReturningFact(req *PutReturningFactRequest, resp *PutReturningFactResponse) error {
	defer s.touch()
	writer, ok := s.backend.(returningFactWriter)
	if !ok {
		return errors.New("rpc: backend does not expose PutReturningFact")
	}
	fact, err := writer.PutReturningFact(context.Background(), req.AgentID, req.Text)
	if err != nil {
		return err
	}
	resp.Fact = fact
	return nil
}

// PutShared handles a remote AdvancedStore.PutShared.
func (s *Server) PutShared(req *PutSharedRequest, resp *PutSharedResponse) error {
	defer s.touch()
	return s.backend.PutShared(context.Background(), req.Text)
}

// Recall handles a remote AdvancedStore.Recall.
func (s *Server) Recall(req *RecallRequest, resp *RecallResponse) error {
	defer s.touch()
	if recaller, ok := s.backend.(ConfidenceRecaller); ok && s.hasConfidenceCapability(ConfidenceRecallV1) && !s.rawLegacyEmptyTopK(req.TopK) {
		result, err := recaller.RecallWithOptions(context.Background(), req.AgentID, req.Query, req.TopK, legacyRecallOptions())
		resp.Facts, resp.VectorFallback = result.Facts, vectorFallbackOf(result.Retrieval)
		return err
	}
	facts, err := s.backend.Recall(context.Background(), req.AgentID, req.Query, req.TopK)
	if err != nil {
		return err
	}
	resp.Facts = facts
	return nil
}

// RecallShared handles a remote AdvancedStore.RecallShared.
func (s *Server) RecallShared(req *RecallSharedRequest, resp *RecallSharedResponse) error {
	defer s.touch()
	if recaller, ok := s.backend.(ConfidenceRecaller); ok && s.hasConfidenceCapability(ConfidenceRecallV1) && !s.rawLegacyEmptyTopK(req.TopK) {
		result, err := recaller.RecallWithOptions(context.Background(), memory.SharedAgentID, req.Query, req.TopK, legacyRecallOptions())
		resp.Facts, resp.VectorFallback = result.Facts, vectorFallbackOf(result.Retrieval)
		return err
	}
	facts, err := s.backend.RecallShared(context.Background(), req.Query, req.TopK)
	if err != nil {
		return err
	}
	resp.Facts = facts
	return nil
}

// RecallDetailed handles a remote Store.RecallDetailed: the Recall ranking
// plus the weak-match vocabulary block.
func (s *Server) RecallDetailed(req *RecallDetailedRequest, resp *RecallDetailedResponse) error {
	defer s.touch()
	if recaller, ok := s.backend.(ConfidenceRecaller); ok && s.hasConfidenceCapability(ConfidenceRecallV1) && !s.rawLegacyEmptyTopK(req.TopK) {
		result, err := recaller.RecallWithOptions(context.Background(), req.AgentID, req.Query, req.TopK, legacyRecallOptions())
		resp.Facts, resp.Feedback, resp.VectorFallback = result.Facts, result.Feedback, vectorFallbackOf(result.Retrieval)
		return err
	}
	texts, feedback, err := s.backend.RecallDetailed(context.Background(), req.AgentID, req.Query, req.TopK)
	if err != nil {
		return err
	}
	resp.Facts = texts
	resp.Feedback = feedback
	return nil
}

// PutAlias handles a remote PutAlias: teach the store's vocabulary.
func (s *Server) PutAlias(req *PutAliasRequest, resp *PutAliasResponse) error {
	defer s.touch()
	fact, err := s.backend.PutAlias(context.Background(), req.AgentID, req.Term, req.Equivalents)
	if err != nil {
		return err
	}
	resp.Fact = fact
	return nil
}

// RecallAll handles a remote Store.RecallAll (agent + shared merged).
func (s *Server) RecallAll(req *RecallAllRequest, resp *RecallAllResponse) error {
	defer s.touch()
	if recaller, ok := s.backend.(ConfidenceRecaller); ok && s.hasConfidenceCapability(ConfidenceRecallV1) && !s.rawLegacyEmptyTopK(req.TopK) {
		result, err := recaller.RecallAllWithOptions(context.Background(), req.AgentID, req.Query, req.TopK, legacyRecallOptions())
		resp.Facts, resp.VectorFallback = result.Facts, vectorFallbackOf(result.Retrieval)
		return err
	}
	facts, err := s.backend.RecallAll(context.Background(), req.AgentID, req.Query, req.TopK)
	if err != nil {
		return err
	}
	resp.Facts = facts
	return nil
}

// RecallExplain handles a remote Store.RecallExplain: the Recall ranking with
// per-fact receipts.
func (s *Server) RecallExplain(req *RecallExplainRequest, resp *RecallExplainResponse) error {
	defer s.touch()
	if recaller, ok := s.backend.(ConfidenceRecaller); ok && s.hasConfidenceCapability(ConfidenceRecallV1) && !s.rawLegacyEmptyTopK(req.TopK) {
		result, err := recaller.RecallExplainWithOptions(context.Background(), req.AgentID, req.Query, req.TopK, legacyRecallOptions())
		for i := range result.Receipts {
			result.Receipts[i].Ranking = nil
		}
		resp.Receipts = result.Receipts
		return err
	}
	receipts, err := s.backend.RecallExplain(context.Background(), req.AgentID, req.Query, req.TopK)
	if err != nil {
		return err
	}
	resp.Receipts = receipts
	return nil
}

// List handles a remote AdvancedStore.List.
func (s *Server) List(req *ListRequest, resp *ListResponse) error {
	defer s.touch()
	facts, err := s.backend.List(req.AgentID)
	if err != nil {
		return err
	}
	resp.Facts = facts
	return nil
}

// ListAgents handles a remote AdvancedStore.ListAgents.
func (s *Server) ListAgents(req *ListAgentsRequest, resp *ListAgentsResponse) error {
	defer s.touch()
	ids, err := s.backend.ListAgents()
	if err != nil {
		return err
	}
	resp.AgentIDs = ids
	return nil
}

// Stats handles a remote AdvancedStore.Stats.
func (s *Server) Stats(req *StatsRequest, resp *StatsResponse) error {
	defer s.touch()
	stats, err := s.backend.Stats(req.AgentID)
	if err != nil {
		return err
	}
	resp.Stats = stats
	return nil
}

// Delete handles a remote AdvancedStore.Delete.
func (s *Server) Delete(req *DeleteRequest, resp *DeleteResponse) error {
	defer s.touch()
	return s.backend.Delete(req.AgentID, req.FactID)
}

// UpdateFact handles a remote AdvancedStore.UpdateFact.
func (s *Server) UpdateFact(req *UpdateFactRequest, resp *UpdateFactResponse) error {
	defer s.touch()
	return s.backend.UpdateFact(req.AgentID, req.Fact)
}

// UpdateFactWithLineage applies the versioned full-update contract.
func (s *Server) UpdateFactWithLineage(req *UpdateFactRequest, resp *UpdateFactWithLineageResponse) error {
	defer s.touch()
	if s.lineageBackend() == nil {
		return ErrLineageUnsupported
	}
	if err := s.backend.UpdateFact(req.AgentID, req.Fact); err != nil {
		resp.Error, resp.ErrorCode = err.Error(), revisionErrorCode(err)
	}
	return nil
}

// Consolidate handles a remote consolidation request, applying the
// daemon-side consolidation policy.
func (s *Server) Consolidate(req *ConsolidateRequest, resp *ConsolidateResponse) error {
	defer s.touch()
	if s.consolidateCfg == nil {
		return errors.New("consolidation not configured on server")
	}
	return s.backend.Consolidate(context.Background(), req.AgentID, s.consolidateCfg)
}

// PendingVectorCount handles a remote AdvancedStore.PendingVectorCount.
func (s *Server) PendingVectorCount(req *PendingVectorCountRequest, resp *PendingVectorCountResponse) error {
	defer s.touch()
	resp.Count = s.backend.PendingVectorCount()
	return nil
}

func (s *Server) maintenanceOnly() bool {
	if store, ok := s.backend.(*memory.Store); ok {
		return store != nil
	}
	custom, optedIn := s.backend.(interface{ MaintenanceOnly() bool })
	return optedIn && !isNilValue(custom) && custom.MaintenanceOnly()
}

// SetDaemonConfig enables configuration reporting. Call it before Serve.
// The callback must be safe for concurrent calls and return only values
// suitable for the wire. Each Ping refreshes store-specific fingerprints.
func (s *Server) SetDaemonConfig(startedBy string, entries func() []ConfigEntry) {
	s.startedBy = startedBy
	s.daemonConfig = entries
}

// Ping handles a liveness probe. Touches activity so a heartbeat keeps
// the daemon alive — useful for long-idle TUIs that just want the
// dashboard refreshed without making writes.
func (s *Server) Ping(req *PingRequest, resp *PingResponse) error {
	defer s.touch()
	*resp = PingResponse{Protocol: Protocol, Capabilities: s.confidenceCapabilities()}
	resp.Capabilities = append(resp.Capabilities, s.inspectionCapabilities()...)
	if s.daemonConfig != nil {
		resp.Capabilities = append(resp.Capabilities, DaemonConfigV1)
		resp.Config = slices.Clone(s.daemonConfig())
		resp.StartedBy = s.startedBy
	}
	if p, ok := s.backend.(nativeVectorIndexReporter); ok && p.NativeVectorIndexInMemory() {
		resp.Capabilities = append(resp.Capabilities, NativeVectorIndexV1)
	}
	review := s.reviewBackend() != nil
	lineage := s.lineageBackend() != nil
	if review {
		resp.Capabilities = append(resp.Capabilities, ReviewJournalV1)
	}
	if lineage {
		resp.Capabilities = append(resp.Capabilities, AuthoritativeLineageV1, LineageSubjectArchiveV1)
	}
	if (review || lineage) && !slices.Contains(resp.Capabilities, InspectionContextV1) {
		resp.Capabilities = append(resp.Capabilities, InspectionContextV1)
	}
	if s.maintenanceOnly() {
		resp.Capabilities = append(resp.Capabilities, MaintenanceOnlyV1)
		if _, ok := s.backend.(returningFactWriter); ok {
			resp.Capabilities = append(resp.Capabilities, FactIdentityV1)
		}
	}
	if s.supportsConsolidationReporting() {
		resp.Capabilities = append(resp.Capabilities, ConsolidationReportV1)
	}
	if _, ok := s.scopedBatchRecaller(); ok {
		resp.Capabilities = append(resp.Capabilities, ScopedBatchRecallV1)
	}
	if _, ok := s.utilityStore(); ok {
		resp.Capabilities = append(resp.Capabilities, UtilityV1)
		if !slices.Contains(resp.Capabilities, InspectionContextV1) {
			resp.Capabilities = append(resp.Capabilities, InspectionContextV1)
		}
	}
	if s.citationBackend() != nil {
		resp.Capabilities = append(resp.Capabilities, CitationEvidenceV1)
		if !slices.Contains(resp.Capabilities, InspectionContextV1) {
			resp.Capabilities = append(resp.Capabilities, InspectionContextV1)
		}
	}
	if s.subjectBackend() != nil {
		resp.Capabilities = append(resp.Capabilities, SubjectHeadsV1)
		if !slices.Contains(resp.Capabilities, InspectionContextV1) {
			resp.Capabilities = append(resp.Capabilities, InspectionContextV1)
		}
	}
	if _, ok := s.backend.(subjectIssueCatalog); ok {
		resp.Capabilities = append(resp.Capabilities, SubjectIssuesV1)
		if !slices.Contains(resp.Capabilities, InspectionContextV1) {
			resp.Capabilities = append(resp.Capabilities, InspectionContextV1)
		}
	}
	weight := memory.DefaultConfidenceWeight
	if provider, ok := s.backend.(DefaultConfidenceProvider); ok {
		weight = provider.DefaultConfidenceWeight()
	}
	resp.DefaultConfidenceWeight = &weight
	return nil
}

// errIsClosedConn returns true if err means "the other side closed cleanly".
// Useful when distinguishing legitimate disconnects from real errors.
func errIsClosedConn(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) {
		return true
	}
	if errors.Is(err, net.ErrClosed) {
		return true
	}
	return false
}
