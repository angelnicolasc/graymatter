//go:build windows

package daemon

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestOpenWaitWindowsReadyRemoval(t *testing.T) {
	denied := &os.PathError{Op: "CreateFile", Err: windows.ERROR_ACCESS_DENIED}
	for _, tc := range []struct {
		name       string
		conflict   error
		next       string
		want       string
		wantReads  int
		wantSpawns int
		wantDials  int
	}{
		{"cold start", windows.ERROR_ACCESS_DENIED, "missing", "", 3, 1, 2},
		{"observed opening", windows.ERROR_SHARING_VIOLATION, "missing", "", 3, 0, 1},
		{"retained marker", denied, "ready", "", 3, 0, 1},
		{"pause", denied, "paused", "is paused", 3, 0, 0},
		{"failure", denied, "failed", "failed while opening", 3, 0, 0},
		{"owner change", denied, "replacement", "stopped during building", 3, 0, 0},
		{"persistent conflict", windows.ERROR_SHARING_VIOLATION, "denied", "denied", 3, 0, 0},
		{"another conflict after progress", denied, "building", "denied", 4, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := newOpenScenario(t, "building")
			sc.w.intent = OpenIntent{Quiet: true, DeferLong: true}
			reads := 0
			sc.w.read = func() (OpenState, error) {
				reads++
				switch reads {
				case 1:
					if tc.wantSpawns != 0 {
						return OpenState{}, os.ErrNotExist
					}
					return sc.state, nil
				case 2:
					return OpenState{}, tc.conflict
				case 3:
					sc.available = true
					switch tc.next {
					case "missing":
						return OpenState{}, os.ErrNotExist
					case "denied":
						return OpenState{}, denied
					case "replacement":
						sc.state.Started++
					case "failed":
						sc.state.Phase, sc.state.Reason = "failed", "error"
					default:
						sc.state.Phase = tc.next
					}
					return sc.state, nil
				default:
					return OpenState{}, denied
				}
			}
			err := sc.run()
			if reads != tc.wantReads || sc.spawns != tc.wantSpawns || sc.dials != tc.wantDials {
				t.Fatalf("err=%v reads=%d spawns=%d dials=%d", err, reads, sc.spawns, sc.dials)
			}
			switch tc.want {
			case "":
				if err != nil {
					t.Fatal(err)
				}
			case "denied":
				if err != denied {
					t.Fatalf("lost the final read error: %v", err)
				}
			default:
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("got %v, want %q", err, tc.want)
				}
			}
		})
	}
}

func TestOpenWaitWindowsConflictBoundaries(t *testing.T) {
	for _, tc := range []string{"first read", "direct", "stop", "direct owner", "other error", "read handle", "budget", "canceled"} {
		t.Run(tc, func(t *testing.T) {
			sc := newOpenScenario(t, "building")
			var conflict error = windows.ERROR_ACCESS_DENIED
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			wantReads := 2
			switch tc {
			case "first read":
				wantReads = 1
			case "direct":
				sc.w.mode = openDirect
			case "stop":
				sc.w.mode = openStop
			case "direct owner":
				sc.state.Direct = true
			case "other error":
				conflict = windows.ERROR_INVALID_PARAMETER
			case "read handle":
				conflict = &os.PathError{Op: "read", Err: windows.ERROR_ACCESS_DENIED}
			case "budget":
				sc.step = func() { sc.now = sc.now.Add(connectBudget - time.Second) }
			}
			reads := 0
			sc.w.read = func() (OpenState, error) {
				reads++
				if reads == 1 && tc != "first read" {
					return sc.state, nil
				}
				if tc == "canceled" {
					cancel()
				}
				return OpenState{}, conflict
			}
			want := conflict
			if tc == "canceled" {
				want = context.Canceled
			}
			_, _, err := sc.w.run(ctx)
			if !errors.Is(err, want) || reads != wantReads || sc.spawns != 0 || sc.dials != 0 {
				t.Fatalf("err=%v reads=%d spawns=%d dials=%d", err, reads, sc.spawns, sc.dials)
			}
		})
	}
}

func TestOpenWaitWindowsConflictDeadlines(t *testing.T) {
	for _, tc := range []struct {
		name       string
		slowRead   bool
		wantSleeps int
	}{
		{"slow read", true, 1},
		{"late wake", false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := newOpenScenario(t, "building")
			sc.w.intent = OpenIntent{Quiet: true, DeferLong: true}
			deadline := sc.now.Add(connectBudget)
			reads := 0
			sc.w.read = func() (OpenState, error) {
				reads++
				switch reads {
				case 1:
					return sc.state, nil
				case 2:
					if tc.slowRead {
						sc.now = deadline
					}
					return OpenState{}, windows.ERROR_SHARING_VIOLATION
				default:
					// Neither handoff path may renew an expired budget.
					sc.available = true
					if tc.slowRead {
						sc.state.Phase = "ready"
						return sc.state, nil
					}
					return OpenState{}, os.ErrNotExist
				}
			}
			sc.step = func() {
				if !tc.slowRead && sc.sleeps == 2 {
					sc.now = deadline.Add(time.Nanosecond)
				}
			}
			err := sc.run()
			if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) || reads != 2 || sc.sleeps != tc.wantSleeps || sc.spawns != 0 || sc.dials != 0 {
				t.Fatalf("err=%v reads=%d sleeps=%d spawns=%d dials=%d", err, reads, sc.sleeps, sc.spawns, sc.dials)
			}
		})
	}
}
