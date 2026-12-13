package daemon

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	graymatter "github.com/angelnicolasc/graymatter"
	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/procidentity"
	"github.com/angelnicolasc/graymatter/pkg/memory"
	"github.com/angelnicolasc/graymatter/pkg/memory/rpc"
	bolt "go.etcd.io/bbolt"
)

type openingStopPoll struct {
	state  OpenState
	resume chan struct{}
}

type openingStopResult struct {
	stopped bool
	state   OpenState
	err     error
	oracle  error
}

type observedOpeningStop struct {
	polls chan openingStopPoll
	done  chan openingStopResult
}

// Gate only the poll delay, after the production state machine has acted on
// the real record. A premature return fails the test even on a slow machine.
func startObservedOpeningStop(t *testing.T, ctx context.Context, dir string, atReturn func() error, phases ...string) *observedOpeningStop {
	t.Helper()
	w, err := newOpenWait(dir, openStop, OpenIntent{}, false)
	if err != nil {
		t.Fatal(err)
	}
	var last OpenState
	read, sleep := w.read, w.sleep
	w.read = func() (OpenState, error) {
		s, err := read()
		last = s
		return s, err
	}
	s := &observedOpeningStop{make(chan openingStopPoll), make(chan openingStopResult, 1)}
	w.sleep = func(ctx context.Context, d time.Duration) error {
		if len(phases) == 0 || last.Phase != phases[0] {
			return sleep(ctx, d)
		}
		phases = phases[1:]
		poll := openingStopPoll{last, make(chan struct{})}
		select {
		case s.polls <- poll:
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case <-poll.resume:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	w.spawn = func(context.Context) error { return errors.New("stop attempted to spawn a daemon") }
	go func() {
		stopped, state, err := w.stop(ctx, io.Discard)
		result := openingStopResult{stopped: stopped, state: state, err: err}
		if atReturn != nil {
			result.oracle = atReturn()
		}
		s.done <- result
	}()
	return s
}

func (s *observedOpeningStop) nextPoll(t *testing.T, ctx context.Context) openingStopPoll {
	t.Helper()
	select {
	case poll := <-s.polls:
		return poll
	case got := <-s.done:
		t.Fatalf("stop returned before the opening barrier: %+v", got)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return openingStopPoll{}
}

func (s *observedOpeningStop) result(t *testing.T, ctx context.Context) openingStopResult {
	t.Helper()
	select {
	case got := <-s.done:
		if got.oracle != nil {
			t.Fatal(got.oracle)
		}
		return got
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return openingStopResult{}
}

func TestStopOpeningTwoCallersWaitForDirectWriter(t *testing.T) {
	for _, phase := range []string{"failed", "paused"} {
		t.Run(phase, func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			path := filepath.Join(dir, "gray.db")
			db, err := bolt.Open(path, 0o600, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			owner := NewDirectOpenOwner(dir, nil)
			p := memory.OpenProgress{Phase: "reembedding", Provider: "fixture", Total: 7, Adopted: phase == "paused"}
			if p.Adopted {
				p.Done = 2
			}
			if err := owner.Progress(p); err != nil {
				t.Fatal(err)
			}
			first := startObservedOpeningStop(t, ctx, dir, nil, "reembedding", phase)
			pending := first.nextPoll(t, ctx)
			wantErr := ErrOpenCanceled
			if p.Adopted {
				wantErr = ErrOpenPaused
			}
			err = owner.Progress(p)
			if !errors.Is(err, wantErr) {
				t.Fatalf("owner saw stop request: got %v, want %v", err, wantErr)
			}
			if err := owner.Fail(err); err != nil {
				t.Fatal(err)
			}
			close(pending.resume)
			a := first.nextPoll(t, ctx)
			second := startObservedOpeningStop(t, ctx, dir, nil, phase)
			b := second.nextPoll(t, ctx)
			if a.state != b.state || !a.state.Live() || !a.state.Direct || a.state.PID != os.Getpid() {
				t.Fatalf("two stops must wait on the same live direct owner: first %+v, second %+v", a.state, b.state)
			}
			if a.state.Phase != phase || a.state.Adopted != p.Adopted || a.state.Canceled == p.Adopted || a.state.Done != p.Done || a.state.Total != p.Total {
				t.Fatalf("unexpected cancellation state: %+v", a.state)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			for _, waiter := range []struct {
				stop *observedOpeningStop
				poll openingStopPoll
			}{{first, a}, {second, b}} {
				close(waiter.poll.resume)
				got := waiter.stop.result(t, ctx)
				if got.stopped || got.err != nil || got.state != a.state {
					t.Fatalf("stop after release = %+v, want the recorded terminal state", got)
				}
			}
			db, err = bolt.Open(path, 0o600, &bolt.Options{Timeout: time.Millisecond})
			if err != nil {
				t.Fatalf("cannot take the write lock with the direct process still alive: %v", err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Use the same ordering as the daemon: hold gray.db during opening, listen,
// publish ready, and drain real RPC work before closing the writer.
func serveOpeningStopChild(t *testing.T, dir, phase string) {
	t.Helper()
	db, err := bolt.Open(filepath.Join(dir, "gray.db"), 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	opening := NewOpenOwner(dir, nil)
	if err := opening.Progress(memory.OpenProgress{Phase: phase, Total: 7}); err != nil {
		t.Fatal(err)
	}
	awaitByte := func() {
		t.Helper()
		var b [1]byte
		if _, err := io.ReadFull(os.Stdin, b[:]); err != nil {
			t.Fatal(err)
		}
	}
	fmt.Fprintln(os.Stdout, "opening")
	awaitByte()
	srv := rpc.NewServer(blockedConsolidation{}, graymatter.DefaultConfig())
	token, err := rpc.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	srv.SetAuthToken(token)
	srv.RegisterExtra(HostServiceName, &Host{stop: func() {
		fmt.Fprintln(os.Stdout, "stopping")
		srv.Stop()
	}})
	ln, cleanup, err := rpc.Listen(dir, token)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if err := opening.Ready(); err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(os.Stdout, "ready")
	if err := srv.Serve(ln); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(os.Stdout, "released")
	awaitByte()
}

func TestStopOpeningHandoffWaitsForDaemonExitAndLock(t *testing.T) {
	const dirEnv = "GRAYMATTER_TEST_HANDOFF_DIR"
	const phaseEnv = "GRAYMATTER_TEST_HANDOFF_PHASE"
	if dir := os.Getenv(dirEnv); dir != "" {
		serveOpeningStopChild(t, dir, os.Getenv(phaseEnv))
		return
	}
	for _, tc := range []struct{ phase, outcome string }{
		{"migrating", "released"},
		{"building", "replacement"},
		{"migrating", "canceled_wait"},
	} {
		t.Run(tc.phase+"_"+tc.outcome, func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestStopOpeningHandoffWaitsForDaemonExitAndLock$")
			child.Env = append(os.Environ(), dirEnv+"="+dir, phaseEnv+"="+tc.phase)
			child.Stderr = os.Stderr
			out, err := child.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			in, err := child.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := child.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = in.Close()
				if child.ProcessState == nil {
					cancel()
					_ = child.Wait()
				}
			}()
			lines := bufio.NewScanner(out)
			expect := func(want string) {
				t.Helper()
				if !lines.Scan() || lines.Text() != want {
					t.Fatalf("child: want %q, got %q (%v)", want, lines.Text(), lines.Err())
				}
			}
			proceed := func() {
				t.Helper()
				if _, err := in.Write([]byte{1}); err != nil {
					t.Fatal(err)
				}
			}
			expect("opening")
			stopCtx, cancelStop := context.WithCancel(ctx)
			defer cancelStop()
			stop := startObservedOpeningStop(t, stopCtx, dir, func() error {
				info, err := procidentity.Inspect(child.Process.Pid)
				if err != nil {
					return err
				}
				if info.Live != (tc.outcome == "canceled_wait") {
					return fmt.Errorf("daemon PID %d live at return = %v in %s", child.Process.Pid, info.Live, tc.outcome)
				}
				return nil
			}, tc.phase)
			initial := stop.nextPoll(t, ctx)
			if initial.state.PID != child.Process.Pid || !initial.state.Live() {
				t.Fatalf("stop observed the wrong opening owner: %+v", initial.state)
			}
			proceed()
			expect("ready")
			client := dialTestDaemon(t, dir, connectBudget)
			defer client.Close()
			work := make(chan error, 1)
			go func() { work <- client.Consolidate(ctx, "handoff") }()
			expect("consolidating")
			close(initial.resume)
			expect("stopping")
			path := filepath.Join(dir, "gray.db")
			lock, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: time.Millisecond})
			if lock != nil {
				_ = lock.Close()
			}
			if !errors.Is(err, bolt.ErrTimeout) {
				t.Fatalf("writer during in-flight consolidation: got %v, want lock timeout", err)
			}
			if tc.outcome == "canceled_wait" {
				cancelStop()
				got := stop.result(t, ctx)
				if got.stopped || got.state.Phase != "" || !errors.Is(got.err, context.Canceled) {
					t.Fatalf("canceling the caller with work still held: %+v", got)
				}
			}
			proceed()
			expect("released")
			if tc.outcome == "replacement" {
				// Hold the lock across process exit, forcing the final stop
				// probe to distinguish a replacement from the original writer.
				replacement, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: time.Millisecond})
				if err != nil {
					t.Fatal(err)
				}
				defer replacement.Close()
			}
			proceed()
			var got openingStopResult
			if tc.outcome != "canceled_wait" {
				got = stop.result(t, ctx)
			}
			if err := child.Wait(); err != nil {
				t.Fatal(err)
			}
			// Server shutdown may close the transport before acknowledging
			// completion. The child only reports "released" after RPC drain.
			select {
			case <-work:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if got.state.Phase != "" {
				t.Fatalf("handoff returned a stale opening diagnostic: %+v", got.state)
			}
			if tc.outcome == "replacement" {
				if got.stopped || !errors.Is(got.err, bolt.ErrTimeout) {
					t.Fatalf("replacement writer at process exit: %+v", got)
				}
				return
			}
			if tc.outcome == "released" && (!got.stopped || got.err != nil) {
				t.Fatalf("stop after handoff: %+v", got)
			}
			lock, err = bolt.Open(path, 0o600, &bolt.Options{Timeout: time.Millisecond})
			if err != nil {
				t.Fatalf("write lock after shutdown: %v", err)
			}
			if err := lock.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestStopOpeningTerminalPreservesInvalidDiscovery(t *testing.T) {
	dir := t.TempDir()
	db, err := bolt.Open(filepath.Join(dir, "gray.db"), 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	owner := NewDirectOpenOwner(dir, nil)
	if err := owner.Progress(memory.OpenProgress{Phase: "reembedding", Adopted: true, Total: 7, Done: 2}); err != nil {
		t.Fatal(err)
	}
	if err := owner.Fail(ErrOpenPaused); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	path := rpc.DiscoveryFilePath(dir)
	const malformed = "{"
	if err := os.WriteFile(path, []byte(malformed), 0o600); err != nil {
		t.Fatal(err)
	}
	stopped, _, err := StopWithOpening(t.Context(), dir, io.Discard)
	if stopped || !errors.Is(err, rpc.ErrInvalidDiscovery) {
		t.Fatalf("terminal marker hid invalid discovery: stopped %v, err %v", stopped, err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != malformed {
		t.Fatalf("invalid discovery was changed: got %q, err %v", b, err)
	}
}
