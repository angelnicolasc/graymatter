package daemon

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	graymatter "github.com/angelnicolasc/graymatter"
	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/audit"
	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/harness"
	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/kg"
	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/session"
	"github.com/angelnicolasc/graymatter/pkg/memory"
	"github.com/angelnicolasc/graymatter/pkg/memory/rpc"
)

// Client is a connection to the daemon: the embedded rpc.Client provides the
// core store surface (Put/Recall/List/Stats/...), and the typed methods here
// cover the host-level service (checkpoints, sessions, KG, audit, tokens).
type Client struct {
	*rpc.Client
	dataDir string
}

const hostCallTimeout = 30 * time.Second

// connectBudget bounds the total dial+spawn+retry sequence. Daemon cold
// start is dominated by bbolt open + listen — well under a second on local
// disks — so this is generous headroom, not expected latency.
const connectBudget = 10 * time.Second

// Connect dials the daemon for dataDir, starting it when appropriate.
func Connect(dataDir string) (*Client, error) {
	return ConnectWithIntent(context.Background(), dataDir, OpenIntent{})
}

// ConnectWithIntent opens a shared RPC connection with an explicit initial intent.
func ConnectWithIntent(ctx context.Context, dir string, intent OpenIntent) (*Client, error) {
	return connectOpening(ctx, dir, intent, false)
}

// ConnectContext obtains a dedicated connection for a reporting operation.
func ConnectContext(ctx context.Context, dataDir string) (*Client, error) {
	return ConnectContextWithIntent(ctx, dataDir, OpenIntent{})
}
func ConnectContextWithIntent(ctx context.Context, dir string, intent OpenIntent) (*Client, error) {
	return connectOpening(ctx, dir, intent, true)
}
func connectOpening(ctx context.Context, dir string, intent OpenIntent, dedicated bool) (*Client, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg := graymatter.DefaultConfig()
	if err := ValidateEmbedding(cfg); err != nil {
		return nil, err
	}
	w, err := newOpenWait(dir, openConnect, intent, dedicated)
	if err != nil {
		return nil, err
	}
	c, _, err := w.run(ctx)
	if err != nil {
		return nil, err
	}
	// A live but incompatible daemon is not a failed dial. Never spawn
	// another one or pass a request to this connection.
	if err := c.checkPing(ctx, cfg); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

// ConnectNoSpawn only tries the published RPC endpoint.
func ConnectNoSpawn(dataDir string) (*Client, error) {
	absDir, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("daemon: resolve data dir: %w", err)
	}
	c, err := rpc.Dial(rpc.DialOptions{DataDir: absDir, PingOnDial: true})
	if err != nil {
		return nil, fmt.Errorf("daemon not reachable at %s: %w", absDir, err)
	}
	return &Client{Client: c, dataDir: absDir}, nil
}

// DataDir returns the absolute data directory this client is bound to.
func (c *Client) DataDir() string { return c.dataDir }

// resolveExecutable returns the path of the binary to spawn as the daemon.
// Overridable in tests so they can point at a freshly built graymatter
// binary instead of the test runner.
var resolveExecutable = os.Executable

var projectSeparators = regexp.MustCompile(`[^a-z0-9]+`)

// ProjectID derives the project label used by hooks and the daemon.
// Treat both slash styles alike regardless of the host platform.
func ProjectID(dir string) string {
	base := path.Base(strings.ReplaceAll(dir, "\\", "/"))
	id := strings.Trim(projectSeparators.ReplaceAllString(strings.ToLower(base), "-"), "-")
	if id == "" {
		return "project"
	}
	return id
}

func daemonArgs(absDir, startedBy string, policy PausePolicy) []string {
	if startedBy == "" {
		wd, err := os.Getwd()
		if err != nil {
			startedBy = "unknown"
		} else {
			startedBy = wd
		}
	}
	args := []string{"daemon", "run",
		"--dir", absDir,
		"--idle-exit", DefaultIdleExit.String(),
		"--started-by", ProjectID(startedBy),
		"--client-start",
	}
	if policy.Owner != "" {
		args = append(args, "--pause-owner", policy.Owner)
		if policy.ResumePaused {
			args = append(args, "--resume-paused")
		} else if family := providerFamily(policy.ExplicitFamily); family != "" {
			args = append(args, "--resume-family", family)
		}
	}
	return args
}

// spawnDaemonContext launches an independent daemon and reaps it when it exits.
func spawnDaemonContext(ctx context.Context, absDir, startedBy string, policy PausePolicy) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ValidateEmbedding(graymatter.DefaultConfig()); err != nil {
		return err
	}
	exe, err := resolveExecutable()
	if err != nil {
		return fmt.Errorf("locate own binary: %w", err)
	}
	if err := os.MkdirAll(absDir, 0o755); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	logFile, err := os.OpenFile(filepath.Join(absDir, "daemon.log"),
		os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open daemon.log: %w", err)
	}
	defer func() { _ = logFile.Close() }()

	cmd := exec.Command(exe, daemonArgs(absDir, startedBy, policy)...)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = detachSysProcAttr()

	if err := ctx.Err(); err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s daemon run: %w", exe, err)
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// daemonLogTail returns the last few lines of daemon.log formatted for
// appending to an error message, or "" if the log is unreadable.
func daemonLogTail(absDir string) string {
	data, err := os.ReadFile(filepath.Join(absDir, "daemon.log"))
	if err != nil || len(data) == 0 {
		return ""
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) > 6 {
		lines = lines[len(lines)-6:]
	}
	return "\ndaemon.log (tail):\n  " + strings.Join(lines, "\n  ")
}

