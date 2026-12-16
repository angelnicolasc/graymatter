// Package rpc provides a net/rpc + JSON transport that exposes the
// AdvancedStore surface of pkg/memory across processes.
//
// The package is intentionally narrow:
//
//   - Server wraps an in-process *memory.Store and serves it over a
//     local socket (Unix domain socket on POSIX, TCP loopback on Windows).
//   - Client dials the server and provides typed methods that mirror
//     AdvancedStore (minus DB(), which cannot cross a process boundary).
//
// The wire format is JSON via net/rpc/jsonrpc — stdlib only, zero new
// transitive dependencies.
//
// This is the foundation layer for the v0.6.0 daemon mode tracked in
// issue #8. It is deliberately consumer-agnostic: the TUI, MCP server,
// CLI subcommands, and plugin host migrate to this client in subsequent
// changes.
package rpc

import "github.com/angelnicolasc/graymatter/pkg/memory"

// ServiceName is the net/rpc service name registered by Server.
// Clients call methods as "{ServiceName}.{Method}".
const ServiceName = "GrayMatter"

// PutRequest is the wire form of AdvancedStore.Put.
type PutRequest struct {
	AgentID string
	Text    string
}

// PutResponse carries no data; presence indicates success.
type PutResponse struct{}

// PutReturningFactRequest is the wire form of Store.PutReturningFact.
type PutReturningFactRequest struct {
	AgentID string
	Text    string
}

// PutReturningFactResponse carries the exact fact committed by the write.
type PutReturningFactResponse struct {
	Fact memory.Fact
}

// PutSharedRequest is the wire form of AdvancedStore.PutShared.
type PutSharedRequest struct {
	Text string
}

// PutSharedResponse carries no data.
type PutSharedResponse struct{}

// RecallRequest is the wire form of AdvancedStore.Recall.
type RecallRequest struct {
	AgentID string
	Query   string
	TopK    int
}

// RecallResponse carries the recalled facts in ranked order.
type RecallResponse struct {
	Facts []string
	// VectorFallback names a degraded vector search, as in
	// memory.RetrievalMetadata. A daemon that predates it leaves it empty.
	VectorFallback string `json:",omitempty"`
}

// RecallDetailedRequest is the wire form of Store.RecallDetailed: the Recall
// retrieval plus the weak-match vocabulary block.
type RecallDetailedRequest struct {
	AgentID string
	Query   string
	TopK    int
}

// RecallDetailedResponse carries the recalled facts (identical to Recall's)
// and the feedback block, empty when the match is strong.
type RecallDetailedResponse struct {
	Facts          []string
	Feedback       string
	VectorFallback string `json:",omitempty"`
}

// PutAliasRequest is the wire form of the store's PutAlias: teach the
// vocabulary that term ≡ equivalents for an agent.
type PutAliasRequest struct {
	AgentID     string
	Term        string
	Equivalents []string
}

// PutAliasResponse carries the stored fact.
type PutAliasResponse struct {
	Fact memory.Fact
}

// RecallSharedRequest is the wire form of AdvancedStore.RecallShared.
type RecallSharedRequest struct {
	Query string
	TopK  int
}

// RecallSharedResponse carries the recalled shared facts in ranked order.
type RecallSharedResponse struct {
	Facts          []string
	VectorFallback string `json:",omitempty"`
}

// RecallAllRequest is the wire form of Store.RecallAll (agent + shared
// namespaces merged and deduplicated).
type RecallAllRequest struct {
	AgentID string
	Query   string
	TopK    int
}

// RecallAllResponse carries the merged facts in ranked order.
type RecallAllResponse struct {
	Facts          []string
	VectorFallback string `json:",omitempty"`
}

// RecallExplainRequest is the wire form of Store.RecallExplain: the same
// retrieval as Recall with per-fact receipts.
type RecallExplainRequest struct {
	AgentID string
	Query   string
	TopK    int
}

// RecallExplainResponse carries one RecallReceipt per returned fact, in the
// same ranked order Recall would produce.
type RecallExplainResponse struct {
	Receipts []memory.RecallReceipt
}

