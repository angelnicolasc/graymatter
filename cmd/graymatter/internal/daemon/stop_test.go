package daemon

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	bolt "go.etcd.io/bbolt"

	graymatter "github.com/angelnicolasc/graymatter"
	"github.com/angelnicolasc/graymatter/pkg/memory"
	"github.com/angelnicolasc/graymatter/pkg/memory/rpc"
)

func TestStopChecksUnreachableStoreWithoutCreatingIt(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gray.db")
	if stopped, err := Stop(context.Background(), dir, io.Discard); err != nil || stopped {
		t.Fatalf("stop empty directory = %v, %v", stopped, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("stat database after stop = %v", err)
	}
	if err := os.WriteFile(rpc.DiscoveryFilePath(dir), []byte("broken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Stop(context.Background(), dir, io.Discard); err == nil {
		t.Fatal("invalid discovery record reported a confirmed shutdown")
	}
	if err := os.Remove(rpc.DiscoveryFilePath(dir)); err != nil {
		t.Fatal(err)
	}
	db, err := bolt.Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := Stop(context.Background(), dir, io.Discard); err == nil {
		t.Fatal("unreachable daemon with a locked database reported success")
	}
}

func TestStopRecognizesStaleRecordsFromExitedProcess(t *testing.T) {
	dir := t.TempDir()
	ln, cleanup, err := rpc.Listen(dir, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	child := exec.Command(os.Args[0], "-test.run=^$")
	if err := child.Run(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rpc.PIDFilePath(dir), []byte(strconv.Itoa(child.Process.Pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	if stopped, err := Stop(context.Background(), dir, io.Discard); err != nil || stopped {
		t.Fatalf("stop after process exit = %v, %v", stopped, err)
	}
}

func TestStopMalformedDiscoveryRecovery(t *testing.T) {
	dir := t.TempDir()
	path := rpc.DiscoveryFilePath(dir)
	for _, record := range []string{"", "unknown://endpoint\n"} {
		if err := os.WriteFile(path, []byte(record), 0o600); err != nil {
			t.Fatal(err)
		}
		stopped, err := Stop(t.Context(), dir, io.Discard)
		if stopped || !errors.Is(err, rpc.ErrInvalidDiscovery) || !strings.Contains(err.Error(), "remove the discovery file "+path+" only after confirming that no GrayMatter process is running") {
			t.Fatalf("malformed discovery: stopped = %v, err = %v", stopped, err)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != record {
			t.Fatalf("stop changed malformed discovery: %q, %v", data, err)
		}
	}
}

func TestStopRecognizesReusedPIDWithRefusedConnection(t *testing.T) {
	dir := t.TempDir()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	record := "tcp://" + listener.Addr().String() + "\n"
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	// This test process is alive and is not the daemon that wrote the record.
	records := map[string]string{
		rpc.DiscoveryFilePath(dir): record,
		rpc.PIDFilePath(dir):       strconv.Itoa(os.Getpid()),
	}
	for path, value := range records {
		if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if stopped, err := Stop(t.Context(), dir, io.Discard); err != nil || stopped {
		t.Fatalf("stop with a reused PID = %v, %v", stopped, err)
	}
	for path, value := range records {
		if data, err := os.ReadFile(path); err != nil || string(data) != value {
			t.Fatalf("stop changed %s: %q, %v", path, data, err)
		}
	}
}

type stopNotice struct {
	at   time.Time
	text string
}

type stopNoticeLog []stopNotice

func (log *stopNoticeLog) Write(p []byte) (int, error) {
	*log = append(*log, stopNotice{at: time.Now(), text: string(p)})
	return len(p), nil
}

func TestStopWaitNotice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log stopNoticeLog
		if err := waitForStop(t.Context(), func() (bool, error) { return true, nil }, &log); err != nil || len(log) != 0 {
			t.Fatalf("fast stop: err = %v, notices = %v", err, log)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		timer := time.AfterFunc(5*time.Second, cancel)
		defer timer.Stop()
		err := waitForStop(ctx, func() (bool, error) { return false, nil }, &log)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("interrupted wait: %v", err)
		}
		if len(log) != 1 {
			t.Fatalf("expected one notice before cancellation, got %v", log)
		}
		const want = "daemon: waiting for in-flight work to finish (Ctrl-C stops waiting while the daemon keeps shutting down)\n"
		if log[0].text != want {
			t.Fatalf("notice = %q, want %q", log[0].text, want)
		}
		if elapsed := log[0].at.Sub(start); elapsed < 2*time.Second || elapsed > 2050*time.Millisecond {
			t.Fatalf("notice after %v, want 2s to 2.05s", elapsed)
		}
	})
}

type blockedConsolidation struct{ rpc.Backend }

func (blockedConsolidation) MaintenanceOnly() bool { return true }

func (blockedConsolidation) Consolidate(context.Context, string, memory.ConsolidateConfig) error {
	fmt.Fprintln(os.Stdout, "consolidating")
	var release [1]byte
	_, err := io.ReadFull(os.Stdin, release[:])
	return err
}

// This child serves the regular RPC shutdown and holds the real store lock
// until its in-flight consolidation drains. Its parent controls completion
// through stdin, independent of how quickly the OS schedules either process.
func TestStopConsolidationChild(t *testing.T) {
	dir := os.Getenv("GRAYMATTER_TEST_STOP_CHILD_DIR")
	if dir == "" {
		t.Skip("subprocess fixture")
	}
	db, err := bolt.Open(filepath.Join(dir, "gray.db"), 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	srv := rpc.NewServer(blockedConsolidation{}, graymatter.DefaultConfig())
	token, err := rpc.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	srv.SetAuthToken(token)
	host := &Host{stop: func() {
		fmt.Fprintln(os.Stdout, "stopping")
		srv.Stop()
	}}
	mode := os.Getenv("GRAYMATTER_TEST_STOP_MODE")
	if mode == "legacy" {
		// Simulate a stale PID file naming a different, live process.
		srv.RegisterExtra(HostServiceName, struct{ legacyStopHost }{host})
		if err := os.WriteFile(rpc.PIDFilePath(dir), []byte(strconv.Itoa(os.Getppid())), 0o600); err != nil {
			t.Fatal(err)
		}
		defer removePIDFile(dir)
	} else {
		srv.RegisterExtra(HostServiceName, host)
	}
	ln, cleanup, err := rpc.Listen(dir, token)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	fmt.Fprintln(os.Stdout, "ready")
	if err := srv.Serve(ln); err != nil {
		t.Fatal(err)
	}
	if mode == "replacement" {
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(os.Stdout, "released")
		var release [1]byte
		if _, err := io.ReadFull(os.Stdin, release[:]); err != nil {
			t.Fatal(err)
		}
	}
}

type legacyStopHost interface {
	Shutdown(*ShutdownRequest, *ShutdownResponse) error
}

func TestDaemonStopWaitsForConsolidationAndProcessExit(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the CLI binary")
	}
	bin := buildBinary(t)
	for _, mode := range []string{"current", "legacy", "replacement"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestStopConsolidationChild$")
			child.Env = append(os.Environ(), "GRAYMATTER_TEST_STOP_CHILD_DIR="+dir, "GRAYMATTER_TEST_STOP_MODE="+mode)
			out, err := child.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			in, err := child.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			child.Stderr = os.Stderr
			if err := child.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = in.Close()
				cancel()
				_ = child.Wait()
			}()
			lines := bufio.NewScanner(out)
			expect := func(want string) {
				t.Helper()
				if !lines.Scan() || lines.Text() != want {
					t.Fatalf("expected child %q, got %q (%v)", want, lines.Text(), lines.Err())
				}
			}
			expect("ready")
			process, err := watchProcess(child.Process.Pid)
			if err != nil {
				t.Fatal(err)
			}
			defer process.close()
			client := dialTestDaemon(t, dir, connectBudget)
			defer client.Close()
			go func() { _ = client.Consolidate(ctx, "work") }()
			expect("consolidating")

			cmd := exec.CommandContext(ctx, bin, "daemon", "stop", "--dir", dir)
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if cmd.ProcessState == nil {
					cancel()
					_ = cmd.Wait()
				}
			}()
			stopProcess, err := watchProcess(cmd.Process.Pid)
			if err != nil {
				t.Fatal(err)
			}
			defer stopProcess.close()
			expect("stopping")
			if err := checkStoreReleased(dir); err == nil {
				t.Fatal("store write lock released while consolidation is blocked")
			}
			if exited, err := stopProcess.exited(); err != nil || exited {
				t.Fatalf("stop process exited with consolidation blocked = %v, %v", exited, err)
			}
			if _, err := in.Write([]byte{1}); err != nil {
				t.Fatal(err)
			}
			if mode == "replacement" {
				expect("released")
				writer, err := bolt.Open(filepath.Join(dir, "gray.db"), 0o600, &bolt.Options{Timeout: time.Millisecond})
				if err != nil {
					t.Fatal(err)
				}
				defer writer.Close()
				if _, err := in.Write([]byte{1}); err != nil {
					t.Fatal(err)
				}
				if err := cmd.Wait(); err == nil || strings.Contains(stdout.String(), "daemon: stopped") || !strings.Contains(stderr.String(), "another process holds the store lock") {
					t.Fatalf("stop while a replacement holds the store = %v\nstdout: %s\nstderr: %s", err, &stdout, &stderr)
				}
				return
			}
			if err := cmd.Wait(); err != nil || strings.TrimSpace(stdout.String()) != "daemon: stopped" {
				t.Fatalf("daemon stop: %v\nstdout: %s\nstderr: %s", err, &stdout, &stderr)
			}
			if mode == "legacy" {
				const note = "daemon: the older daemon does not report its process ID. The store lock is free. Process exit was not verified."
				if strings.Count(stderr.String(), note+"\n") != 1 {
					t.Fatalf("missing or repeated store-release notice: %q", &stderr)
				}
			} else {
				if exited, err := process.exited(); err != nil || !exited {
					t.Fatalf("process exited when daemon stop returned = %v, %v", exited, err)
				}
			}
			db, err := bolt.Open(filepath.Join(dir, "gray.db"), 0o600, &bolt.Options{Timeout: time.Millisecond})
			if err != nil {
				t.Fatalf("write lock unavailable after daemon stop: %v", err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
