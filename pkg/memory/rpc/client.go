package rpc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/rpc"
	"net/rpc/jsonrpc"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/angelnicolasc/graymatter/pkg/memory"
)

// Client is a thin wrapper around a net/rpc client that speaks the
// GrayMatter RPC service.
//
// Methods mirror Backend (which itself mirrors the in-process
// AdvancedStore minus DB() and the ConsolidateConfig argument). All
// methods are safe for concurrent use — net/rpc serialises requests on
// a single connection, so callers do not need to add their own locking.
//
// Construct with Dial; release with Close.
type Client struct {
	rpc                       *rpc.Client
	conn                      net.Conn
	addr                      string
	callTimeout               time.Duration
	closeMu                   sync.Mutex
	closed                    bool
	capMu                     sync.Mutex
	capKnown                  bool
	capabilities              map[string]bool
	daemonConfig              []ConfigEntry
	startedBy                 string
	defaultConfidenceWeight   float64
	defaultConfidenceOverride bool
	inspectionOnce            sync.Once
	inspectionSendSlots       chan struct{}
	inspectionCancelSlots     chan struct{}
	owned                     bool
	reportStarted             atomic.Bool
}

// DialOptions tunes how Dial finds and connects to a daemon.
type DialOptions struct {
	// DataDir locates the daemon's discovery file (graymatter.addr).
	// The default is ".graymatter".
	DataDir string

	// DialTimeout caps how long a single dial attempt may block.
	// Defaults to 2 seconds.
	DialTimeout time.Duration

	// CallTimeout bounds each RPC round-trip. A hung daemon otherwise
	// blocks net/rpc forever and with it every one-shot CLI command.
	// Defaults to 30 seconds. Consolidate uses an independent, longer
	// bound for maintenance over larger stores.
	CallTimeout time.Duration

	// PingOnDial, if true, sends a Ping RPC after connecting and verifies
	// the server protocol matches Protocol. Defaults to true; turn off
	// only for tests against a server you trust unconditionally.
	PingOnDial bool
	// DefaultConfidenceWeight overrides the negotiated product policy. A
	// positive override requires confidence capabilities even with no flags.
	DefaultConfidenceWeight *float64
}

// consolidateTimeout bounds maintenance calls over larger stores.
const consolidateTimeout = 5 * time.Minute

// ErrCallTimeout means an in-flight request exceeded its response deadline.
// For mutations the server may still have committed; this is not a safe retry.
var ErrCallTimeout = errors.New("rpc call timed out")

// Dial opens a connection to a running daemon at dataDir, presenting the
// auth token recorded in the discovery file.
//
// Dial does NOT spawn the daemon if none is running — that is the job of
// higher-level callers. Dial returns net.ErrClosed-shaped errors if the
// discovery file is missing or the listener refuses connections, so
// spawn-on-connect logic can errors.Is for that case.
func Dial(opts DialOptions) (*Client, error) {
	if err := setDialDefaults(&opts); err != nil {
		return nil, err
	}

	addr, token, err := readDiscovery(opts.DataDir)
	if err != nil {
		return nil, fmt.Errorf("rpc: read discovery: %w", err)
	}

	conn, err := dialAddr(addr, opts.DialTimeout)
	if err != nil {
		return nil, fmt.Errorf("rpc: dial %s: %w", addr, err)
	}

	// Token preamble: one line before the JSON-RPC stream starts. The
	// server drops the connection silently on mismatch — the subsequent
	// Ping surfaces that as a useful error.
	if token != "" {
		if err := conn.SetWriteDeadline(time.Now().Add(opts.DialTimeout)); err == nil {
			_, _ = conn.Write([]byte(token + "\n"))
			_ = conn.SetWriteDeadline(time.Time{})
		}
	}

	c := newClient(conn, addr, opts)
	if opts.PingOnDial {
		if err := c.Ping(); err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("rpc: ping after dial: %w", err)
		}
	}
	return c, nil
}

func setDialDefaults(opts *DialOptions) error {
	if opts.DefaultConfidenceWeight != nil {
		if err := (memory.RecallOptions{ConfidenceWeight: opts.DefaultConfidenceWeight}).Validate(); err != nil {
			return err
		}
	}
	if opts.DataDir == "" {
		opts.DataDir = ".graymatter"
	}
	if opts.DialTimeout == 0 {
		opts.DialTimeout = 2 * time.Second
	}
	if opts.CallTimeout == 0 {
		opts.CallTimeout = 30 * time.Second
	}
	return nil
}

