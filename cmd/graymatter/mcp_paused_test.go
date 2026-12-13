package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/daemon"
	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

func TestMCPPausedStoreAcrossTransports(t *testing.T) {
	f := newIssue81Fixture(t)
	for _, mode := range []string{"daemon", "direct"} {
		for _, protocol := range []string{"stdio", "http"} {
			t.Run(mode+"/"+protocol, func(t *testing.T) {
				store := t.TempDir()
				state := daemon.OpenState{Phase: "paused", PID: 1, Started: 1, Provider: "ollama:paused-model", Total: 7, Done: 2, Adopted: true}
				record, err := json.Marshal(state)
				if err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(store, "open-progress.json")
				if err := os.WriteFile(path, record, 0600); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				args := []string{"--dir", store, "mcp", "serve", "--tools", "core"}
				if mode == "direct" {
					args = append(args, "--no-daemon")
				}
				command := func(ctx context.Context, _ string, _ []string, args []string) (*exec.Cmd, error) {
					cmd := exec.CommandContext(ctx, f.bin, args...)
					cmd.Dir, cmd.Env = f.root, f.env
					return cmd, nil
				}
				var c *client.Client
				if protocol == "stdio" {
					c, err = client.NewStdioMCPClientWithOptions(f.bin, f.env, args, transport.WithCommandFunc(command))
				} else {
					cmd, _ := command(ctx, f.bin, f.env, append(args, "--http", "127.0.0.1:0", "--no-auth"))
					stdout, pipeErr := cmd.StdoutPipe()
					if pipeErr != nil {
						t.Fatal(pipeErr)
					}
					var stderr issue81LockedBuffer
					cmd.Stderr = &stderr
					if err := cmd.Start(); err != nil {
						t.Fatal(err)
					}
					defer func() { cancel(); _ = cmd.Wait() }()
					line, err := bufio.NewReader(stdout).ReadString('\n')
					addr, ok := strings.CutPrefix(strings.TrimSpace(line), "graymatter MCP server listening on ")
					if err != nil || !ok {
						t.Fatalf("MCP listener: %q, %v, stderr=%q", line, err, stderr.String())
					}
					c, err = client.NewStreamableHttpClient("http://" + addr + "/mcp")
					if err == nil {
						err = c.Start(ctx)
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				init, err := c.Initialize(ctx, mcp.InitializeRequest{Params: mcp.InitializeParams{
					ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION,
					ClientInfo:      mcp.Implementation{Name: "pause-test", Version: "1"},
				}})
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(init.Instructions, state.Description()) || strings.Contains(init.Instructions, "Memory is empty.") {
					t.Fatalf("unexpected startup instructions: %q", init.Instructions)
				}
				for range 2 {
					result, err := c.CallTool(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{
						Name: "memory_search", Arguments: map[string]any{"agent_id": "project", "query": "test"},
					}})
					if err != nil {
						t.Fatal(err)
					}
					if !result.IsError || len(result.Content) != 1 || !strings.Contains(mcp.GetTextFromContent(result.Content[0]), state.Description()) {
						t.Fatalf("tool did not report the pause: %+v", result)
					}
				}
				got, err := os.ReadFile(path)
				entries, listErr := os.ReadDir(store)
				if err != nil || !bytes.Equal(got, record) || listErr != nil || len(entries) != 1 {
					t.Fatalf("paused store changed: entries=%v record=%q, %v, %v", entries, got, err, listErr)
				}
			})
		}
	}
}
