package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/procidentity"
	"github.com/angelnicolasc/graymatter/pkg/memory"
)

type openScenario struct {
	w                     *openWait
	state                 OpenState
	now                   time.Time
	err                   error
	sleeps, dials, spawns int
	available, alive      bool
	step                  func()
	output                bytes.Buffer
}

func newOpenScenario(t *testing.T, phase string) *openScenario {
	t.Helper()
	sc := &openScenario{now: time.Unix(20, 0), alive: true, state: OpenState{PID: 42, Started: 1, Phase: phase, Total: 30000}}
	sc.w = &openWait{dir: t.TempDir(), read: func() (OpenState, error) { return sc.state, sc.err }, live: func(s OpenState) bool { return sc.alive },
		notices: openNotices{since: sc.now, writer: &sc.output}, now: func() time.Time { return sc.now },
		spawn: func(context.Context) error { sc.spawns++; return nil },
		dial: func(ctx context.Context) (*Client, error) {
			sc.dials++
			if sc.available {
				return &Client{}, nil
			}
			return nil, os.ErrNotExist
		},
		sleep: func(ctx context.Context, _ time.Duration) error {
			sc.sleeps++
			if sc.sleeps > 130 {
				return errors.New("unexpected unbounded wait")
			}
			sc.now = sc.now.Add(time.Second)
			if sc.step != nil {
				sc.step()
			}
			return ctx.Err()
		},
	}
	return sc
}
func (sc *openScenario) run() error { _, _, err := sc.w.run(context.Background()); return err }

