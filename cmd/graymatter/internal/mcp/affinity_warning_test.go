package mcp

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/daemon"
	"github.com/angelnicolasc/graymatter/pkg/memory/rpc"
	"github.com/mark3labs/mcp-go/mcp"
)

type affinityPeer string

func (p affinityPeer) DaemonConfig() ([]rpc.ConfigEntry, string, bool) {
	return []rpc.ConfigEntry{
		{Name: "recall.usage_alias", Class: "setting", Value: "true", Source: "env"},
		{Name: "recall.usage_alias_affinity", Class: "setting", Value: string(p), Source: "env"},
	}, "sample", true
}

func (affinityPeer) RefreshDaemonConfig(context.Context) error { return nil }

func TestAffinityWarningAfterReconnect(t *testing.T) {
	t.Setenv("GRAYMATTER_EMBEDDING", "")
	if err := os.Unsetenv("GRAYMATTER_EMBEDDING"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GRAYMATTER_USAGE_ALIAS", "1")
	t.Setenv("GRAYMATTER_USAGE_ALIAS_AFFINITY", "3")
	dir := t.TempDir()
	const payload = `{"count":1}`
	for range 2 {
		store := &warningBackend{}
		srv := New(nil, "test", WithStoreStartup(lateWarningStartup{backend: store}))
		srv.mcpSrv.AddTool(mcp.NewTool("probe"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content:           []mcp.Content{mcp.NewTextContent(payload)},
				StructuredContent: json.RawMessage(payload),
			}, nil
		})
		for i, value := range []affinityPeer{"4", "4", "5", "5"} {
			report, err := daemon.CheckConfig(t.Context(), value, dir, true)
			if err != nil || len(report.Warnings) != 1 {
				t.Fatal("expected one affinity difference")
			}
			store.warnings = report.Warnings
			got := callToolJSONRPC(t, srv, i+2, "probe", map[string]any{}).Result
			if got.IsError || string(got.StructuredContent) != payload || len(got.Content) != 2-i%2 {
				t.Fatalf("wrong warning count or response after affinity change at step %d", i)
			}
			var block mcp.TextContent
			if json.Unmarshal(got.Content[0], &block) != nil || block.Text != payload {
				t.Fatal("warning displaced the tool result")
			}
			if i%2 == 0 && !strings.Contains(string(got.Content[1]), "usage_alias_affinity") {
				t.Fatal("missing affinity warning")
			}
		}
	}
}
