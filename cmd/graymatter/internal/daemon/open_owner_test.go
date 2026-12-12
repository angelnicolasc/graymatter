package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/procidentity"
	"github.com/angelnicolasc/graymatter/pkg/memory"
	bolt "go.etcd.io/bbolt"
)

// TestOpenProgressChild is a subprocess fixture. Each line on stdin publishes
// a phase; closing stdin exits without changing the last record.
func TestOpenProgressChild(t *testing.T) {
	dir := os.Getenv("GRAYMATTER_TEST_OPEN_OWNER")
	if dir == "" {
		t.Skip("subprocess fixture")
	}
	info, err := procidentity.Inspect(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var state OpenState
		if err := json.Unmarshal(scanner.Bytes(), &state); err != nil {
			t.Fatal(err)
		}
		state.PID, state.Started = os.Getpid(), info.Started
		if err := writeOpenJSON(filepath.Join(dir, openProgressFile), state); err != nil {
			t.Fatal(err)
		}
		fmt.Println("published")
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
}
func TestOpenWaitObservesChildDeathBeforeReap(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" && runtime.GOOS != "darwin" {
		t.Skip("requires process identity")
	}
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestOpenProgressChild$")
	cmd.Env = append(os.Environ(), "GRAYMATTER_TEST_OPEN_OWNER="+dir)
	cmd.Stderr = os.Stderr
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = input.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	reader := bufio.NewReader(output)
	publish := func(s OpenState) {
		t.Helper()
		if err := json.NewEncoder(input).Encode(s); err != nil {
			t.Fatal(err)
		}
		if got, err := reader.ReadString('\n'); err != nil || strings.TrimSpace(got) != "published" {
			t.Fatalf("child reply: %q %v", got, err)
		}
	}
	publish(OpenState{Phase: "building", Total: 50})
	state, err := ReadOpenProgress(dir)
	if err != nil || !state.Live() {
		t.Fatalf("owner: %+v %v", state, err)
	}
	recycled := state
	recycled.Started++
	if recycled.Live() {
		t.Fatal("accepted a recycled PID")
	}
	if err := os.WriteFile(filepath.Join(dir, "daemon.log"), []byte("fixture: child ended\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w, err := newOpenWait(dir, openConnect, OpenIntent{Quiet: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	w.spawn = func(context.Context) error { t.Fatal("spawned a second child"); return nil }
	w.dial = func(context.Context) (*Client, error) {
		t.Fatal("dialed while owner record was active")
		return nil, errors.New("unexpected dial")
	}
	now := time.Now()
	w.now = func() time.Time { return now }
	polls := 0
	w.sleep = func(context.Context, time.Duration) error {
		polls++
		switch polls {
		case 1, 2, 3:
			now = now.Add(9 * time.Second)
			publish(OpenState{Phase: "building", Done: polls, Total: 50})
		case 4:
			if err := input.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := io.Copy(io.Discard, reader); err != nil {
				t.Fatal(err)
			}
			// Keep cmd's process handle open on Windows and deliberately leave the
			// child unreaped on Unix until the owner observation above has concluded.
			limit := time.Now().Add(3 * time.Second)
			for state.Live() && time.Now().Before(limit) {
				time.Sleep(time.Millisecond)
			}
		default:
			t.Fatal("did not stop at the first poll after process exit")
		}
		return nil
	}
	_, _, err = w.run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "stopped during building") || !strings.Contains(err.Error(), "fixture: child ended") || polls != 4 {
		t.Fatalf("result: %v, sleeps %d", err, polls)
	}
}

func TestOpenReadyWithReader(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" && runtime.GOOS != "darwin" {
		t.Skip("requires process identity")
	}
	dir := t.TempDir()
	o := NewOpenOwner(dir, nil)
	if err := o.Progress(memory.OpenProgress{Phase: "building"}); err != nil {
		t.Fatal(err)
	}
	reader, err := os.Open(filepath.Join(dir, openProgressFile))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if err := o.Ready(); err != nil {
		t.Fatal(err)
	}
	s, err := ReadOpenProgress(dir)
	if runtime.GOOS == "windows" {
		if err != nil || s.Phase != "ready" {
			t.Fatalf("Windows reader did not retain terminal ready: %+v %v", s, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ready file: %+v %v", s, err)
	}
}
func TestOpenStopTracksChangingPhase(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		direct, release, exit bool
		want                  string
	}{
		{"direct store released", true, true, false, ""},
		{"direct store locked", true, false, false, "gray.db is still locked"},
		{"daemon exited", false, false, true, ""},
		{"daemon still running", false, false, false, "PID 42 is still running"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := newOpenScenario(t, "migrating")
			sc.state.Direct = tc.direct
			sc.w.mode = openStop
			requests, probes := 0, 0
			sc.w.directReleased = func() (bool, error) { probes++; return tc.release && sc.sleeps >= 4, nil }
			sc.w.requestStop = func(s OpenState) error {
				if s.Phase != "reembedding" || s.PID != 42 {
					t.Fatal(s)
				}
				requests++
				return nil
			}
			sc.step = func() {
				switch sc.sleeps {
				case 1:
					sc.state.Phase = "building"
				case 2:
					sc.state.Phase = "reembedding"
				case 3:
					sc.state.Phase = "paused"
				case 4:
					sc.alive = !tc.exit
				}
			}
			_, s, err := sc.w.run(context.Background())
			if s.Phase != "paused" || requests != 1 || sc.spawns != 0 || (probes != 0) != tc.direct {
				t.Fatalf("state %+v, requests %d, probes %d, spawns %d", s, requests, probes, sc.spawns)
			}
			if (err == nil) != (tc.want == "") || (err != nil && !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("stop %v, want %q", err, tc.want)
			}
		})
	}
}

