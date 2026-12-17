package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/angelnicolasc/graymatter/pkg/memory"
	"github.com/angelnicolasc/graymatter/pkg/memory/rpc"
)

func TestDoctorReportsUnavailableKeyComparisonWithoutWriting(t *testing.T) {
	dir := configServer(t, func() []rpc.ConfigEntry {
		return []rpc.ConfigEntry{
			{Name: "embedding.family", Class: "identity", Value: "openai", Source: "default"},
		}
	})
	t.Setenv("OPENAI_API_KEY", "synthetic-private-value")
	result := checkDaemonConfig(dir)
	if result == nil || result.Status != "warn" || !strings.Contains(result.Detail, "key.openai comparison unavailable") ||
		strings.Contains(result.Detail, "synthetic-private-value") {
		t.Fatal("doctor treated an unverified key as a match or exposed private data")
	}
	if _, err := os.Stat(filepath.Join(dir, "config.salt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("doctor wrote the missing salt")
	}
}

type observedMaintenance struct {
	*memory.Store
	calls atomic.Int32
}

func (*observedMaintenance) MaintenanceOnly() bool { return true }

func (s *observedMaintenance) ConsolidateWithReport(ctx context.Context, id string, cfg memory.ConsolidateConfig) (memory.ConsolidationReport, error) {
	s.calls.Add(1)
	return s.Store.ConsolidateWithReport(ctx, id, cfg)
}

func checkConsolidationCommand(t *testing.T, entries func() []rpc.ConfigEntry, hint string, mode ...string) {
	t.Helper()
	var backend *observedMaintenance
	dir := observeConfigServer(t, entries, func(s *memory.Store) rpc.Backend {
		backend = &observedMaintenance{Store: s}
		return backend
	})
	if len(mode) > 0 {
		t.Setenv("GRAYMATTER_EMBEDDING", mode[0])
	}
	bin := buildE2EBinary(t)
	cmd := exec.CommandContext(t.Context(), bin, "--dir", dir, "consolidate", "sample", "--json")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	var result consolidationCLIResult
	if json.Unmarshal(out, &result) != nil || result.SchemaVersion != 1 || result.AgentID != "sample" {
		t.Fatal("expected exactly one consolidation result")
	}
	if strings.Contains(string(out)+stderr.String(), "private-model") || strings.Contains(string(out)+stderr.String(), dir) {
		t.Fatal("diagnostics disclosed a model or store path")
	}
	if hint == "" {
		if err != nil || result.Error != nil || result.Summary == nil || backend.calls.Load() != 1 {
			t.Fatal("compatible daemon did not run maintenance exactly once")
		}
		return
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || result.Error == nil || result.Error.Code != "store_error" ||
		result.Summary != nil || result.Maintenance != nil || backend.calls.Load() != 0 {
		t.Fatal("expected rejection before maintenance and a store error")
	}
	if strings.Count(stderr.String(), hint) != 1 {
		t.Fatal("missing recovery instructions for a configuration conflict")
	}
}

func TestConsolidationCommandModelConflict(t *testing.T) {
	entries := func() []rpc.ConfigEntry {
		return []rpc.ConfigEntry{
			{Name: "embedding.family", Class: "identity", Value: "ollama", Source: "default"},
			{Name: "embedding.model.ollama", Class: "identity", Value: "other-private-model", Source: "env"},
		}
	}
	t.Setenv("GRAYMATTER_OLLAMA_MODEL", "private-model")
	checkConsolidationCommand(t, entries, "Stop the daemon")
	t.Setenv("GRAYMATTER_OLLAMA_MODEL", "")
	checkConsolidationCommand(t, entries, "")
}

func TestConnectedConfigDiagnostics(t *testing.T) {
	for _, tc := range []struct{ name, model, graph, status string }{
		{"inherited", "", "", "ok"},
		{"matching", "selected:latest", "", "ok"},
		{"different graph setting", "", "1", "warn"},
		{"model conflict takes precedence", "private-model", "1", "fail"},
		{"older daemon", "private-model", "1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entries := func() []rpc.ConfigEntry {
				return []rpc.ConfigEntry{
					{Name: "embedding.family", Value: "ollama", Class: "identity", Source: "default"},
					{Name: "embedding.model.ollama", Value: "selected", Class: "identity", Source: "env"},
					{Name: "kg.auto", Value: "false", Class: "setting", Source: "default"},
				}
			}
			if tc.status == "" {
				entries = nil
			}
			dir := configServer(t, entries)
			t.Setenv("GRAYMATTER_OLLAMA_MODEL", tc.model)
			t.Setenv("GRAYMATTER_KG", tc.graph)
			previousDir := dataDir
			dataDir = dir
			t.Cleanup(func() { dataDir = previousDir })
			setup := checkDaemonConfig(dir)
			rep := runEmbeddingsDoctorJSON(t, dir)
			if rep.Source != "daemon" {
				t.Fatal("expected coverage from the connected daemon")
			}
			cmd := daemonStatusCmd()
			cmd.SetArgs([]string{})
			var output bytes.Buffer
			cmd.SetOut(&output)
			if err := cmd.ExecuteContext(t.Context()); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(output.String(), "daemon: running") || strings.Contains(output.String(), "private-model") {
				t.Fatal("missing daemon status or exposed model")
			}
			if tc.status == "" {
				if setup != nil || strings.Contains(output.String(), "daemon-config") {
					t.Fatal("invented a comparison for an older daemon")
				}
				for _, f := range rep.Findings {
					if f.Rule == "daemon-config" {
						t.Fatal("an older daemon cannot verify the configuration")
					}
				}
				return
			}
			f := finding2(t, rep, "daemon-config")
			if setup == nil || setup.Status != tc.status || f.Status != tc.status ||
				f.Detail != setup.Detail || f.Hint != setup.Hint || strings.Contains(f.Detail+f.Hint, "private-model") ||
				!strings.Contains(output.String(), "daemon-config: "+tc.status) ||
				!strings.Contains(output.String(), f.Detail) || severity(rep.Verdict) < severity(tc.status) {
				t.Fatalf("inconsistent configuration diagnostics for %s", tc.name)
			}
			if tc.status == "fail" && (f.Hint == "" || !strings.Contains(output.String(), f.Hint)) {
				t.Fatal("missing recovery instructions")
			}
		})
	}
}

