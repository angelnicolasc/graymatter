package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/configwarnings"
)

type warningBackend struct {
	Backend
	warnings []string
	wait     <-chan struct{}
}

func (b *warningBackend) DaemonConfigWarnings() []string {
	if b.wait != nil {
		<-b.wait
	}
	return slices.Clone(b.warnings)
}

func (b *warningBackend) Remember(ctx context.Context, _, _ string) error {
	if !configwarnings.ReportExtraction(ctx, []string{"Extraction warning.", "Extraction warning."}) {
		return errors.New("missing extraction warning receiver")
	}
	return nil
}

type lateWarningStartup struct {
	backend Backend
	err     error
}

func (s lateWarningStartup) ForInitialize(context.Context) (Backend, string) { return nil, "" }
func (s lateWarningStartup) ForTool(context.Context) (Backend, error)        { return s.backend, s.err }

func TestDaemonWarningsAfterLateOpenAndReconnect(t *testing.T) {
	store := &warningBackend{warnings: []string{"First warning."}}
	srv := New(nil, "test", WithStoreStartup(lateWarningStartup{backend: store}))
	if got := initializeInstructions(t, srv); got != coreServerInstructions {
		t.Fatalf("unconnected initialization: %q", got)
	}
	const payload = `{"ids":["a","b"]}`
	original := &mcp.CallToolResult{
		Content:           []mcp.Content{mcp.NewTextContent(payload), mcp.NewTextContent("Second block.")},
		StructuredContent: json.RawMessage(payload),
	}
	calls := 0
	srv.mcpSrv.AddTool(mcp.NewTool("probe"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		calls++
		if calls == 3 {
			// The backend reconnects while servicing a request.
			store.warnings = []string{"First warning.", "New warning.", "Another warning."}
		}
		return original, nil
	})
	for i, warning := range []string{"First warning.", "", "New warning.\nAnother warning.", ""} {
		got := callToolJSONRPC(t, srv, i+2, "probe", map[string]any{}).Result
		want := []string{payload, "Second block."}
		if warning != "" {
			want = append(want, warning)
		}
		if got.IsError || string(got.StructuredContent) != payload || len(got.Content) != len(want) {
			t.Fatalf("call %d: %+v", i, got)
		}
		for j, text := range want {
			var block mcp.TextContent
			if err := json.Unmarshal(got.Content[j], &block); err != nil || block.Type != "text" || block.Text != text {
				t.Fatalf("call %d block %d: %s", i, j, got.Content[j])
			}
		}
	}
	if len(original.Content) != 2 {
		t.Fatal("handler-owned response was modified")
	}
}

func TestDaemonWarningsRespectInitializeDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wait := make(chan struct{})
		store := &warningBackend{warnings: []string{"Connection warning."}, wait: wait}
		srv := New(nil, "test", WithStoreStartup(testStoreStartup{backend: store}))
		got := initializeInstructions(t, srv)
		close(wait)
		srv.WaitForInspection()
		if got != coreServerInstructions {
			t.Fatalf("timed-out inspection changed instructions: %q", got)
		}
		result := callToolJSONRPC(t, srv, 2, "memory_add", map[string]any{}).Result
		if !result.IsError || len(result.Content) != 2 || !strings.Contains(string(result.Content[1]), "Connection warning.") {
			t.Fatalf("first delivered tool error lost the warning: %+v", result)
		}
	})
}

func TestDaemonWarningsInInitializeAndExtraction(t *testing.T) {
	store := &warningBackend{warnings: []string{"Connection warning."}}
	srv := New(nil, "test", WithFullCatalog(), WithStoreStartup(testStoreStartup{backend: store}))
	if got := initializeInstructions(t, srv); got != serverInstructions+"\n\nConnection warning." {
		t.Fatalf("initialization: %q", got)
	}
	for i, n := range []int{2, 1} {
		result := callToolJSONRPC(t, srv, i+2, "memory_add", map[string]any{"agent_id": "example", "text": "A durable fact."}).Result
		if result.IsError || len(result.Content) != n || (n == 2 && !strings.Contains(string(result.Content[1]), "Extraction warning.")) {
			t.Fatalf("write %d: %+v", i, result)
		}
	}
}

func TestDaemonIdentityErrorOnEveryAffectedTool(t *testing.T) {
	err := errors.New("This project selects a different embedding endpoint.")
	srv := New(nil, "test", WithStoreStartup(lateWarningStartup{err: err}))
	for i, name := range []string{"memory_add", "memory_search", "checkpoint_save", "memory_add"} {
		result := callToolJSONRPC(t, srv, i+1, name, map[string]any{"agent_id": "example"}).Result
		if !result.IsError || len(result.Content) != 1 || !strings.Contains(string(result.Content[0]), err.Error()) {
			t.Fatalf("call %d (%s): %+v", i, name, result)
		}
	}
}