func TestDirectOpenStopChecksWriterLock(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gray.db")
	if _, err := directStoreReleased(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("absent store: %v", err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("probe created gray.db: %v", err)
	}
	db, err := bolt.Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if released, err := directStoreReleased(dir); err != nil || released {
		t.Fatalf("writer lock: %v %v", released, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if released, err := directStoreReleased(dir); err != nil || !released {
		t.Fatalf("released store: %v %v", released, err)
	}
}

func TestOpenOwnerDiscardsStaleRequests(t *testing.T) {
	info, err := procidentity.Inspect(os.Getpid())
	if errors.Is(err, errors.ErrUnsupported) {
		t.Skip(err)
	}
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	stale := OpenState{PID: os.Getpid(), Started: info.Started + 1}
	path := openCancelPath(dir, stale)
	if err := writeOpenJSON(path, stale); err != nil {
		t.Fatal(err)
	}
	o := NewOpenOwner(dir, nil)
	if err := o.Progress(memory.OpenProgress{Phase: "reembedding", Provider: "ollama", Total: 1, Adopted: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale request still present: %v", err)
	}
	if err := o.Defer(); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadOpenProgress(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deferred owner left an active marker: %v", err)
	}
}
func TestOpenRecordPreservesOtherLinks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "copy")
	original := filepath.Join(dir, "original")
	if err := os.WriteFile(original, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(original, path); err != nil {
		t.Skipf("hard links unavailable: %v", err)
	}
	if err := writeOpenJSON(path, OpenState{Phase: "building"}); err == nil {
		t.Fatal("overwrote a record with another link")
	}
	if got, err := os.ReadFile(original); err != nil || string(got) != "keep" {
		t.Fatalf("original content %q, err %v", got, err)
	}
}

func TestOpenRecordRejectsDirectoryAndOversizedRequest(t *testing.T) {
	dir := t.TempDir()
	if _, err := readOpenRecord(dir, 1024); !errors.Is(err, errInvalidOpenState) {
		t.Fatalf("nonregular entry: %v", err)
	}
	path := filepath.Join(dir, "request")
	if err := os.WriteFile(path, make([]byte, 1025), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readOpenRecord(path, 1024); !errors.Is(err, errInvalidOpenState) {
		t.Fatalf("oversized request: %v", err)
	}
}
