package daemon

import (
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

type failedProviderCheck struct{}

func (failedProviderCheck) Error() string             { return "provider is unavailable" }
func (failedProviderCheck) OpenFailureReason() string { return "provider_check" }

func TestProviderCheckFailureEndsCurrentWait(t *testing.T) {
	sc := newOpenScenario(t, "")
	sc.err = os.ErrNotExist
	sc.step = func() {
		sc.err = nil
		sc.state.Phase = "reembedding"
		sc.state.Provider = "ollama"
		sc.state.Scanning = true
		sc.state.Deadline = sc.now.Add(30 * time.Second)
		if sc.sleeps == 2 {
			sc.state.Phase, sc.state.Reason = "failed", "provider_check"
			sc.state.Deadline = time.Time{}
		}
	}
	if err := os.WriteFile(filepath.Join(sc.w.dir, "daemon.log"), []byte("ollama pull sample\n"), 0600); err != nil {
		t.Fatal(err)
	}
	err := sc.run()
	if err == nil || !strings.Contains(err.Error(), "provider check failed for ollama") ||
		!strings.Contains(err.Error(), "ollama pull sample") || sc.spawns != 1 || sc.dials != 1 || sc.sleeps != 2 {
		t.Fatalf("err=%v spawns=%d dials=%d sleeps=%d", err, sc.spawns, sc.dials, sc.sleeps)
	}
	if sc.output.Len() != 0 {
		t.Fatalf("provider check advertised an uncommitted count: %q", sc.output.String())
	}
}

func TestProviderWaitSeparatesChecksScansAndConversions(t *testing.T) {
	for _, elapsed := range []time.Duration{29900 * time.Millisecond, 30100 * time.Millisecond, 91 * time.Second} {
		t.Run(elapsed.String(), func(t *testing.T) {
			sc := newOpenScenario(t, "reembedding")
			sc.state.Scanning = true
			sc.state.Provider = "ollama"
			sc.state.Deadline = sc.now.Add(30 * time.Second)
			if elapsed > 30*time.Second {
				sc.state.Deadline = sc.now.Add(91500 * time.Millisecond)
			}
			sc.step = func() {
				switch sc.sleeps {
				case 1:
					sc.now = sc.now.Add(elapsed - time.Second)
				case 2:
					sc.state.Deadline = time.Time{}
					sc.state.Visited = 12000
				case 3:
					sc.state.Visited = 30000
				case 4:
					sc.state.Scanning, sc.state.Adopted, sc.state.Visited = false, true, 0
					sc.state.Done, sc.state.Total = 0, 2
					sc.state.Deadline = sc.now.Add(30 * time.Second)
				case 5:
					sc.state.Done = 1
					sc.state.Deadline = sc.now.Add(30 * time.Second)
				case 6:
					sc.state.Phase, sc.available = "ready", true
				}
			}
			if err := sc.run(); err != nil || sc.spawns != 0 || sc.dials != 1 {
				t.Fatalf("err=%v spawns=%d dials=%d", err, sc.spawns, sc.dials)
			}
			if got := sc.output.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "(2 facts)") || strings.Contains(got, "30,000") {
				t.Fatalf("wrong conversion notice: %q", got)
			}
		})
	}
}

func TestStopBeforeAndAfterProviderAdoption(t *testing.T) {
	if _, err := procidentity.Inspect(os.Getpid()); errors.Is(err, errors.ErrUnsupported) {
		t.Skip(err)
	} else if err != nil {
		t.Fatal(err)
	}
	for _, adopted := range []bool{false, true} {
		t.Run(fmt.Sprintf("adopted=%t", adopted), func(t *testing.T) {
			dir := t.TempDir()
			owner := NewOpenOwner(dir, nil)
			p := memory.OpenProgress{
				Phase: "reembedding", Provider: "ollama:sample", Previous: "openai",
				Scanning: !adopted, Adopted: adopted, Total: 3, Done: 1,
			}
			if err := owner.Progress(p); err != nil {
				t.Fatal(err)
			}
			s, err := ReadOpenProgress(dir)
			if err != nil || s.Previous != "openai" {
				t.Fatalf("missing previous family: %+v, %v", s, err)
			}
			if !adopted && !strings.Contains(s.Description(), "examined") {
				t.Fatalf("scan looked like a conversion: %q", s.Description())
			}
			if err := RequestOpenStop(dir, s); err != nil {
				t.Fatal(err)
			}
			p.Done++
			err = owner.Progress(p)
			if adopted && !errors.Is(err, ErrOpenPaused) || !adopted && !errors.Is(err, ErrOpenCanceled) {
				t.Fatalf("wrong cancellation outcome: %v", err)
			}
			if err := owner.Fail(err); err != nil {
				t.Fatal(err)
			}
			s, err = ReadOpenProgress(dir)
			if err != nil || !s.Deadline.IsZero() {
				t.Fatalf("terminal state: %+v, %v", s, err)
			}
			if adopted {
				if s.Phase != "paused" || !strings.Contains(s.Description(), "1 fact left") || !strings.Contains(s.Description(), "GRAYMATTER_EMBEDDING=openai") {
					t.Fatalf("pause: %+v", s)
				}
			} else if s.Phase != "failed" || !s.Canceled || strings.Contains(s.Description(), "facts left") {
				t.Fatalf("pre-adoption cancellation: %+v", s)
			}
		})
	}
}