// --- typed host-service methods ----------------------------------------------

func (c *Client) hostCall(method string, req, resp any) error {
	return c.CallService(HostServiceName, method, req, resp, hostCallTimeout)
}

// CheckpointSave persists cp on the daemon and returns it with ID assigned.
func (c *Client) CheckpointSave(cp session.Checkpoint) (session.Checkpoint, error) {
	var resp CheckpointSaveResponse
	if err := c.hostCall("CheckpointSave", &CheckpointSaveRequest{CP: cp}, &resp); err != nil {
		return session.Checkpoint{}, err
	}
	return resp.CP, nil
}

// CheckpointLoad retrieves one checkpoint by ID.
func (c *Client) CheckpointLoad(agentID, checkpointID string) (*session.Checkpoint, error) {
	var resp CheckpointLoadResponse
	if err := c.hostCall("CheckpointLoad", &CheckpointLoadRequest{AgentID: agentID, CheckpointID: checkpointID}, &resp); err != nil {
		return nil, err
	}
	return &resp.CP, nil
}

// CheckpointResume retrieves the most recent checkpoint for agentID.
func (c *Client) CheckpointResume(agentID string) (*session.Checkpoint, error) {
	var resp CheckpointResumeResponse
	if err := c.hostCall("CheckpointResume", &CheckpointResumeRequest{AgentID: agentID, ReportNotFound: true}, &resp); err != nil {
		return nil, err
	}
	if resp.NotFound {
		return nil, fmt.Errorf("%w for agent %q", session.ErrNoCheckpoint, agentID)
	}
	return &resp.CP, nil
}

// CheckpointList returns all checkpoints for agentID, newest first.
func (c *Client) CheckpointList(agentID string) ([]session.Checkpoint, error) {
	var resp CheckpointListResponse
	if err := c.hostCall("CheckpointList", &CheckpointListRequest{AgentID: agentID}, &resp); err != nil {
		return nil, err
	}
	return resp.CPs, nil
}

// SessionsList returns all harness session records, newest first.
func (c *Client) SessionsList() ([]harness.HarnessSession, error) {
	var resp SessionListResponse
	if err := c.hostCall("SessionList", &SessionListRequest{}, &resp); err != nil {
		return nil, err
	}
	return resp.Sessions, nil
}

// SessionSave persists a harness session record.
func (c *Client) SessionSave(hs harness.HarnessSession) error {
	return c.hostCall("SessionSave", &SessionSaveRequest{S: hs}, &SessionSaveResponse{})
}

// SessionKill terminates a running background session by ID.
func (c *Client) SessionKill(id string) error {
	return c.hostCall("SessionKill", &SessionKillRequest{ID: id}, &SessionKillResponse{})
}

// SessionResolve resolves "latest" (optionally per-agent) to a concrete ID.
func (c *Client) SessionResolve(agentID, sessionID string) (string, error) {
	var resp SessionResolveResponse
	if err := c.hostCall("SessionResolve", &SessionResolveRequest{AgentID: agentID, SessionID: sessionID}, &resp); err != nil {
		return "", err
	}
	return resp.ID, nil
}

// KGNodes returns every knowledge-graph node (empty when no graph exists).
func (c *Client) KGNodes() ([]kg.Node, error) {
	var resp KGNodesResponse
	if err := c.hostCall("KGNodes", &KGNodesRequest{}, &resp); err != nil {
		return nil, err
	}
	return resp.Nodes, nil
}

// KGEdges returns every knowledge-graph edge (empty when no graph exists).
func (c *Client) KGEdges() ([]kg.Edge, error) {
	var resp KGEdgesResponse
	if err := c.hostCall("KGEdges", &KGEdgesRequest{}, &resp); err != nil {
		return nil, err
	}
	return resp.Edges, nil
}

// KGInspect asks for provenance alongside the graph. Older daemons return
// only edges, so retain their analytics and leave provenance unavailable.
func (c *Client) KGInspect() (KGInspection, error) {
	var resp KGEdgesResponse
	if err := c.hostCall("KGEdges", &KGEdgesRequest{Inspect: true}, &resp); err != nil {
		return KGInspection{}, err
	}
	if resp.Inspection != nil {
		return *resp.Inspection, nil
	}
	nodes, err := c.KGNodes()
	if err != nil {
		return KGInspection{}, err
	}
	edges := make([]kg.EdgeInspection, 0, len(resp.Edges))
	for _, edge := range resp.Edges {
		edges = append(edges, kg.EdgeInspection{Edge: edge, PendingReason: "provenance_unavailable"})
	}
	return KGInspection{Nodes: nodes, Edges: edges}, nil
}