func TestDoctorCannotVerifyPrivateEndpointWithoutSalt(t *testing.T) {
	dir := configServer(t, func() []rpc.ConfigEntry {
		return []rpc.ConfigEntry{
			{Name: "embedding.family", Class: "identity", Value: "ollama", Source: "default"},
			{Name: "embedding.url.ollama", Class: "identity", Source: "env"},
		}
	})
	t.Setenv("GRAYMATTER_OLLAMA_URL", "https://private-user:private-value@host.invalid?private-query#private-fragment")
	check := func(status, detail, hint string) {
		t.Helper()
		if status != "warn" || !strings.Contains(detail, "cannot verify the embedding endpoint") ||
			strings.Contains(detail, "different") || strings.Contains(detail, "private-") || hint != "" {
			t.Fatal("missing salt must leave the endpoint unverified without disclosing private values")
		}
	}
	result := checkDaemonConfig(dir)
	if result == nil {
		t.Fatal("missing configuration report")
	}
	check(result.Status, result.Detail, result.Hint)
	rep, err := readEmbeddingsReport(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, finding := range rep.Findings {
		if finding.Rule == "daemon-config" {
			check(finding.Status, finding.Detail, finding.Hint)
			found++
		}
	}
	if found != 1 || rep.Source != "daemon" {
		t.Fatal("missing or duplicate daemon diagnostic")
	}
	if _, err := os.Stat(filepath.Join(dir, "config.salt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("read-only diagnostics created the store salt")
	}
}
