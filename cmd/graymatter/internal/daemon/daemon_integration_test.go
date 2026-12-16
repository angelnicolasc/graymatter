package daemon

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/angelnicolasc/graymatter/pkg/memory/rpc"
)

var (
	testBinaryOnce sync.Once
	testBinaryDir  string
	testBinaryPath string
	testBinaryErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	// Shutdown acknowledges before the daemon necessarily exits, so Windows
	// may still hold the executable here. This does not remove that race: it
	// defers cleanup until after all package tests and makes it best-effort
	// instead of a mandatory t.TempDir cleanup assertion.
	if testBinaryDir != "" {
		_ = os.RemoveAll(testBinaryDir)
	}
	os.Exit(code)
}

// buildBinary lazily compiles one graymatter binary for the package. Keeping
// it outside t.TempDir prevents a transient Windows image lock from failing
// an otherwise successful test during that test's mandatory cleanup.
func buildBinary(t *testing.T) string {
	t.Helper()
	testBinaryOnce.Do(func() {
		testBinaryDir, testBinaryErr = os.MkdirTemp("", "graymatter-daemon-test-")
		if testBinaryErr != nil {
			return
		}
		testBinaryPath = filepath.Join(testBinaryDir, "graymatter")
		if runtime.GOOS == "windows" {
			testBinaryPath += ".exe"
		}
		cmd := exec.Command("go", "build", "-o", testBinaryPath,
			"github.com/angelnicolasc/graymatter/cmd/graymatter")
		if combined, err := cmd.CombinedOutput(); err != nil {
			testBinaryErr = fmt.Errorf("go build graymatter: %w\n%s", err, combined)
		}
	})
	if testBinaryErr != nil {
		t.Fatal(testBinaryErr)
	}
	return testBinaryPath
}

// withBuiltDaemon points spawn-on-connect at a freshly built binary for the
// duration of the test.
func withBuiltDaemon(t *testing.T) {
	t.Helper()
	isolateTestDaemonProviders(t)
	bin := buildBinary(t)
	prev := resolveExecutable
	resolveExecutable = func() (string, error) { return bin, nil }
	t.Cleanup(func() { resolveExecutable = prev })
}

// Persistence/concurrency integration tests must not inherit a developer's
// paid providers or allow asynchronous model summaries to change fixtures.
// Provider-specific behavior has separate tests with explicit local fakes.
func isolateTestDaemonProviders(t *testing.T) {
	t.Helper()
	t.Setenv("GRAYMATTER_EMBEDDING", "")
	if err := os.Unsetenv("GRAYMATTER_EMBEDDING"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "VOYAGE_API_KEY", "GRAYMATTER_USAGE_ALIAS"} {
		t.Setenv(name, "")
	}
	t.Setenv("GRAYMATTER_OLLAMA_URL", "http://127.0.0.1:1")
}

// startTestDaemon retains the child so even a failed startup or assertion is
// followed by process exit before t.TempDir removes the store and daemon.log.
// The returned function requires a successful exit; cleanup only kills a child
// left behind by a failed test.
func startTestDaemon(t *testing.T, dir string, idleExit time.Duration) func() {
	t.Helper()
	isolateTestDaemonProviders(t)
	log, err := os.Create(filepath.Join(dir, "daemon.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, buildBinary(t), "daemon", "run",
		"--dir", dir, "--idle-exit", idleExit.String())
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatalf("start daemon: %v", err)
	}
	done := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return func() {
		t.Helper()
		select {
		case <-done:
			if waitErr != nil {
				t.Fatalf("daemon exited with error: %v", waitErr)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("daemon did not exit within 15s")
		}
	}
}

func dialTestDaemon(t *testing.T, dir string, timeout time.Duration) *Client {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cl, err := rpc.Dial(rpc.DialOptions{DataDir: dir}); err == nil {
			return &Client{Client: cl, dataDir: dir}
		}
		time.Sleep(20 * time.Millisecond)
	}
	log, _ := os.ReadFile(filepath.Join(dir, "daemon.log"))
	t.Fatalf("daemon did not come up within %s\n%s", timeout, log)
	return nil
}