func TestFailedProviderCheckPreservesEarlierPause(t *testing.T) {
	if _, err := procidentity.Inspect(os.Getpid()); errors.Is(err, errors.ErrUnsupported) {
		t.Skip(err)
	} else if err != nil {
		t.Fatal(err)
	}
	for _, paused := range []bool{false, true} {
		t.Run(fmt.Sprintf("paused=%t", paused), func(t *testing.T) {
			dir := t.TempDir()
			if paused {
				old := OpenState{PID: 42, Started: 1, Phase: "paused", Provider: "ollama", Previous: "voyage", Done: 2, Total: 5}
				if err := writeOpenJSON(filepath.Join(dir, openProgressFile), old); err != nil {
					t.Fatal(err)
				}
			}
			owner := NewOpenOwner(dir, nil)
			p := memory.OpenProgress{Phase: "reembedding", Provider: "openai", Scanning: true, Deadline: time.Now().Add(30 * time.Second)}
			if err := owner.Progress(p); err != nil {
				t.Fatal(err)
			}
			var logged string
			owner.logf = func(format string, args ...any) {
				state, err := ReadOpenProgress(dir)
				if err != nil || state.Phase != "reembedding" {
					t.Fatalf("terminal state preceded the check diagnostic: %+v, %v", state, err)
				}
				logged += fmt.Sprintf(format, args...)
			}
			if err := owner.Fail(fmt.Errorf("private context: %w", failedProviderCheck{})); err != nil {
				t.Fatal(err)
			}
			if logged != "daemon: provider is unavailable" {
				t.Fatalf("unexpected check diagnostic: %q", logged)
			}
			s, err := ReadOpenProgress(dir)
			if err != nil || s.Reason != "provider_check" || !s.Deadline.IsZero() {
				t.Fatalf("terminal check: %+v, %v", s, err)
			}
			if paused {
				if s.Phase != "paused" || s.Previous != "voyage" || s.Provider != "ollama" || s.Done != 2 || s.Total != 5 {
					t.Fatalf("lost prior pause: %+v", s)
				}
			} else if s.Phase != "failed" || s.Provider != "openai" {
				t.Fatalf("wrong failed check: %+v", s)
			}
		})
	}
}

func TestProviderFailureDuringResume(t *testing.T) {
	if _, err := procidentity.Inspect(os.Getpid()); errors.Is(err, errors.ErrUnsupported) {
		t.Skip(err)
	} else if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, provider string
		done           int
		keep           bool
	}{
		{"first call failed", "ollama:current", 0, true},
		{"different destination", "openai", 0, false},
		{"first conversion committed", "ollama:current", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			old := OpenState{PID: 42, Started: 1, Phase: "paused", Provider: "ollama:original", Previous: "voyage", Done: 2, Total: 5}
			if err := writeOpenJSON(filepath.Join(dir, openProgressFile), old); err != nil {
				t.Fatal(err)
			}
			owner := NewOpenOwner(dir, nil)
			p := memory.OpenProgress{Phase: "reembedding", Provider: tc.provider, Adopted: true, Scanning: true, Done: 10, Total: 10}
			if err := owner.Progress(p); err != nil {
				t.Fatal(err)
			}
			p.Scanning, p.Done, p.Total = false, 0, 3
			if err := owner.Progress(p); err != nil {
				t.Fatal(err)
			}
			p.Deadline = time.Now().Add(30 * time.Second)
			if err := owner.Progress(p); err != nil {
				t.Fatal(err)
			}
			p.Deadline, p.Done = time.Time{}, tc.done
			if err := owner.Progress(p); err != nil {
				t.Fatal(err)
			}
			p.Unavailable = true
			err := owner.Progress(p)
			if !tc.keep {
				if err != nil {
					t.Fatalf("stale pause blocked the active conversion: %v", err)
				}
				if err := owner.Ready(); err != nil {
					t.Fatal(err)
				}
				return
			}
			var deferred *OpenDeferredError
			if !errors.As(err, &deferred) {
				t.Fatalf("expected a deferral: %v", err)
			}
			if err := owner.Fail(errors.Join(memory.ErrOpenAborted, err)); err != nil {
				t.Fatal(err)
			}
			st, err := ReadOpenProgress(dir)
			if err != nil || st.Phase != "paused" || st.Reason != "provider_unavailable" || !st.Deadline.IsZero() ||
				st.Provider != old.Provider || st.Previous != old.Previous || st.Total != old.Total || st.Done != old.Done {
				t.Fatalf("lost original pause: %+v, %v", st, err)
			}
			if (OpenIntent{}).Check(st) == nil {
				t.Fatal("passive open could resume a failed conversion")
			}
		})
	}
}