// KGReconcile applies an explicit proof without falling back to an edge link.
func (c *Client) KGReconcile(req *KGReconcileRequest) error {
	return c.hostCall("KGReconcile", req, &KGReconcileResponse{})
}

// KGLink creates an edge between two nodes on the daemon's graph.
func (c *Client) KGLink(from, to, relation string) error {
	return c.hostCall("KGLink", &KGLinkRequest{From: from, To: to, Relation: relation}, &KGLinkResponse{})
}

// KGUpsert inserts or updates a node on the daemon's graph.
func (c *Client) KGUpsert(id, label, entityType string) error {
	return c.hostCall("KGUpsert", &KGUpsertRequest{ID: id, Label: label, EntityType: entityType}, &KGUpsertResponse{})
}

// KGExportObsidian writes the daemon's graph entities and canvas into outDir.
func (c *Client) KGExportObsidian(outDir string) error {
	return c.hostCall("KGExportObsidian", &KGExportObsidianRequest{OutDir: outDir}, &KGExportObsidianResponse{})
}

// AuditWrite records an agent self-edit event.
func (c *Client) AuditWrite(e audit.Entry) error {
	return c.hostCall("AuditWrite", &AuditWriteRequest{E: e}, &AuditWriteResponse{})
}

// TokenRecord adds token usage to the daemon's pre-aggregated ledger.
func (c *Client) TokenRecord(agent, model string, input, output, cacheRead, cacheWrite uint64) error {
	return c.hostCall("TokenRecord", &TokenRecordRequest{
		Agent: agent, Model: model,
		Input: input, Output: output, CacheRead: cacheRead, CacheWrite: cacheWrite,
	}, &TokenRecordResponse{})
}

// TokenSummary aggregates the token ledger over the trailing N days.
func (c *Client) TokenSummary(days int) (harness.TokenUsageSummary, error) {
	var resp TokenSummaryResponse
	if err := c.hostCall("TokenSummary", &TokenSummaryRequest{Days: days}, &resp); err != nil {
		return harness.TokenUsageSummary{}, err
	}
	return resp.S, nil
}

// Shutdown asks the daemon to stop gracefully.
func (c *Client) Shutdown() error {
	return c.CallService(HostServiceName, "Shutdown", &ShutdownRequest{}, &ShutdownResponse{}, 5*time.Second)
}

// StoreOverview fetches the per-agent fact aggregates for status screens in
// one round-trip.
func (c *Client) StoreOverview() (*StoreOverviewResponse, error) {
	var resp StoreOverviewResponse
	if err := c.hostCall("StoreOverview", &StoreOverviewRequest{}, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// KGState reports auto-population status and current graph size.
func (c *Client) KGState() (*KGStateResponse, error) {
	var resp KGStateResponse
	if err := c.hostCall("KGState", &KGStateRequest{}, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ErrMaintenancePolicyUnsupported is returned when the daemon cannot confirm safe maintenance.
var ErrMaintenancePolicyUnsupported = rpc.ErrMaintenancePolicyUnsupported

// MaintenanceMode reports the policy advertised on this connection.
// An empty mode means the daemon's policy has not been verified.
func (c *Client) MaintenanceMode() string {
	if supported, known := c.Client.Capability(rpc.MaintenanceOnlyV1); known && supported {
		return MaintenanceOnly
	}
	return ""
}

// Remember stores a fact through the daemon's normal write and maintenance path.
func (c *Client) Remember(ctx context.Context, agentID, text string) error {
	return c.Put(ctx, agentID, text)
}

// RecallDefault recalls with the daemon's configured TopK.
func (c *Client) RecallDefault(ctx context.Context, agentID, query string) ([]string, error) {
	return c.Recall(ctx, agentID, query, 0)
}

// RecallExplain runs the explain path server-side: the same ranking Recall
// performs, with one receipt per fact. TopK<=0 uses the daemon's configured
// default.
func (c *Client) RecallExplain(ctx context.Context, agentID, query string, topK int) ([]memory.RecallReceipt, error) {
	return c.Client.RecallExplain(ctx, agentID, query, topK)
}

// RecallDetailed runs the Recall ranking server-side plus the weak-match
// vocabulary block. The facts are identical to Recall's; the block is
// additive text for the caller to surface.
func (c *Client) RecallDetailed(ctx context.Context, agentID, query string, topK int) ([]string, string, error) {
	return c.Client.RecallDetailed(ctx, agentID, query, topK)
}

// PutAlias teaches the daemon-side store's vocabulary. Alias facts are
// never injectable; they only widen what later queries reach.
func (c *Client) PutAlias(ctx context.Context, agentID, term string, equivalents []string) error {
	_, err := c.Client.PutAlias(ctx, agentID, term, equivalents)
	return err
}