// ListRequest is the wire form of AdvancedStore.List.
type ListRequest struct {
	AgentID string
}

// ListResponse carries every fact for an agent, newest first.
type ListResponse struct {
	Facts []memory.Fact
}

// ListAgentsRequest is the wire form of AdvancedStore.ListAgents.
// It carries no fields; the empty struct is required by net/rpc.
type ListAgentsRequest struct{}

// ListAgentsResponse carries every known agent ID.
type ListAgentsResponse struct {
	AgentIDs []string
}

// StatsRequest is the wire form of AdvancedStore.Stats.
type StatsRequest struct {
	AgentID string
}

// StatsResponse carries aggregate fact statistics.
type StatsResponse struct {
	Stats memory.MemoryStats
}

// DeleteRequest is the wire form of AdvancedStore.Delete.
type DeleteRequest struct {
	AgentID string
	FactID  string
}

// DeleteResponse carries no data.
type DeleteResponse struct{}

// UpdateFactRequest is the wire form of AdvancedStore.UpdateFact.
type UpdateFactRequest struct {
	AgentID string
	Fact    memory.Fact
}

// UpdateFactResponse carries no data.
type UpdateFactResponse struct{}

// UpdateFactWithLineageResponse preserves typed errors on the versioned path.
type UpdateFactWithLineageResponse struct {
	Error     string `json:",omitempty"`
	ErrorCode string `json:",omitempty"`
}

// ConsolidateRequest triggers server-side consolidation for an agent.
//
// Note: unlike AdvancedStore.Consolidate, the wire form does NOT carry a
// ConsolidateConfig. The daemon owns its consolidation policy and uses
// its own configuration. Clients cannot override it across the wire.
type ConsolidateRequest struct {
	AgentID string
}

// ConsolidateResponse carries no data.
type ConsolidateResponse struct{}

// PendingVectorCountRequest is the wire form of
// AdvancedStore.PendingVectorCount.
type PendingVectorCountRequest struct{}

// PendingVectorCountResponse carries the pending count.
type PendingVectorCountResponse struct {
	Count int
}

// PingRequest is a liveness probe used by Client.Dial to verify the server
// is reachable before the client returns. Carries no fields.
type PingRequest struct{}

// ConfigEntry describes one effective daemon setting. For secrets, Value
// carries only a store-specific fingerprint or the empty string. Callers
// must keep fingerprints out of diagnostics.
type ConfigEntry struct {
	Name   string `json:"name"`
	Class  string `json:"class"`
	Value  string `json:"value"`
	Source string `json:"source"`
}

// PingResponse echoes the server's protocol version and optional capabilities.
type PingResponse struct {
	Protocol string
	// Capabilities name additive contracts. Missing means a legacy server.
	Capabilities            []string      `json:",omitempty"`
	DefaultConfidenceWeight *float64      `json:",omitempty"`
	Config                  []ConfigEntry `json:",omitempty"`
	StartedBy               string        `json:",omitempty"`
}

// Protocol identifies the wire-format version. Bump on breaking changes;
// clients refuse to talk to a server with a mismatched protocol string.
const Protocol = "graymatter-rpc/1"

// DaemonConfigV1 identifies a daemon that reports effective settings and
// the project that started it in Ping responses.
const DaemonConfigV1 = "daemon-config-v1"

// MaintenanceOnlyV1 identifies a backend that runs maintenance without generative compaction.
const MaintenanceOnlyV1 = "maintenance-only-v1"

// NativeVectorIndexV1 identifies a daemon whose native vector index is built
// in memory from gray.db on every open. A daemon without it is from an older
// version that still reads vectors/; clients keep working and tell the user
// to restart it.
const NativeVectorIndexV1 = "native-vector-index-in-memory-v1"

// nativeVectorIndexReporter is implemented by a backend that builds the native
// vector index in memory.
type nativeVectorIndexReporter interface {
	NativeVectorIndexInMemory() bool
}
