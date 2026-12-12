package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/daemon"
	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/procidentity"
)

type mcpStartupTestStore struct {
	cliStore
	closed int
}

func (s *mcpStartupTestStore) Close() error { s.closed++; return nil }

func TestMCPInitializeDuringStoreOpen(t *testing.T) {
	self, err := procidentity.Inspect(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, initial, next string
		wantWait            time.Duration
		wantStore           bool
	}{
		{"cold ready", "", "ready", time.Second, true},
		{"budget expires", "building", "", 8 * time.Second, false},
		{"previous failure", "failed", "", 8 * time.Second, false},
		{"already migrating", "migrating", "", 0, false},
		{"already reembedding", "reembedding", "", 0, false},
		{"migration starts", "building", "migrating", time.Second, false},
		{"network work starts", "draining", "reembedding", time.Second, false},
		{"already paused", "paused", "", 0, false},
		{"pause during wait", "building", "paused", time.Second, false},
		{"failure during wait", "building", "failed", time.Second, false},
		{"new owner fails", "failed", "failed", time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				state := daemon.OpenState{PID: os.Getpid(), Started: self.Started}
				state.Phase = tc.initial
				var stateMu sync.Mutex
				release := make(chan struct{})
				store := &mcpStartupTestStore{}
				startup := startMCPStore(t.Context(), func(ctx context.Context, _ bool) (cliStore, error) {
					select {
					case <-release:
						return store, nil
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}, func() (daemon.OpenState, error) {
					stateMu.Lock()
					defer stateMu.Unlock()
					return state, nil
				})
				defer startup.close(nil)

				started := time.Now()
				type reply struct {
					store  bool
					notice string
				}
				result := make(chan reply, 1)
				go func() {
					backend, notice := startup.ForInitialize(t.Context())
					result <- reply{backend == store, notice}
				}()
				synctest.Wait()
				if tc.wantWait >= time.Second && tc.next != "" {
					time.Sleep(time.Second - time.Millisecond)
					synctest.Wait()
					select {
					case early := <-result:
						t.Fatalf("initialize returned before transition: %+v", early)
					default:
					}
					if tc.next == "ready" {
						time.Sleep(time.Millisecond)
						close(release)
					} else {
						stateMu.Lock()
						state.Phase = tc.next
						if tc.initial == "failed" {
							state.Started++
						}
						stateMu.Unlock()
					}
				}
				got := <-result
				if elapsed := time.Since(started); elapsed != tc.wantWait {
					t.Fatalf("initialize took %s, want %s", elapsed, tc.wantWait)
				}
				wantPause := tc.initial == "paused" || tc.next == "paused"
				if got.store != tc.wantStore || (got.notice != "") != wantPause {
					t.Fatalf("initialize returned %+v, want store %t, pause %t", got, tc.wantStore, wantPause)
				}
			})
		})
	}
}

func TestMCPToolsShareOpenAndRetryAfterFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		store := &mcpStartupTestStore{}
		openErr := errors.New("store owner exited during migration")
		var initialFlags []bool
		startup := startMCPStore(t.Context(), func(ctx context.Context, initial bool) (cliStore, error) {
			initialFlags = append(initialFlags, initial)
			select {
			case <-release:
				if len(initialFlags) < 3 {
					return nil, openErr
				}
				return store, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}, func() (daemon.OpenState, error) { return daemon.OpenState{}, os.ErrNotExist })
		defer func() {
			startup.close(nil)
			if store.closed != 1 {
				t.Errorf("connected store closed %d times", store.closed)
			}
		}()
		synctest.Wait()
		result := make(chan error, 2)
		tool := func() {
			_, err := startup.ForTool(t.Context())
			result <- err
		}
		go tool()
		go tool()
		synctest.Wait()
		close(release)
		for range 2 {
			if err := <-result; !errors.Is(err, openErr) {
				t.Fatalf("call joined to failing owner returned %v", err)
			}
		}
		if _, err := startup.ForTool(t.Context()); !errors.Is(err, openErr) {
			t.Fatalf("retry lost the owner's failure: %v", err)
		}
		for range 2 {
			got, err := startup.ForTool(t.Context())
			if err != nil || got != store {
				t.Fatalf("successful retry: %v, %v", got, err)
			}
		}
		if len(initialFlags) != 3 || !initialFlags[0] || initialFlags[1] || initialFlags[2] {
			t.Fatalf("unexpected initial-open privileges: %v", initialFlags)
		}
	})
}

func TestMCPImmediateEOFReportsOpenError(t *testing.T) {
	broken := errors.New("invalid database")
	s := startMCPStore(t.Context(), func(context.Context, bool) (cliStore, error) {
		return nil, broken
	}, func() (daemon.OpenState, error) { return daemon.OpenState{}, os.ErrNotExist })
	defer s.close(nil)
	if err := s.unusedOpenError(); !errors.Is(err, broken) || !strings.Contains(err.Error(), "open memory") {
		t.Fatalf("empty stdio input hid the store error: %v", err)
	}
}
