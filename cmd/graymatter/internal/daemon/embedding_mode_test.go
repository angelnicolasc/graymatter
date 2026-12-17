package daemon

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	graymatter "github.com/angelnicolasc/graymatter"
	"github.com/angelnicolasc/graymatter/pkg/memory"
	"github.com/angelnicolasc/graymatter/pkg/memory/rpc"
)

func TestEmbeddingModeValidationPrecedesDialAndSpawn(t *testing.T) {
	original := resolveExecutable
	t.Cleanup(func() { resolveExecutable = original })
	resolveExecutable = func() (string, error) {
		t.Fatal("invalid selection reached executable lookup")
		return "", errors.New("unexpected lookup")
	}
	for _, tc := range []struct{ mode, want string }{
		{"anthropic", "GRAYMATTER_EMBEDDING"},
		{"private-value", "GRAYMATTER_EMBEDDING"}, {"openai", "OPENAI_API_KEY"}, {"voyage", "VOYAGE_API_KEY"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			cfg := isolatedConfig(t)
			dir := filepath.Join(cfg.DataDir, "absent")
			t.Setenv("GRAYMATTER_EMBEDDING", tc.mode)
			check := func(err error) {
				t.Helper()
				var conflict *ConfigError
				if !errors.As(err, &conflict) || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "private-value") {
					t.Fatalf("expected a private configuration error naming %s", tc.want)
				}
			}
			_, err := Connect(dir)
			check(err)
			_, err = ConnectContext(t.Context(), dir)
			check(err)
			check(spawnDaemonContext(t.Context(), dir, "example", PausePolicy{Client: true}))
			if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("invalid configuration touched the store: %v", err)
			}
		})
	}
}

func TestBlankEmbeddingChoiceReportsDefaultMode(t *testing.T) {
	isolatedConfig(t)
	for _, value := range []string{"", "   ", "\t "} {
		t.Setenv("GRAYMATTER_EMBEDDING", value)
		cfg := graymatter.DefaultConfig()
		if err := ValidateEmbedding(cfg); err != nil || cfg.EmbeddingSelected() {
			t.Fatalf("blank choice %q: selected = %v, err = %v", value, cfg.EmbeddingSelected(), err)
		}
		entries := snapshotConfig(cfg, "", false, "default").public
		modes := 0
		for _, entry := range entries {
			if entry.Name == "embedding.mode" {
				modes++
				if entry.Source != "default" || entry.Value != "auto" || entry.Class != "identity" {
					t.Errorf("blank choice %q reported mode %+v", value, entry)
				}
			}
		}
		if modes != 1 || compareConfig(entries, nil, "sample", false).Conflict != nil {
			t.Errorf("blank choice %q must report one default mode and accept an older daemon", value)
		}
	}
}

func TestEmbeddingModeExplicitChoiceAndCompatibility(t *testing.T) {
	cfg := isolatedConfig(t)
	defaults := snapshotConfig(cfg, "", false, "default").public
	legacy := []rpc.ConfigEntry{{Name: "embedding.family", Class: "identity", Value: "ollama", Source: "default"}}
	for _, supported := range []bool{false, true} {
		if got := compareConfig(defaults, legacy, "sample", supported); got.Conflict != nil {
			t.Fatal("a default mode blocked an older daemon")
		}
	}
	for _, choice := range []string{"auto", "keyword", "ollama", "openai", "voyage"} {
		t.Run(choice, func(t *testing.T) {
			t.Setenv("GRAYMATTER_EMBEDDING", choice)
			t.Setenv("OPENAI_API_KEY", "synthetic-openai")
			t.Setenv("VOYAGE_API_KEY", "synthetic-voyage")
			cfg := graymatter.DefaultConfig()
			if err := ValidateEmbedding(cfg); err != nil {
				t.Fatal(err)
			}
			local := snapshotConfig(cfg, "", false, "default").public
			reject := func(remote []rpc.ConfigEntry, supported bool) {
				t.Helper()
				got := compareConfig(local, remote, "sample", supported)
				if got.Conflict == nil || got.Conflict.Error() != modeConflict || !strings.Contains(got.Conflict.Error(), "graymatter daemon stop") {
					t.Fatalf("did not reject unsupported or inconsistent mode: %s", got.Detail)
				}
			}
			reject(legacy, false)
			reject(legacy, true)
			reject([]rpc.ConfigEntry{{Name: "embedding.mode", Class: "setting", Value: choice, Source: "env"}}, true)
			reject([]rpc.ConfigEntry{{Name: "embedding.mode", Class: "identity", Value: "unknown", Source: "env"}}, true)
			remote := []rpc.ConfigEntry{{Name: "embedding.mode", Class: "identity", Value: choice, Source: "default"}}
			if choice != "keyword" {
				family := choice
				if choice == "auto" {
					family = "openai"
				}
				remote = append(remote, rpc.ConfigEntry{Name: "embedding.family", Class: "identity", Value: family, Source: "default"})
			}
			if got := compareConfig(local, remote, "sample", true); got.Conflict != nil || !strings.Contains(got.Detail, "embedding.mode") {
				t.Fatalf("matching mode was rejected: %s", got.Detail)
			}
			if choice != "auto" {
				reject(append(remote, rpc.ConfigEntry{Name: "embedding.family", Class: "identity", Value: "other", Source: "default"}), true)
			}
		})
	}
}

