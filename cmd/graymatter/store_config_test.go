package main

import (
	"errors"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	graymatter "github.com/angelnicolasc/graymatter"
	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/daemon"
	"github.com/angelnicolasc/graymatter/pkg/memory"
	"github.com/angelnicolasc/graymatter/pkg/memory/rpc"
)

func configServer(t *testing.T, entries func() []rpc.ConfigEntry) string {
	t.Helper()
	return observeConfigServer(t, entries, nil)
}

func observeConfigServer(t *testing.T, entries func() []rpc.ConfigEntry, observe func(*memory.Store) rpc.Backend, options ...func(*rpc.Server, net.Listener) net.Listener) string {
	t.Helper()
	t.Setenv("GRAYMATTER_EMBEDDING", "")
	if err := os.Unsetenv("GRAYMATTER_EMBEDDING"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GRAYMATTER_NO_DAEMON", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("VOYAGE_API_KEY", "")
	old := noDaemon
	noDaemon = false
	t.Cleanup(func() { noDaemon = old })
	dir := t.TempDir()
	store, err := memory.Open(memory.StoreConfig{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	token, err := rpc.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	listener, cleanup, err := rpc.Listen(dir, token)
	if err != nil {
		t.Fatal(err)
	}
	var backend rpc.Backend = store
	if observe != nil {
		backend = observe(store)
	}
	server := rpc.NewServer(backend, graymatter.DefaultConfig())
	server.SetAuthToken(token)
	if entries != nil {
		server.SetDaemonConfig("sample", entries)
	}
	for _, configure := range options {
		listener = configure(server, listener)
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		cleanup()
	})
	return dir
}

func TestDaemonConfigAcrossConnections(t *testing.T) {
	var changed atomic.Bool
	dir := configServer(t, func() []rpc.ConfigEntry {
		model := "chosen:latest"
		if changed.Load() {
			model = "other"
		}
		return []rpc.ConfigEntry{
			{Name: "embedding.family", Value: "ollama", Class: "identity", Source: "default"},
			{Name: "embedding.model.ollama", Value: model, Class: "identity", Source: "env"},
		}
	})
	t.Setenv("GRAYMATTER_OLLAMA_MODEL", "chosen")
	ctx := t.Context()
	store, err := openWithIntent(ctx, dir, daemon.OpenIntent{}, false)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	shared := store.(*reconnectingStore)
	if len(shared.DaemonConfigWarnings()) != 0 {
		t.Fatal("matching choices produced a warning")
	}
	reporter := daemonReportingStore{dir: dir}
	if _, err := reporter.ConsolidateWithReport(ctx, "sample"); err != nil {
		t.Fatal(err)
	}
	if c := checkDaemonConfig(dir); c == nil || c.Status != "ok" {
		t.Fatal("expected matching daemon settings")
	}
	if err := shared.snapshot().Close(); err != nil {
		t.Fatal(err)
	}
	if err := shared.Ready(); err != nil {
		t.Fatal(err)
	}
	changed.Store(true)
	if err := shared.snapshot().Close(); err != nil {
		t.Fatal(err)
	}
	checkConflict := func(err error) {
		t.Helper()
		var conflict *daemon.ConfigError
		if !errors.As(err, &conflict) || strings.Contains(err.Error(), "chosen") {
			t.Fatal("expected a configuration error without the selected value")
		}
	}
	checkConflict(shared.Remember(ctx, "sample", "private payload"))
	_, err = reporter.ConsolidateWithReport(ctx, "sample")
	checkConflict(err)
	_, err = openMCPStoreContext(ctx, dir, true)
	checkConflict(err)
	if c := checkDaemonConfig(dir); c == nil || c.Status != "fail" || strings.Contains(c.Detail, "chosen") {
		t.Fatal("expected a private diagnostic for the conflicting model")
	}
	changed.Store(false)
	records, err := shared.List("sample")
	if err != nil || len(records) != 0 {
		t.Fatal("a rejected write reached the store")
	}
}

func TestCommandReusesWarningsAfterReconnect(t *testing.T) {
	dir := configServer(t, func() []rpc.ConfigEntry {
		return []rpc.ConfigEntry{
			{Name: "kg.auto", Class: "setting", Source: "default", Value: "false"},
		}
	})
	t.Setenv("GRAYMATTER_KG", "1")
	notices := new(commandNotices)
	initial, err := dialCommandStore(dir, notices)
	if err != nil {
		t.Fatal(err)
	}
	store := newReconnectingStore(initial)
	defer store.Close()
	if err := initial.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.Ready(); err != nil {
		t.Fatal(err)
	}
	next := store.snapshot().(daemonStore)
	if next.config.notices != notices || len(next.DaemonConfigWarnings()) != 1 {
		t.Fatal("redial lost the command's warning history")
	}
}

func TestDaemonConfigWarningSeverity(t *testing.T) {
	r := daemon.ConfigReport{Detail: "sample", Warnings: []string{"different settings"}}
	if check := daemonConfigResult(r); check == nil || check.Status != "warn" {
		t.Fatal("settings should produce a warning")
	}
	r.Conflict = &daemon.ConfigError{Message: "conflict"}
	if check := daemonConfigResult(r); check == nil || check.Status != "fail" {
		t.Fatal("identity conflicts must take precedence")
	}
	if daemonConfigResult(daemon.ConfigReport{}) != nil {
		t.Fatal("unexpected rule for an older daemon")
	}
}

func TestCommandGroupsNewDaemonWarnings(t *testing.T) {
	var notices commandNotices
	standard := []string{"First setting.", "Second setting."}
	extraction := []string{"Extraction warning.", "First setting."}
	if got := notices.line(standard, extraction); got != "First setting. Second setting. Extraction warning." {
		t.Fatalf("simultaneous differences: %q", got)
	}
	if got := notices.line(standard, extraction); got != "" {
		t.Fatalf("unchanged reconnect: %q", got)
	}
	if got := notices.line(standard, []string{"New setting.", "New setting."}); got != "New setting." {
		t.Fatalf("changed reconnect: %q", got)
	}
}