func TestClientRechecksPauseAtWriterLock(t *testing.T) {
	if _, err := procidentity.Inspect(os.Getpid()); errors.Is(err, errors.ErrUnsupported) {
		t.Skip(err)
	} else if err != nil {
		t.Fatal(err)
	}
	pause := OpenState{Phase: "paused", PID: 42, Started: 1, Provider: "ollama:sample", Total: 8, Done: 2}
	replaced := pause
	replaced.Started++
	sameFamily := pause
	sameFamily.Provider = "openai:sample"
	command := OpenIntent{ResumePaused: true}
	change := OpenIntent{ExplicitFamily: "openai:another-model"}
	for _, tc := range []struct {
		name          string
		intent        OpenIntent
		initial, lock OpenState
		allow         bool
	}{
		{"passive", OpenIntent{}, OpenState{}, pause, false},
		{"new pause", command, OpenState{}, pause, false},
		{"new owner", command, pause, replaced, false},
		{"same family", change, pause, sameFamily, false},
		{"command", command, pause, pause, true},
		{"different family", change, pause, pause, true},
	} {
		for _, direct := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/direct=%t", tc.name, direct), func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, openProgressFile)
				owner := NewOpenOwner(dir, nil)
				if direct {
					owner = NewDirectOpenOwner(dir, nil)
					if tc.initial.Phase != "" {
						if err := writeOpenJSON(path, tc.initial); err != nil {
							t.Fatal(err)
						}
					}
					if err := owner.WaitForOpen(t.Context(), tc.intent); err != nil {
						t.Fatal(err)
					}
				} else {
					sc := newOpenScenario(t, tc.initial.Phase)
					sc.state, sc.w.intent = tc.initial, tc.intent
					if tc.initial.Phase == "" {
						sc.err = os.ErrNotExist
					}
					sc.step = func() { sc.available = true }
					if err := sc.run(); err != nil || sc.spawns != 1 {
						t.Fatalf("initial wait: %v, spawns: %d", err, sc.spawns)
					}
					owner.policy = sc.w.policy
				}
				if err := writeOpenJSON(path, tc.lock); err != nil {
					t.Fatal(err)
				}
				err := owner.Progress(memory.OpenProgress{Phase: "opening"})
				if tc.allow {
					if err != nil {
						t.Fatal(err)
					}
					if err := owner.Ready(); err != nil {
						t.Fatal(err)
					}
					return
				}
				var deferred *OpenDeferredError
				if !errors.As(err, &deferred) || deferred.State != tc.lock {
					t.Fatalf("writer ignored a pause: %v", err)
				}
				if err := owner.Fail(err); err != nil {
					t.Fatal(err)
				}
				if state, err := ReadOpenProgress(dir); err != nil || state != tc.lock {
					t.Fatalf("unauthorized writer changed the record: %+v, %v", state, err)
				}
			})
		}
	}
	if err := (PausePolicy{}).check(pause); err != nil {
		t.Fatalf("manually started service refused to resume: %v", err)
	}
}

func TestProviderWatchExpiresAtGraceBoundary(t *testing.T) {
	start := time.Unix(1, 0)
	for _, budget := range []time.Duration{30 * time.Second, 91500 * time.Millisecond} {
		watch := ownerWatch{}
		watch.observe(OpenState{Phase: "reembedding", Deadline: start.Add(budget)}, start)
		edge := start.Add(budget + 5*time.Second)
		if watch.expired(edge.Add(-time.Nanosecond)) || !watch.expired(edge) || !watch.expired(edge.Add(time.Nanosecond)) {
			t.Errorf("wrong grace boundary with budget %s", budget)
		}
	}
}
