package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/daemon"
	"github.com/angelnicolasc/graymatter/pkg/memory"
	"github.com/angelnicolasc/graymatter/pkg/memory/rpc"
)

type searchListener struct {
	net.Listener
	accepted atomic.Int32
}

func (l *searchListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.accepted.Add(1)
	}
	return c, err
}

type searchObserver struct {
	*memory.Store
	searches atomic.Int32
	peeks    atomic.Int32
}

func (*searchObserver) MaintenanceOnly() bool { return true }

func (s *searchObserver) CheckpointPeekPending(*daemon.CheckpointPeekPendingRequest, *daemon.CheckpointPeekPendingResponse) error {
	s.peeks.Add(1)
	return nil
}

func (s *searchObserver) SearchScoped(ctx context.Context, agent string, queries []string, k int, all bool, opts memory.RecallOptions) (memory.ScopedSearchResult, error) {
	s.searches.Add(1)
	return s.Store.SearchScoped(ctx, agent, queries, k, all, opts)
}

func (s *searchObserver) RecallWithOptions(ctx context.Context, agent, query string, k int, opts memory.RecallOptions) (memory.RecallResult, error) {
	s.searches.Add(1)
	return s.Store.RecallWithOptions(ctx, agent, query, k, opts)
}

var (
	_ rpc.CitationBackend = (*searchObserver)(nil)
	_ rpc.SubjectBackend  = (*searchObserver)(nil)
)

func TestSearchAfterAutomaticActivation(t *testing.T) {
	for _, surface := range []string{"client", "core", "explain", "full"} {
		for _, change := range []string{"model", "endpoint", "match", "inactive"} {
			t.Run(surface+"/"+change, func(t *testing.T) {
				var active atomic.Bool
				var pings atomic.Int32
				var backend searchObserver
				var listener searchListener
				dir := observeConfigServer(t, func() []rpc.ConfigEntry {
					pings.Add(1)
					entries := []rpc.ConfigEntry{
						{Name: "embedding.mode", Class: "identity", Value: "auto", Source: "default"},
						{Name: "embedding.model.ollama", Class: "identity", Value: "chosen", Source: "env"},
						{Name: "embedding.url.ollama", Class: "identity", Value: "http://127.0.0.1:11434", Source: "env"},
						{Name: "embedding.model.openai", Class: "identity", Value: "other", Source: "env"},
					}
					if active.Load() {
						entries = append(entries, rpc.ConfigEntry{Name: "embedding.family", Class: "identity", Value: "ollama", Source: "default"})
					}
					return entries
				}, func(s *memory.Store) rpc.Backend {
					backend.Store = s
					return &backend
				}, func(server *rpc.Server, l net.Listener) net.Listener {
					listener.Listener = l
					server.RegisterExtra(daemon.HostServiceName, &backend)
					return &listener
				})
				t.Setenv("GRAYMATTER_EMBEDDING", "auto")
				t.Setenv("GRAYMATTER_OLLAMA_MODEL", "chosen")
				t.Setenv("GRAYMATTER_OLLAMA_URL", "http://127.0.0.1:11434")
				switch change {
				case "model":
					t.Setenv("GRAYMATTER_OLLAMA_MODEL", "private-model")
				case "endpoint":
					t.Setenv("GRAYMATTER_OLLAMA_URL", "http://127.0.0.1:11435")
				case "inactive":
					t.Setenv("GRAYMATTER_OLLAMA_MODEL", "")
					t.Setenv("GRAYMATTER_OLLAMA_URL", "")
					t.Setenv("GRAYMATTER_OPENAI_MODEL", "private-model")
				}
				block := change == "model" || change == "endpoint"
				var search func(bool)
				if surface == "client" {
					store, err := openStoreAt(dir)
					if err != nil {
						t.Fatal(err)
					}
					defer store.Close()
					search = func(reject bool) {
						_, err := store.(memory.UtilityStore).SearchScoped(t.Context(), "sample", []string{"shipping"}, 3, false, memory.RecallOptions{})
						var conflict *daemon.ConfigError
						if reject && !errors.As(err, &conflict) {
							t.Fatal("scoped search missed the newly active provider conflict")
						}
						if !reject && err != nil {
							t.Fatal("compatible scoped search failed")
						}
					}
				} else {
					search = openSearchSession(t, dir, surface)
					// Complete even a late MCP open before changing the daemon.
					search(false)
				}
				before, calls, conns, peeks := pings.Load(), backend.searches.Load(), listener.accepted.Load(), backend.peeks.Load()
				if before == 0 || conns == 0 {
					t.Fatal("missing initial negotiation")
				}
				active.Store(true)
				search(block)
				extra := pings.Load() - before
				wantPings := int32(1)
				if change == "inactive" && surface != "full" {
					wantPings = 0
				}
				if listener.accepted.Load() != conns || extra != wantPings {
					t.Fatal("unexpected identity checks or connection change")
				}
				want := int32(1)
				if block {
					want = 0
				}
				if backend.searches.Load()-calls != want {
					t.Fatal("unexpected number of searches")
				}
				if (surface == "core" || surface == "explain") && backend.peeks.Load()-peeks != 1 {
					t.Fatal("core search did not check the pending checkpoint")
				}
			})
		}
	}
}