// TestConnect_SpawnsDaemonAndWrites is the end-to-end issue #8 acceptance
// test: with no daemon running, Connect must start one and a write must
// round-trip through it.
func TestConnect_SpawnsDaemonAndWrites(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a binary; skipped in -short")
	}
	withBuiltDaemon(t)
	dir := t.TempDir()
	ctx := context.Background()

	c, err := Connect(dir)
	if err != nil {
		t.Fatalf("Connect (should auto-spawn): %v", err)
	}
	defer func() { _ = c.Close() }()

	if err := c.Remember(ctx, "agent-a", "first fact through the daemon"); err != nil {
		t.Fatalf("Remember: %v", err)
	}
	facts, err := c.List("agent-a")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(facts) != 1 {
		t.Fatalf("got %d facts, want 1", len(facts))
	}

	// A daemon must be reachable now without spawning.
	if pid := ReadPIDFile(dir); pid == 0 {
		t.Error("expected a daemon pid file after spawn")
	}

	if err := c.Shutdown(); err != nil {
		t.Errorf("Shutdown: %v", err)
	}
}

// TestConcurrentClients_ThroughDaemon mirrors the real #4 / #9 scenario:
// several independent clients (think TUI + MCP server + a CLI command) all
// writing to the same data dir at once, which the single-writer bbolt lock
// would otherwise forbid.
func TestConcurrentClients_ThroughDaemon(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a binary; skipped in -short")
	}
	dir := t.TempDir()
	ctx := context.Background()
	wait := startTestDaemon(t, dir, DefaultIdleExit)

	// Keep a connection open so the daemon stays up for the whole test.
	lead := dialTestDaemon(t, dir, connectBudget)
	defer func() { _ = lead.Close() }()
	if err := lead.Ping(); err != nil {
		t.Fatal(err)
	}
	if _, by, ok := lead.DaemonConfig(); !ok || by != "manual" {
		t.Error("a foreground daemon must report manual startup")
	}

	const clients = 4
	const writes = 20
	var wg sync.WaitGroup
	errCh := make(chan error, clients)
	for i := 0; i < clients; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			c, err := Connect(dir) // existing daemon: no second spawn
			if err != nil {
				errCh <- fmt.Errorf("client %d connect: %w", id, err)
				return
			}
			defer func() { _ = c.Close() }()
			for j := 0; j < writes; j++ {
				if err := c.Remember(ctx, "swarm", fmt.Sprintf("c%d-%d", id, j)); err != nil {
					errCh <- fmt.Errorf("client %d remember %d: %w", id, j, err)
					return
				}
			}
			errCh <- nil
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatal(err)
		}
	}

	facts, err := lead.List("swarm")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(facts) != clients*writes {
		t.Fatalf("got %d facts, want %d (lost writes = lock contention)", len(facts), clients*writes)
	}
	counts := make(map[string]int, len(facts))
	for _, fact := range facts {
		counts[fact.Text]++
	}
	for i := 0; i < clients; i++ {
		for j := 0; j < writes; j++ {
			text := fmt.Sprintf("c%d-%d", i, j)
			if counts[text] != 1 {
				t.Errorf("write %q persisted %d times, want exactly once", text, counts[text])
			}
		}
	}

	if err := lead.Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	wait()
}

// TestIdleExit verifies a client-spawned daemon reaps itself after the idle
// window once every client disconnects.
func TestIdleExit(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a daemon; skipped in -short")
	}
	dir := t.TempDir()

	wait := startTestDaemon(t, dir, time.Second)
	c := dialTestDaemon(t, dir, 5*time.Second)
	// Disconnect so the idle clock can start.
	_ = c.Close()

	wait()
}