func newClient(conn net.Conn, addr string, opts DialOptions) *Client {
	c := &Client{
		rpc:                     rpc.NewClientWithCodec(jsonrpc.NewClientCodec(conn)),
		conn:                    conn,
		addr:                    addr,
		callTimeout:             opts.CallTimeout,
		defaultConfidenceWeight: memory.DefaultConfidenceWeight,
	}
	if opts.DefaultConfidenceWeight != nil {
		c.defaultConfidenceWeight = *opts.DefaultConfidenceWeight
		c.defaultConfidenceOverride = true
	}
	return c
}

// Close releases the underlying connection. Safe to call multiple times.
func (c *Client) Close() error {
	c.closeMu.Lock()
	defer c.closeMu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	return c.rpc.Close()
}

// Addr returns the discovery address this client connected to. Useful
// for logs and tests.
func (c *Client) Addr() string { return c.addr }

// call invokes a core-service method with the default timeout.
func (c *Client) call(method string, req, resp any) error {
	return c.CallService(ServiceName, method, req, resp, c.callTimeout)
}

// CallService invokes service.method with an explicit timeout. It exists so
// the daemon's host-level services (registered via Server.RegisterExtra) can
// reuse this client and its connection rather than maintaining a second one.
//
// net/rpc cannot cancel an in-flight call, so on timeout the connection is
// closed — which fails all pending calls — and the client must be re-dialed.
// A poisoned connection is strictly worse than a dropped one.
func (c *Client) CallService(service, method string, req, resp any, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = c.callTimeout
	}
	done := c.rpc.Go(service+"."+method, req, resp, make(chan *rpc.Call, 1)).Done

	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case call := <-done:
		return call.Error
	case <-t.C:
		_ = c.Close()
		return fmt.Errorf("%w: %s.%s after %s (connection closed)", ErrCallTimeout, service, method, timeout)
	}
}

// Ping verifies the server is reachable and protocol-compatible.
// Returns nil on success.
func (c *Client) Ping() error {
	var resp PingResponse
	if err := c.call("Ping", &PingRequest{}, &resp); err != nil {
		return err
	}
	return c.acceptPing(resp)
}

func (c *Client) acceptPing(resp PingResponse) error {
	if resp.Protocol != Protocol {
		return fmt.Errorf("rpc: protocol mismatch: server=%q client=%q", resp.Protocol, Protocol)
	}
	if resp.DefaultConfidenceWeight != nil {
		if err := (memory.RecallOptions{ConfidenceWeight: resp.DefaultConfidenceWeight}).Validate(); err != nil {
			c.capMu.Lock()
			c.capKnown = false
			c.capMu.Unlock()
			return fmt.Errorf("rpc: invalid daemon default policy: %w", err)
		}
	}
	c.capMu.Lock()
	c.capabilities = make(map[string]bool, len(resp.Capabilities))
	for _, capability := range resp.Capabilities {
		c.capabilities[capability] = true
	}
	c.capKnown = true
	c.daemonConfig, c.startedBy = nil, ""
	if c.capabilities[DaemonConfigV1] {
		c.daemonConfig = slices.Clone(resp.Config)
		c.startedBy = resp.StartedBy
	}
	if !c.defaultConfidenceOverride {
		c.defaultConfidenceWeight = memory.DefaultConfidenceWeight
		if resp.DefaultConfidenceWeight != nil {
			c.defaultConfidenceWeight = *resp.DefaultConfidenceWeight
		}
	}
	c.capMu.Unlock()
	return nil
}

// DaemonConfig returns a copy of the configuration and origin reported by
// the last successful Ping. It never makes an RPC call.
func (c *Client) DaemonConfig() (entries []ConfigEntry, startedBy string, supported bool) {
	c.capMu.Lock()
	defer c.capMu.Unlock()
	if !c.capKnown || !c.capabilities[DaemonConfigV1] {
		return nil, "", false
	}
	return slices.Clone(c.daemonConfig), c.startedBy, true
}

// OlderDaemon reports that the daemon on this connection answered a Ping
// without NativeVectorIndexV1: it is from a version that still serves recall
// from vectors/ and should be restarted. False until a Ping has been answered.
func (c *Client) OlderDaemon() bool {
	supported, known := c.Capability(NativeVectorIndexV1)
	return known && !supported
}