func openSearchSession(t *testing.T, dir, surface string) func(bool) {
	t.Helper()
	bin := buildE2EBinary(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	profile := "core"
	if surface == "full" {
		profile = "full"
	}
	cmd := exec.CommandContext(ctx, bin, "mcp", "serve", "--tools", profile, "--dir", dir)
	cmd.Dir = dir
	cmd.Env = initCLIEnv(t.TempDir())
	for _, key := range []string{"GRAYMATTER_EMBEDDING", "GRAYMATTER_OLLAMA_MODEL", "GRAYMATTER_OLLAMA_URL", "GRAYMATTER_OPENAI_MODEL"} {
		cmd.Env = append(cmd.Env, key+"="+os.Getenv(key))
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = in.Close()
		if err := cmd.Wait(); err != nil {
			t.Errorf("MCP exit: %v", err)
		}
	})
	dec := json.NewDecoder(out)
	send := func(line string) {
		if _, err := fmt.Fprintln(in, line); err != nil {
			t.Fatal(err)
		}
	}
	send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`)
	var init struct{ Result json.RawMessage }
	if dec.Decode(&init) != nil || len(init.Result) == 0 {
		t.Fatal("MCP initialization failed")
	}
	send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	id := 1
	return func(reject bool) {
		id++
		send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"memory_search","arguments":{"agent_id":"sample","query":"shipping","explain":%t}}}`, id, surface == "explain"))
		var response struct {
			ID     int
			Result struct {
				IsError bool
				Content []struct{ Text string }
			}
		}
		if dec.Decode(&response) != nil || response.ID != id || len(response.Result.Content) == 0 || response.Result.IsError != reject {
			t.Fatal("unexpected memory_search response")
		}
		if reject {
			msg := response.Result.Content[0].Text
			if !strings.Contains(msg, "Stop the daemon") || strings.Contains(msg, "private-model") || strings.Contains(msg, "11435") {
				t.Fatal("expected safe recovery instructions")
			}
		}
	}
}

func TestConsolidationCommandRequiresVerifiableMode(t *testing.T) {
	for _, entries := range []func() []rpc.ConfigEntry{
		nil,
		func() []rpc.ConfigEntry {
			return []rpc.ConfigEntry{{Name: "embedding.family", Class: "identity", Value: "ollama", Source: "default"}}
		},
	} {
		checkConsolidationCommand(t, entries, "graymatter daemon stop", "auto")
		checkConsolidationCommand(t, entries, "")
	}
}

// A separate Done channel lets the test expire the inspection parent
// while the peer holds the probe, independently of the scheduler.
type probeDeadline struct {
	context.Context
	expired chan struct{}
}