func TestDaemonWarningSessionsAndConcurrentDelivery(t *testing.T) {
	var sessions sessionWarnings
	srv := server.NewMCPServer("test", "1")
	a := server.NewInProcessSession("a", nil)
	ctx := srv.WithContext(context.Background(), a)
	other := srv.WithContext(context.Background(), server.NewInProcessSession("b", nil))
	warnings := []string{"A warning."}
	ledger := sessions.forSession(ctx)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if got := ledger.take(canceled, warnings); got != "" {
		t.Fatalf("canceled request claimed %q", got)
	}
	const calls = 16
	results := make(chan string, calls)
	var wg sync.WaitGroup
	for range calls {
		wg.Go(func() { results <- sessions.forSession(ctx).take(ctx, warnings) })
	}
	wg.Wait()
	close(results)
	var delivered []string
	for result := range results {
		if result != "" {
			delivered = append(delivered, result)
		}
	}
	if !slices.Equal(delivered, warnings) || sessions.forSession(other).take(other, warnings) != warnings[0] {
		t.Fatalf("warnings were lost, repeated, or shared across sessions: %q", delivered)
	}
	sessions.forget(ctx, a)
	ledger.take(ctx, []string{"Late response."})
	if got := sessions.forSession(ctx).take(ctx, warnings); got != warnings[0] {
		t.Fatalf("reopened session inherited an old request's warnings: %q", got)
	}
}

const warningInitialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`

func warningCall(id int) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"probe","arguments":{}}}`, id)
}

func warningServer(when string, store *warningBackend) *Server {
	if when == "late" {
		return New(nil, "test", WithStoreStartup(lateWarningStartup{backend: store}))
	}
	return New(store, "test")
}

func checkWarningResponse(t *testing.T, raw []byte, warning string) {
	t.Helper()
	var reply struct {
		Result struct {
			Content []mcp.TextContent `json:"content"`
			IsError bool              `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		t.Fatal(err)
	}
	blocks := reply.Result.Content
	want := []string{"Original result."}
	if warning != "" {
		want = append(want, warning)
	}
	if reply.Result.IsError || len(blocks) != len(want) {
		t.Fatalf("unexpected result for warning %q: %s", warning, raw)
	}
	for j, text := range want {
		if blocks[j].Type != "text" || blocks[j].Text != text {
			t.Fatalf("block %d: %+v", j, blocks[j])
		}
	}
}

func TestStdioDaemonWarningsAfterReconnect(t *testing.T) {
	for _, when := range []string{"ready", "late"} {
		t.Run(when, func(t *testing.T) {
			store := &warningBackend{warnings: []string{"First warning."}}
			srv := warningServer(when, store)
			calls := 0
			srv.mcpSrv.AddTool(mcp.NewTool("probe"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				calls++
				if calls == 3 {
					store.warnings = []string{"First warning.", "New warning."}
				}
				return mcp.NewToolResultText("Original result."), nil
			})
			transport := server.NewStdioServer(srv.mcpSrv)
			// Deliver requests in order, including the call that changes the
			// connection. EOF drains the worker before checking the results.
			server.WithWorkerPoolSize(1)(transport)
			input := strings.Join([]string{warningInitialize, warningCall(2), warningCall(3), warningCall(4), warningCall(5), ""}, "\n")
			var output strings.Builder
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if err := transport.Listen(ctx, strings.NewReader(input), &output); err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(output.String()), "\n")
			if len(lines) != 5 || strings.Contains(lines[0], "First warning.") != (when == "ready") {
				t.Fatalf("unexpected stdio exchange: %s", lines)
			}
			for i, note := range []string{"First warning.", "", "New warning.", ""} {
				if i == 0 && when == "ready" {
					note = ""
				}
				checkWarningResponse(t, []byte(lines[i+1]), note)
			}
		})
	}
}

func TestHTTPDaemonWarningsAcrossSessions(t *testing.T) {
	for _, when := range []string{"ready", "late"} {
		t.Run(when, func(t *testing.T) {
			store := &warningBackend{warnings: []string{"First warning."}}
			srv := warningServer(when, store)
			srv.mcpSrv.AddTool(mcp.NewTool("probe"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText("Original result."), nil
			})
			transport := server.NewStreamableHTTPServer(srv.mcpSrv)
			defer func() { _ = transport.Shutdown(t.Context()) }()
			post := func(id, body string) *httptest.ResponseRecorder {
				t.Helper()
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://localhost/mcp", strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				if id != "" {
					req.Header.Set("Mcp-Session-Id", id)
				}
				w := httptest.NewRecorder()
				transport.ServeHTTP(w, req)
				if w.Code != http.StatusOK {
					t.Fatalf("unexpected MCP status %d: %s", w.Code, w.Body)
				}
				return w
			}
			var sessions [2]string
			for i := range sessions {
				reply := post("", warningInitialize)
				sessions[i] = reply.Header().Get("Mcp-Session-Id")
				if sessions[i] == "" || strings.Contains(reply.Body.String(), "First warning.") != (when == "ready") {
					t.Fatalf("unexpected initialize result: %s", reply.Body)
				}
			}
			if sessions[0] == sessions[1] {
				t.Fatal("transport reused the session ID")
			}
			for i, note := range []string{"First warning.", "", "New warning.", ""} {
				if i == 0 && when == "ready" {
					note = ""
				}
				if i == 2 {
					store.warnings = []string{"First warning.", "New warning."}
				}
				for _, id := range sessions {
					checkWarningResponse(t, post(id, warningCall(i+2)).Body.Bytes(), note)
				}
			}
		})
	}
}