// Capability reports whether the peer advertised name in its last successful
// Ping and whether a capability response has been received on this connection.
func (c *Client) Capability(name string) (supported, known bool) {
	c.capMu.Lock()
	defer c.capMu.Unlock()
	return c.capabilities[name], c.capKnown
}

// ErrMaintenancePolicyUnsupported means the daemon cannot confirm that its
// write-triggered and explicit maintenance runs without generative compaction.
var ErrMaintenancePolicyUnsupported = errors.New("daemon maintenance policy is unverified. Update and restart the daemon")

func (c *Client) requireMaintenanceOnly(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, known := c.Capability(MaintenanceOnlyV1); !known {
		if err := c.Ping(); err != nil {
			return err
		}
	}
	if supported, known := c.Capability(MaintenanceOnlyV1); !known || !supported {
		return ErrMaintenancePolicyUnsupported
	}
	return ctx.Err()
}

// --- typed methods mirroring Backend ---

// Put writes a fact for agentID.
//
// The ctx argument is currently retained for API symmetry; net/rpc does
// not propagate cancellation across the wire, so a cancelled ctx will
// not interrupt an in-flight server-side call. This is acceptable for
// foundation-mode because individual operations complete in <50 ms;
// a future revision may add per-call deadline forwarding.
func (c *Client) Put(ctx context.Context, agentID, text string) error {
	if err := c.requireMaintenanceOnly(ctx); err != nil {
		return err
	}
	return c.call("Put", &PutRequest{AgentID: agentID, Text: text}, &PutResponse{})
}

// PutReturningFact writes a fact and returns the exact value committed remotely.
func (c *Client) PutReturningFact(ctx context.Context, agentID, text string) (memory.Fact, error) {
	if err := c.requireMaintenanceOnly(ctx); err != nil {
		return memory.Fact{}, err
	}
	var resp PutReturningFactResponse
	if err := c.call("PutReturningFact", &PutReturningFactRequest{AgentID: agentID, Text: text}, &resp); err != nil {
		return memory.Fact{}, err
	}
	return resp.Fact, nil
}

// PutShared writes a fact to the __shared__ namespace.
func (c *Client) PutShared(ctx context.Context, text string) error {
	return c.call("PutShared", &PutSharedRequest{Text: text}, &PutSharedResponse{})
}

// Recall returns the top-k most relevant facts for agentID given query.
func (c *Client) Recall(ctx context.Context, agentID, query string, topK int) ([]string, error) {
	var resp RecallResponse
	if err := c.call("Recall", &RecallRequest{AgentID: agentID, Query: query, TopK: topK}, &resp); err != nil {
		return nil, err
	}
	return resp.Facts, nil
}

// RecallShared returns the top-k most relevant shared facts for query.
func (c *Client) RecallShared(ctx context.Context, query string, topK int) ([]string, error) {
	facts, _, err := c.RecallSharedVectorFallback(ctx, query, topK)
	return facts, err
}

// RecallSharedVectorFallback is RecallShared that also returns the vector
// degradation of the recall; empty from an older daemon.
func (c *Client) RecallSharedVectorFallback(ctx context.Context, query string, topK int) ([]string, string, error) {
	var resp RecallSharedResponse
	if err := c.call("RecallShared", &RecallSharedRequest{Query: query, TopK: topK}, &resp); err != nil {
		return nil, "", err
	}
	return resp.Facts, resp.VectorFallback, nil
}

// RecallDetailed runs the Recall ranking server-side and additionally returns
// the weak-match vocabulary block (empty when the match is strong). The facts
// are identical to Recall's.
func (c *Client) RecallDetailed(ctx context.Context, agentID, query string, topK int) ([]string, string, error) {
	facts, feedback, _, err := c.RecallDetailedVectorFallback(ctx, agentID, query, topK)
	return facts, feedback, err
}

// RecallDetailedVectorFallback is RecallDetailed that also returns the vector
// degradation of the recall; empty from an older daemon.
func (c *Client) RecallDetailedVectorFallback(ctx context.Context, agentID, query string, topK int) ([]string, string, string, error) {
	var resp RecallDetailedResponse
	if err := c.call("RecallDetailed", &RecallDetailedRequest{AgentID: agentID, Query: query, TopK: topK}, &resp); err != nil {
		return nil, "", "", err
	}
	return resp.Facts, resp.Feedback, resp.VectorFallback, nil
}