func (p probeDeadline) Done() <-chan struct{} { return p.expired }
func (p probeDeadline) Err() error {
	select {
	case <-p.expired:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func TestScopedSearchProbeRespectsContext(t *testing.T) {
	for _, mode := range []string{"cancel", "deadline", "success"} {
		t.Run(mode, func(t *testing.T) {
			var backend probeSearchObserver
			listener := &probeListener{written: make(chan struct{})}
			var block atomic.Bool
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			dir := observeConfigServer(t, func() []rpc.ConfigEntry {
				listener.pings.Add(1)
				model := "chosen"
				if block.CompareAndSwap(true, false) {
					close(entered)
					<-release
					if mode != "success" {
						model = "stale"
					}
				}
				return []rpc.ConfigEntry{
					{Name: "embedding.mode", Class: "identity", Value: "auto", Source: "default"},
					{Name: "embedding.family", Class: "identity", Value: "ollama", Source: "default"},
					{Name: "embedding.model.ollama", Class: "identity", Value: model, Source: "env"},
				}
			}, func(s *memory.Store) rpc.Backend {
				backend.Store = s
				return &backend
			}, func(_ *rpc.Server, l net.Listener) net.Listener {
				listener.Listener = l
				return listener
			})
			t.Setenv("GRAYMATTER_EMBEDDING", "auto")
			t.Setenv("GRAYMATTER_OLLAMA_MODEL", "chosen")
			store, err := openStoreAt(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			defer unblock()
			reader := store.(*reconnectingStore)
			client := reader.snapshot().(daemonStore).Client
			search := func(ctx context.Context, query string) error {
				return checkProbeSearch(ctx, reader, query)
			}
			parent, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx := parent
			expire := make(chan struct{})
			want := context.Canceled
			if mode == "deadline" {
				ctx = probeDeadline{parent, expire}
				want = context.DeadlineExceeded
			}
			block.Store(true)
			done := make(chan error, 1)
			go func() { done <- search(ctx, "shipping") }()
			select {
			case <-entered:
			case <-done:
				t.Fatal("search returned before the configuration probe")
			}
			wantCalls := int32(0)
			switch mode {
			case "deadline":
				close(expire)
			case "cancel":
				cancel()
			case "success":
				unblock()
				want, wantCalls = nil, 1
			}
			if err := <-done; !errors.Is(err, want) || backend.searches.Load() != wantCalls {
				t.Fatal("unexpected probe outcome or search dispatch")
			}

			// Another caller must be able to finish before the delayed
			// response arrives, on the same negotiated connection.
			if err := search(t.Context(), "tracking"); err != nil {
				t.Fatalf("cancellation disrupted another caller: %v", err)
			}
			if backend.searches.Load() != wantCalls+1 || listener.accepted.Load() != 1 {
				t.Fatal("expected another search on the original connection")
			}
			unblock()
			if mode != "success" {
				// The next reply can only reach the client after it has
				// read the stale Ping on this ordered JSON-RPC stream.
				<-listener.written
			}
			pings := listener.pings.Load()
			if err := search(t.Context(), "delivery"); err != nil {
				t.Fatalf("a delayed reply affected the next search: %v", err)
			}
			if listener.pings.Load() != pings+1 || backend.searches.Load() != wantCalls+2 || listener.accepted.Load() != 1 {
				t.Fatal("expected one more probe and search on the original connection")
			}
			entries, _, ok := client.DaemonConfig()
			if reader.snapshot().(daemonStore).Client != client || !ok || probeModel(entries) != "chosen" {
				t.Fatal("the negotiated client or model changed")
			}
		})
	}
}

type probeSearchObserver struct{ searchObserver }

func (s *probeSearchObserver) SearchScoped(ctx context.Context, agent string, queries []string, k int, all bool, opts memory.RecallOptions) (memory.ScopedSearchResult, error) {
	result, err := s.searchObserver.SearchScoped(ctx, agent, queries, k, all, opts)
	if len(queries) == 1 {
		result.Feedback = queries[0]
	}
	return result, err
}

func checkProbeSearch(ctx context.Context, reader memory.UtilityStore, query string) error {
	result, err := reader.SearchScoped(ctx, "sample", []string{query}, 3, false, memory.RecallOptions{})
	if err == nil && result.Feedback != query {
		return fmt.Errorf("got feedback %q for query %q", result.Feedback, query)
	}
	return err
}

func probeModel(entries []rpc.ConfigEntry) string {
	for _, entry := range entries {
		if entry.Name == "embedding.model.ollama" {
			return entry.Value
		}
	}
	return ""
}

type probeListener struct {
	searchListener
	pings   atomic.Int32
	written chan struct{}
}

func (l *probeListener) Accept() (net.Conn, error) {
	conn, err := l.searchListener.Accept()
	if err != nil {
		return nil, err
	}
	return &probeConn{Conn: conn, written: l.written}, nil
}

type probeConn struct {
	net.Conn
	written chan struct{}
	pending string
}

func (c *probeConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if err != nil {
		return n, err
	}
	// net/rpc serializes response writes. Inspect complete JSON lines
	// even if the encoder splits a reply across writes.
	c.pending += string(p[:n])
	for {
		line, rest, ok := strings.Cut(c.pending, "\n")
		if !ok {
			return n, nil
		}
		c.pending = rest
		var reply struct{ Result rpc.PingResponse }
		if json.Unmarshal([]byte(line), &reply) == nil && probeModel(reply.Result.Config) == "stale" {
			close(c.written)
		}
	}
}