func TestOpenWaitTracksProgressAndPrintsEachNoticeOnce(t *testing.T) {
	for _, resumed := range []bool{false, true} {
		t.Run(fmt.Sprintf("resumed_%v", resumed), func(t *testing.T) {
			sc := newOpenScenario(t, "migrating")
			sc.state.Resumed = resumed
			sc.step = func() {
				switch {
				case sc.sleeps < 16:
					sc.state.Done++
				case sc.sleeps < 50:
					sc.state.Phase = "building"
					sc.state.Done++
				case sc.sleeps < 53:
					sc.state.Phase = "reembedding"
					sc.state.Scanning = true
					sc.state.Provider = "ollama"
				case sc.sleeps == 53:
					sc.state.Scanning = false
					sc.state.Total = 1
					sc.state.Done = 0
				case sc.sleeps == 54:
					sc.state.Phase = "ready"
				case sc.sleeps == 61:
					sc.available = true
				}
			}
			if err := sc.run(); err != nil {
				t.Fatal(err)
			}
			if sc.spawns != 0 || sc.dials != 8 {
				t.Fatalf("spawned %d; dialed %d", sc.spawns, sc.dials)
			}
			first := "graymatter: optimizing the memory store, one time only (30,000 facts). This may take a moment...\n"
			if resumed {
				first = "graymatter: finishing the memory store optimization (30,000 facts left). This may take a moment...\n"
			}
			want := first + "graymatter: re-embedding the memory store with ollama (1 fact). This may take a while...\n"
			if got := sc.output.String(); got != want {
				t.Fatalf("notices = %q, want %q", got, want)
			}
		})
	}
}
func TestOpenWaitDeadlineAndStall(t *testing.T) {
	for _, d := range []time.Duration{0, 29900 * time.Millisecond, 30100 * time.Millisecond, 91 * time.Second} {
		t.Run(d.String(), func(t *testing.T) {
			sc := newOpenScenario(t, "reembedding")
			if d > 0 {
				sc.state.Deadline = sc.now.Add(d)
			}
			// Poll each boundary, including one nanosecond before and at expiry.
			expires := sc.now.Add(hostCallTimeout)
			if d > 0 {
				expires = sc.state.Deadline.Add(5 * time.Second)
			}
			sc.step = func() {
				if sc.sleeps == 1 {
					sc.now = expires.Add(-time.Nanosecond)
				} else {
					sc.now = expires
				}
			}
			err := sc.run()
			if err == nil || !strings.Contains(err.Error(), "PID 42") || !strings.Contains(err.Error(), "terminate") || sc.sleeps != 2 || sc.spawns != 0 {
				t.Fatalf("result: %v, polls %d, spawned %d", err, sc.sleeps, sc.spawns)
			}
		})
	}
}
func TestOpenWaitPartialAndTerminalStates(t *testing.T) {
	for _, tc := range []struct {
		name, initial, end     string
		dead, missing, connect bool
		spawn                  int
		want                   string
	}{
		{"stale ready", "ready", "", false, false, true, 1, ""},
		{"initial failed", "failed", "", false, false, true, 1, ""},
		{"initial dead", "building", "", true, false, true, 1, ""},
		{"failed while waiting", "building", "failed", false, false, false, 0, "failed while opening"},
		{"pause while waiting", "building", "paused", false, false, false, 0, "is paused"},
		{"owner died", "building", "", true, false, false, 0, "stopped during building"},
		{"lost record", "building", "", false, true, false, 0, "stopped during building"},
		{"lost ready record", "building", "", false, true, true, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := newOpenScenario(t, tc.initial)
			if tc.name == "initial dead" {
				sc.alive = false
			}
			if tc.initial == "failed" {
				sc.state.Reason = "error"
			}
			sc.step = func() {
				if sc.sleeps == 1 && tc.spawn == 0 {
					sc.err = errInvalidOpenState
					return
				}
				sc.err = nil
				if tc.end != "" {
					sc.state.Phase = tc.end
					sc.state.Reason = "error"
				}
				if tc.dead {
					sc.alive = false
				}
				if tc.missing {
					sc.err = os.ErrNotExist
				}
				sc.available = tc.connect
			}
			err := sc.run()
			if (err == nil) != (tc.want == "") || (err != nil && !strings.Contains(err.Error(), tc.want)) || sc.spawns != tc.spawn {
				t.Fatalf("err %v, spawn %d, expected %q and %d", err, sc.spawns, tc.want, tc.spawn)
			}
		})
	}
}
func TestOpenIntentAndCallerDeadline(t *testing.T) {
	for _, tc := range []struct {
		name   string
		intent OpenIntent
		resume bool
	}{
		{"default", OpenIntent{}, false}, {"listed command", OpenIntent{ResumePaused: true}, true},
		{"same provider", OpenIntent{ExplicitFamily: "ollama"}, false}, {"different provider", OpenIntent{ExplicitFamily: "openai"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := newOpenScenario(t, "paused")
			sc.state.Provider = "ollama"
			sc.w.intent = tc.intent
			sc.step = func() { sc.available = true }
			err := sc.run()
			var de *OpenDeferredError
			if tc.resume {
				if err != nil || sc.spawns != 1 {
					t.Fatalf("err %v, spawned %d", err, sc.spawns)
				}
			} else if !errors.As(err, &de) || de.State.Phase != "paused" || sc.spawns != 0 {
				t.Fatalf("err %v, spawned %d", err, sc.spawns)
			}
		})
	}
	sc := newOpenScenario(t, "building")
	sc.w.intent.DeferLong = true
	if err := sc.run(); err == nil || sc.sleeps != 10 {
		t.Fatalf("short phase exceeded hook budget: %v, sleeps %d", err, sc.sleeps)
	}
	sc = newOpenScenario(t, "building")
	sc.w.intent.DeferLong = true
	sc.step = func() { sc.state.Phase = "migrating" }
	var de *OpenDeferredError
	if err := sc.run(); !errors.As(err, &de) || de.State.Phase != "migrating" || sc.spawns != 0 {
		t.Fatalf("long phase: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	sc = newOpenScenario(t, "migrating")
	sc.step = cancel
	if _, _, err := sc.w.run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	ctx, stop := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer stop()
	if _, err := ConnectContext(ctx, t.TempDir()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}
func TestOpenProgressRecord(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, openProgressFile)
	for _, bad := range []string{"", "{", `{"pid":1,"started":1,"phase":"building","done":0,"total":2,"resumed":false}x`, `{"pid":1,"started":1,"phase":"building","total":2,"resumed":false}`, `{"pid":1,"started":1,"phase":"building","done":null,"total":2,"resumed":false}`, `{"pid":1,"started":1,"phase":"failed","done":0,"total":2,"resumed":false}`} {
		if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadOpenProgress(dir); !errors.Is(err, errInvalidOpenState) {
			t.Fatalf("bad record %q: %v", bad, err)
		}
	}
	if err := os.WriteFile(path, []byte(`{"pid":1,"started":1,"phase":"new-phase","done":0,"total":2,"resumed":false,"extra":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if s, err := ReadOpenProgress(dir); err != nil || s.Phase != "new-phase" {
		t.Fatalf("future state: %+v, %v", s, err)
	}
}
func TestOpenOwnerRewritesAndFinishes(t *testing.T) {
	info, err := procidentity.Inspect(os.Getpid())
	if errors.Is(err, errors.ErrUnsupported) {
		t.Skip(err)
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, adopted := range []bool{true, false} {
		t.Run(fmt.Sprintf("adopted_%v", adopted), func(t *testing.T) {
			dir := t.TempDir()
			o := NewOpenOwner(dir, nil)
			if err := o.Fail(errors.New("lost lock")); err != nil {
				t.Fatal(err)
			}
			if _, err := ReadOpenProgress(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("loser wrote record: %v", err)
			}
			p := memory.OpenProgress{Phase: "reembedding", Provider: "ollama", Total: 10, Adopted: adopted}
			if err := o.Progress(p); err != nil {
				t.Fatal(err)
			}
			s, err := ReadOpenProgress(dir)
			if err != nil || s.PID != os.Getpid() || s.Started != info.Started || !s.Live() {
				t.Fatalf("owner: %+v %v", s, err)
			}
			reader, err := os.Open(filepath.Join(dir, openProgressFile))
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			p.Deadline = time.Now().UTC().Add(time.Minute)
			if err := o.Progress(p); err != nil {
				t.Fatal(err)
			}
			if s, err = ReadOpenProgress(dir); err != nil || !s.Deadline.Equal(p.Deadline) {
				t.Fatalf("deadline: %+v %v", s, err)
			}
			if err := RequestOpenStop(dir, s); err != nil {
				t.Fatal(err)
			}
			want, phase := ErrOpenPaused, "paused"
			if !adopted {
				want, phase = ErrOpenCanceled, "failed"
			}
			if err := o.Progress(p); !errors.Is(err, want) {
				t.Fatalf("cancel: %v", err)
			}
			if err := o.Fail(fmt.Errorf("open failed: %w", want)); err != nil {
				t.Fatal(err)
			}
			if s, err = ReadOpenProgress(dir); err != nil || s.Phase != phase || (!adopted && !s.Canceled) {
				t.Fatalf("final: %+v, %v", s, err)
			}
		})
	}
}

func TestOpenNoticesWaitForThresholdAndKnownTotal(t *testing.T) {
	start := time.Unix(1, 0)
	var output bytes.Buffer
	n := openNotices{since: start, writer: &output}
	s := OpenState{Phase: "reembedding", Provider: "ollama", Scanning: true}
	n.update(start.Add(time.Second-time.Nanosecond), s)
	n.update(start.Add(time.Second), s)
	if output.Len() != 0 {
		t.Fatal(output.String())
	}
	s.Scanning = false
	s.Total = 1
	n.update(start.Add(time.Second), s)
	n.update(start.Add(2*time.Second), s)
	if strings.Count(output.String(), "re-embedding") != 1 || !strings.Contains(output.String(), "(1 fact)") {
		t.Fatal(output.String())
	}
}

func TestOpenWaitRecoversInitiallyTornRecord(t *testing.T) {
	sc := newOpenScenario(t, "")
	sc.err = errInvalidOpenState
	sc.step = func() {
		if sc.spawns > 0 {
			sc.err = nil
			sc.state.Phase = "ready"
			sc.available = true
		}
	}
	if err := sc.run(); err != nil || sc.spawns != 1 {
		t.Fatalf("could not recover a torn marker: %v, spawns %d", err, sc.spawns)
	}
}

func TestOpenWaitTracksLocalReembeddingVisits(t *testing.T) {
	sc := newOpenScenario(t, "reembedding")
	sc.state.Done, sc.state.Total = 1, 1
	before := sc.state
	sc.state.Visited++
	if sc.state.shouldWrite(before, time.Millisecond) || !sc.state.shouldWrite(before, time.Second) {
		t.Fatal("visits must be throttled independently from a complete conversion count")
	}
	sc.step = func() {
		sc.state.Visited++
		if sc.sleeps == 45 {
			sc.state.Phase = "ready"
			sc.available = true
		}
	}
	if err := sc.run(); err != nil || sc.sleeps != 45 || sc.spawns != 0 {
		t.Fatalf("err %v, sleeps %d, spawns %d", err, sc.sleeps, sc.spawns)
	}
}
func TestOpenWaitExplainsDirectOwnerWithoutListener(t *testing.T) {
	sc := newOpenScenario(t, "building")
	sc.state.Direct = true
	sc.step = func() { sc.err = os.ErrNotExist }
	if err := sc.run(); err == nil || !strings.Contains(err.Error(), "direct store owner PID 42") || strings.Contains(err.Error(), "stopped during") {
		t.Fatalf("unexpected error: %v", err)
	}
}
func TestAdoptedScanPublishesFinalCountBeforePause(t *testing.T) {
	if _, err := procidentity.Inspect(os.Getpid()); errors.Is(err, errors.ErrUnsupported) {
		t.Skip(err)
	} else if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	o := NewDirectOpenOwner(dir, nil)
	p := memory.OpenProgress{Phase: "reembedding", Scanning: true, Adopted: true, Done: 900, Total: 1000}
	if err := o.Progress(p); err != nil {
		t.Fatal(err)
	}
	s, err := ReadOpenProgress(dir)
	if err != nil || !s.Direct {
		t.Fatalf("direct progress: %+v, %v", s, err)
	}
	if err := RequestOpenStop(dir, s); err != nil {
		t.Fatal(err)
	}
	if err := o.Progress(p); err != nil {
		t.Fatalf("stopped before establishing the count: %v", err)
	}
	p.Scanning, p.Done, p.Total = false, 0, 2
	if err := o.Progress(p); !errors.Is(err, ErrOpenPaused) {
		t.Fatalf("final-count stop: %v", err)
	}
	if err := o.Fail(ErrOpenPaused); err != nil {
		t.Fatal(err)
	}
	s, err = ReadOpenProgress(dir)
	if err != nil || s.Total != 2 || s.Done != 0 || s.Phase != "paused" {
		t.Fatalf("wrong pause: %+v %v", s, err)
	}
}