// PutAlias teaches the server-side store's vocabulary: term ≡ equivalents.
// Returns the alias fact that landed.
func (c *Client) PutAlias(ctx context.Context, agentID, term string, equivalents []string) (memory.Fact, error) {
	var resp PutAliasResponse
	if err := c.call("PutAlias", &PutAliasRequest{AgentID: agentID, Term: term, Equivalents: equivalents}, &resp); err != nil {
		return memory.Fact{}, err
	}
	return resp.Fact, nil
}

// RecallAll returns the merged agent + shared facts for query. TopK<=0 uses
// the daemon's configured default.
func (c *Client) RecallAll(ctx context.Context, agentID, query string, topK int) ([]string, error) {
	facts, _, err := c.RecallAllVectorFallback(ctx, agentID, query, topK)
	return facts, err
}

// RecallAllVectorFallback is RecallAll that also returns the most severe
// vector degradation of the two namespaces; empty from an older daemon.
func (c *Client) RecallAllVectorFallback(ctx context.Context, agentID, query string, topK int) ([]string, string, error) {
	var resp RecallAllResponse
	if err := c.call("RecallAll", &RecallAllRequest{AgentID: agentID, Query: query, TopK: topK}, &resp); err != nil {
		return nil, "", err
	}
	return resp.Facts, resp.VectorFallback, nil
}

// RecallExplain runs the Recall ranking server-side and returns one receipt
// per fact instead of the bare texts. TopK<=0 uses the daemon's configured
// default, exactly like Recall.
func (c *Client) RecallExplain(ctx context.Context, agentID, query string, topK int) ([]memory.RecallReceipt, error) {
	var resp RecallExplainResponse
	if err := c.call("RecallExplain", &RecallExplainRequest{AgentID: agentID, Query: query, TopK: topK}, &resp); err != nil {
		return nil, err
	}
	return resp.Receipts, nil
}

// List returns every fact for agentID, newest first.
func (c *Client) List(agentID string) ([]memory.Fact, error) {
	var resp ListResponse
	if err := c.call("List", &ListRequest{AgentID: agentID}, &resp); err != nil {
		return nil, err
	}
	return resp.Facts, nil
}

// ListAgents returns every known agent ID.
func (c *Client) ListAgents() ([]string, error) {
	var resp ListAgentsResponse
	if err := c.call("ListAgents", &ListAgentsRequest{}, &resp); err != nil {
		return nil, err
	}
	return resp.AgentIDs, nil
}

// Stats returns aggregate fact statistics for agentID.
func (c *Client) Stats(agentID string) (memory.MemoryStats, error) {
	var resp StatsResponse
	if err := c.call("Stats", &StatsRequest{AgentID: agentID}, &resp); err != nil {
		return memory.MemoryStats{}, err
	}
	return resp.Stats, nil
}

// Delete removes a fact by ID.
func (c *Client) Delete(agentID, factID string) error {
	return c.call("Delete", &DeleteRequest{AgentID: agentID, FactID: factID}, &DeleteResponse{})
}

// UpdateFact persists a modified fact.
func (c *Client) UpdateFact(agentID string, f memory.Fact) error {
	ctx, cancel := c.inspectionContext(context.Background())
	defer cancel()
	if err := c.requireLineage(ctx); err != nil {
		return err
	}
	req := &UpdateFactRequest{AgentID: agentID, Fact: f}
	var resp UpdateFactWithLineageResponse
	if err := c.call("UpdateFactWithLineage", req, &resp); err != nil {
		return lineageRPCError(err)
	}
	if resp.Error != "" {
		return revisionError(resp.ErrorCode, resp.Error)
	}
	return nil
}

// Consolidate triggers server-side maintenance under the daemon's policy.
func (c *Client) Consolidate(ctx context.Context, agentID string) error {
	if err := c.requireMaintenanceOnly(ctx); err != nil {
		return err
	}
	err := c.CallService(ServiceName, "Consolidate", &ConsolidateRequest{AgentID: agentID}, &ConsolidateResponse{}, consolidateTimeout)
	var serverErr rpc.ServerError
	if err != nil && !errors.As(err, &serverErr) {
		// Only a response from the daemon can acknowledge this maintenance pass.
		return fmt.Errorf("%w: %w", memory.ErrMutationOutcomeUnknown, err)
	}
	return err
}

// PendingVectorCount returns the number of facts waiting to be re-indexed.
func (c *Client) PendingVectorCount() (int, error) {
	var resp PendingVectorCountResponse
	if err := c.call("PendingVectorCount", &PendingVectorCountRequest{}, &resp); err != nil {
		return 0, err
	}
	return resp.Count, nil
}