func TestDaemonPingKeepsModeAndRefreshesFamily(t *testing.T) {
	cfg := isolatedConfig(t)
	store, err := memory.Open(memory.StoreConfig{DataDir: cfg.DataDir})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	active := ""
	server := rpc.NewServer(store, cfg)
	server.SetDaemonConfig("sample", captureDaemonConfig(cfg, func() string { return active }, false, "default"))
	t.Setenv("GRAYMATTER_EMBEDDING", "keyword")
	for _, activeFamily := range []string{"", "ollama"} {
		active = activeFamily
		var ping rpc.PingResponse
		if err := server.Ping(&rpc.PingRequest{}, &ping); err != nil {
			t.Fatal(err)
		}
		var mode, family rpc.ConfigEntry
		for _, entry := range ping.Config {
			switch entry.Name {
			case "embedding.mode":
				mode = entry
			case "embedding.family":
				family = entry
			}
		}
		if mode.Class != "identity" || mode.Value != "auto" || mode.Source != "default" || family.Value != activeFamily {
			t.Fatalf("mode=%+v family=%+v", mode, family)
		}
		// Read the JSON-RPC result using the fields known to clients that
		// predate configuration reporting.
		wire, err := json.Marshal(ping)
		if err != nil {
			t.Fatal(err)
		}
		var older struct {
			Protocol                string
			Capabilities            []string
			DefaultConfidenceWeight *float64
		}
		if err := json.Unmarshal(wire, &older); err != nil || older.Protocol != rpc.Protocol {
			t.Fatalf("older reader: protocol=%q error=%v", older.Protocol, err)
		}
	}
}

func TestScopedIdentityTracksPrivateEndpointAfterAdoption(t *testing.T) {
	cfg := isolatedConfig(t)
	const raw = "http://local:private-token@localhost:11434/path?private-query#private-fragment"
	cfg.OllamaURL = raw
	t.Setenv("GRAYMATTER_OLLAMA_URL", raw)
	active := ""
	peer := captureDaemonConfig(cfg, func() string { return active }, false, "default")
	for _, family := range []string{"", "openai", "ollama"} {
		active = family
		for _, different := range []bool{false, true} {
			local := cfg
			if different {
				local.OllamaURL += "-changed"
			}
			if family == "ollama" && !different {
				if err := os.Remove(filepath.Join(cfg.DataDir, "config.salt")); err != nil {
					t.Fatal(err)
				}
			}
			check := scopedIdentity(local, cfg.DataDir)
			entries := peer()
			err := check(entries, "sample", true)
			if (err != nil) != (different && family == "ollama") {
				t.Fatal("wrong endpoint comparison after provider selection")
			}
			wire, marshalErr := json.Marshal(entries)
			if marshalErr != nil {
				t.Fatal(marshalErr)
			}
			if strings.Contains(string(wire), "private-") || (err != nil && strings.Contains(err.Error(), "private-")) {
				t.Fatal("private endpoint reached the wire or the diagnostic")
			}
			if strings.Contains(string(wire), ollamaEndpointSecret) != (family == "ollama") {
				t.Fatal("endpoint fingerprint did not follow the active family")
			}
		}
	}
}
