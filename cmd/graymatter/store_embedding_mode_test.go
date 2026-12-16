package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/daemon"
	"github.com/angelnicolasc/graymatter/pkg/memory/rpc"
)

func TestEmbeddingChoiceAcrossDaemonClients(t *testing.T) {
	for _, tc := range []struct {
		name    string
		entries func() []rpc.ConfigEntry
	}{
		{"no capability", nil},
		{"no mode", func() []rpc.ConfigEntry {
			return []rpc.ConfigEntry{{Name: "embedding.family", Class: "identity", Value: "ollama", Source: "default"}}
		}},
		{"different mode", func() []rpc.ConfigEntry {
			return []rpc.ConfigEntry{{Name: "embedding.mode", Class: "identity", Value: "keyword", Source: "env"}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := configServer(t, tc.entries)
			old := dataDir
			dataDir = dir
			t.Cleanup(func() { dataDir = old })
			ctx := t.Context()
			// No client selection: all three daemon generations remain usable.
			store, err := openStoreAt(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			mcpStore, err := openMCPStoreContext(ctx, dir, true)
			if err != nil {
				t.Fatal(err)
			}
			defer mcpStore.Close()
			reporter := daemonReportingStore{dir: dir}
			if _, err := reporter.ConsolidateWithReport(ctx, "sample"); err != nil {
				t.Fatal(err)
			}
			t.Setenv("GRAYMATTER_EMBEDDING", "auto")
			check := func(err error) {
				t.Helper()
				var conflict *daemon.ConfigError
				if !errors.As(err, &conflict) || !strings.Contains(conflict.Error(), "graymatter daemon stop") ||
					strings.Contains(err.Error(), dir) || strings.Contains(err.Error(), "private payload") {
					t.Fatal("expected an actionable configuration error without private data")
				}
			}
			for _, existing := range []cliStore{store, mcpStore} {
				if err := existing.(*reconnectingStore).snapshot().Close(); err != nil {
					t.Fatal(err)
				}
				for range 2 {
					check(existing.Remember(ctx, "sample", "private payload"))
				}
			}
			_, err = openStoreAt(dir)
			check(err)
			_, err = reporter.ConsolidateWithReport(ctx, "sample")
			check(err)
			startup := startMCPStore(ctx, func(ctx context.Context, initial bool) (cliStore, error) {
				return openMCPStoreContext(ctx, dir, initial)
			}, func() (daemon.OpenState, error) { return daemon.ReadOpenProgress(dir) })
			defer startup.close(nil)
			if backend, _ := startup.ForInitialize(ctx); backend != nil {
				t.Fatal("an unverified daemon was exposed during initialization")
			}
			for range 2 {
				_, err = startup.ForTool(ctx)
				check(err)
			}
			out, err := runOpeningHook(t, "user-prompt", "remember: private payload")
			var message map[string]string
			if err != nil || json.Unmarshal([]byte(out), &message) != nil ||
				!strings.Contains(message["systemMessage"], "graymatter daemon stop") || strings.Contains(out, "private payload") {
				t.Fatal("hook did not explain the skipped write safely")
			}
			log, err := os.ReadFile(filepath.Join(dir, "hooks.log"))
			if err != nil || strings.Count(string(log), "graymatter daemon stop") != 1 || strings.Contains(string(log), "private payload") {
				t.Fatal("missing or unsafe hook diagnostic")
			}
			if result := checkDaemonConfig(dir); result == nil || result.Status != "fail" || !strings.Contains(result.Hint, "graymatter daemon stop") {
				t.Fatal("doctor did not flag the incompatible daemon")
			}
			if err := os.Unsetenv("GRAYMATTER_EMBEDDING"); err != nil {
				t.Fatal(err)
			}
			if facts, err := store.List("sample"); err != nil || len(facts) != 0 {
				t.Fatalf("rejected writes reached the store or reconnect failed: count=%d err=%v", len(facts), err)
			}
		})
	}
}

func TestEmbeddingChoiceValidationForDirectAndRunningStores(t *testing.T) {
	dir := configServer(t, nil)
	t.Setenv("GRAYMATTER_EMBEDDING", "voyage")
	missing := filepath.Join(t.TempDir(), "unopened")
	for _, open := range []func() error{
		func() error { _, err := openStoreAt(dir); return err },
		func() error { _, err := openDirectStoreAt(missing); return err },
		func() error { _, err := openMCPStoreContext(t.Context(), dir, true); return err },
		func() error { _, err := openHookStore(t.Context(), dir, false); return err },
	} {
		var conflict *daemon.ConfigError
		if err := open(); !errors.As(err, &conflict) || !strings.Contains(err.Error(), "VOYAGE_API_KEY") {
			t.Fatal("expected the missing key name before opening")
		}
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("invalid direct configuration touched the store")
	}
}

func TestEmbeddingModeReadyChecksNewlyActiveFamily(t *testing.T) {
	var active atomic.Bool
	dir := configServer(t, func() []rpc.ConfigEntry {
		entries := []rpc.ConfigEntry{
			{Name: "embedding.mode", Class: "identity", Value: "auto", Source: "default"},
			{Name: "embedding.model.ollama", Class: "identity", Value: "different", Source: "env"},
		}
		if active.Load() {
			entries = append(entries, rpc.ConfigEntry{Name: "embedding.family", Class: "identity", Value: "ollama", Source: "default"})
		}
		return entries
	})
	t.Setenv("GRAYMATTER_OLLAMA_MODEL", "private-model")
	t.Setenv("GRAYMATTER_EMBEDDING", "auto")
	store, err := openStoreAt(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := (daemonReportingStore{dir: dir}).ConsolidateWithReport(t.Context(), "sample"); err != nil {
		t.Fatal(err)
	}
	active.Store(true)
	var conflict *daemon.ConfigError
	if err := store.Remember(t.Context(), "sample", "private payload"); !errors.As(err, &conflict) || strings.Contains(err.Error(), "private") {
		t.Fatal("the connection ignored a newly active model or disclosed its value")
	}
	if facts, err := store.List("sample"); err != nil || len(facts) > 0 {
		t.Fatalf("write reached an incompatible provider: count=%d err=%v", len(facts), err)
	}
}
