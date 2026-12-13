package mcp

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/session"
)

type testStoreStartup struct {
	backend Backend
	wait    time.Duration
}

func (s testStoreStartup) ForInitialize(context.Context) (Backend, string) {
	time.Sleep(s.wait)
	return s.backend, ""
}

func (s testStoreStartup) ForTool(context.Context) (Backend, error) { return s.backend, nil }

type slowStartupStore struct {
	Backend
	release chan struct{}
}

func (s slowStartupStore) CheckpointPeekPending(string) (*session.PendingCheckpoint, error) {
	<-s.release
	return nil, nil
}

func TestMCPStartupHintSharesInitializeDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := slowStartupStore{release: make(chan struct{})}
		srv := New(nil, "test", WithLocalProjectStartup("project"), WithStoreStartup(testStoreStartup{store, 7 * time.Second}))
		defer func() {
			close(store.release)
			srv.WaitForInspection()
		}()
		start := time.Now()
		got := initializeInstructions(t, srv)
		if got != coreServerInstructions || time.Since(start) != 8*time.Second {
			t.Fatalf("initialize finished after %s with %q", time.Since(start), got)
		}
	})
}

func TestMCPToolsUseConnectedStoreCapabilities(t *testing.T) {
	ready, _ := utilityContractServer(t)
	srv := New(nil, "test", WithLocalProjectStartup("project"), WithStoreStartup(testStoreStartup{backend: ready.backend}))
	if got := initializeInstructions(t, srv); got != emptyCoreServerInstructions {
		t.Fatalf("ready empty store got %q", got)
	}
	utilityContractAdd(t, srv, "project", "a recorded decision")
	if got := initializeInstructions(t, srv); got != coreServerInstructions {
		t.Fatalf("nonempty store got %q", got)
	}
}
