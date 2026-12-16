package daemon

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"

	graymatter "github.com/angelnicolasc/graymatter"
	"github.com/angelnicolasc/graymatter/pkg/memory/rpc"
)

type configFixture struct {
	load      func() []rpc.ConfigEntry
	entries   []rpc.ConfigEntry
	rotate    func()
	refreshes int
}

func (f *configFixture) DaemonConfig() ([]rpc.ConfigEntry, string, bool) {
	return f.entries, "sample-project", true
}

func (f *configFixture) RefreshDaemonConfig(context.Context) error {
	f.refreshes++
	f.entries = f.load()
	if f.rotate != nil {
		f.rotate()
		f.rotate = nil
	}
	return nil
}

func isolatedConfig(t *testing.T) graymatter.Config {
	t.Helper()
	t.Setenv("GRAYMATTER_EMBEDDING", "")
	if err := os.Unsetenv("GRAYMATTER_EMBEDDING"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"OPENAI_API_KEY", "VOYAGE_API_KEY", "ANTHROPIC_API_KEY",
		"OPENAI_BASE_URL", "VOYAGE_BASE_URL", "ANTHROPIC_BASE_URL",
		"GRAYMATTER_OLLAMA_URL", "GRAYMATTER_OLLAMA_MODEL", "GRAYMATTER_OPENAI_MODEL",
		"GRAYMATTER_KG", "GRAYMATTER_KG_LLM_EXTRACT", "GRAYMATTER_STEM_KEYWORDS",
		"GRAYMATTER_CANDIDATE_RETRIEVAL", "GRAYMATTER_USAGE_ALIAS", "GRAYMATTER_USAGE_ALIAS_AFFINITY",
	} {
		t.Setenv(name, "")
	}
	cfg := graymatter.DefaultConfig()
	cfg.DataDir = t.TempDir()
	return cfg
}

func TestConfigEndpointIdentity(t *testing.T) {
	endpoint := func(raw string) string { return configEndpoint("openai", raw) }
	if endpoint("https://SAMPLE.invalid:0443/v1") != "https://sample.invalid/v1/" {
		t.Fatal("directory or default port did not normalize")
	}
	a := endpoint("https://[fe80::1%25EthA]:443/v1")
	if a == "" || a == endpoint("https://[fe80::1%25etha]/v1") || a != endpoint("https://[fe80::1%25EthA]/v1") {
		t.Fatal("IPv6 zone identifiers must retain their spelling")
	}
	if endpoint("https://café.invalid/v1") == "" || endpoint("https://sample.invalid/v1?private") != "" {
		t.Fatal("unexpected handling of host or query")
	}
}

func TestOllamaEndpointIdentityAndPrivacy(t *testing.T) {
	const base = "https://private-host.invalid"
	for _, tc := range []struct{ name, endpoint, other string }{
		{"credentials", "https://private-user:first-pass@private-host.invalid", "https://private-user:other-pass@private-host.invalid"},
		{"query", base + "?token=first-query", base + "?token=other-query"},
		{"fragment", base + "#first-fragment", base + "#other-fragment"},
		{"empty delimiters", base + "?", base + "#"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := isolatedConfig(t)
			t.Setenv("GRAYMATTER_OLLAMA_URL", tc.endpoint)
			cfg.OllamaURL = tc.endpoint
			f := configFixture{load: captureDaemonConfig(cfg, func() string { return "ollama" }, false, "default")}
			f.entries = f.load()
			checkWire := func() string {
				t.Helper()
				wire, err := json.Marshal(rpc.PingResponse{Config: f.entries})
				if err != nil || strings.Contains(string(wire), "private-") ||
					strings.Contains(string(wire), "first-") || strings.Contains(string(wire), tc.endpoint) {
					t.Fatal("private endpoint material in ping")
				}
				for _, e := range f.entries {
					if e.Name == ollamaEndpointSecret && e.Class == "secret" && len(e.Value) == 16 {
						return e.Value
					}
				}
				t.Fatal("missing store-scoped endpoint fingerprint")
				return ""
			}
			first := checkWire()
			check := func(raw string, conflict bool) {
				t.Helper()
				t.Setenv("GRAYMATTER_OLLAMA_URL", raw)
				f.refreshes = 0
				report, err := CheckConfig(t.Context(), &f, cfg.DataDir, false)
				if err != nil || (report.Conflict != nil) != conflict || report.Unverified ||
					len(report.Warnings)+len(report.Extraction) != 0 || f.refreshes != 1 {
					t.Fatal("unexpected endpoint negotiation")
				}
				tag := checkWire()
				text := fmt.Sprint(report, report.Conflict)
				for _, part := range []string{raw, tc.endpoint, "private-", "first-", "other-", tag, first} {
					if strings.Contains(text, part) {
						t.Fatal("private endpoint material in diagnostics")
					}
				}
				status := "same"
				if conflict {
					status = "different"
					if !strings.Contains(report.Conflict.Error(), "embedding endpoint") {
						t.Fatal("wrong identity conflict")
					}
				}
				if !strings.Contains(report.Detail, "embedding.url.ollama (client env, daemon env) "+status) {
					t.Fatal("missing endpoint comparison")
				}
			}
			check(tc.endpoint, false)
			check(tc.other, true)

			path := filepath.Join(cfg.DataDir, "config.salt")
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			t.Setenv("GRAYMATTER_OLLAMA_URL", tc.endpoint)
			report, err := CheckConfig(t.Context(), &f, cfg.DataDir, true)
			if err != nil || !report.Unverified || report.Conflict != nil || !strings.Contains(report.Detail, "cannot verify the embedding endpoint") || strings.Contains(report.Detail, "different") {
				t.Fatal("the diagnostic should leave the private endpoint unverified")
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("diagnostics recreated the salt")
			}
			check(tc.endpoint, false)
			if checkWire() == first {
				t.Fatal("the new salt did not change the fingerprint")
			}
		})
	}
}

func TestOllamaEndpointScope(t *testing.T) {
	cfg := isolatedConfig(t)
	const plain = "http://localhost:11434"
	const private = plain + "?token=private-value"
	for _, tc := range []struct {
		family, remote, local string
		conflict              bool
		refreshes             int
	}{
		{"ollama", plain, private, true, 1},
		{"ollama", private, plain, true, 0},
		{"ollama", private, "", false, 0},
		{"ollama", plain, "http://LOCALHOST:11434", false, 0},
		{"keyword", private, private, false, 0},
		{"openai", plain, private, false, 0},
	} {
		cfg.OllamaURL = tc.remote
		t.Setenv("GRAYMATTER_OLLAMA_URL", tc.remote)
		f := configFixture{load: captureDaemonConfig(cfg, func() string { return tc.family }, false, "default")}
		f.entries = f.load()
		t.Setenv("GRAYMATTER_OLLAMA_URL", tc.local)
		r, err := CheckConfig(t.Context(), &f, cfg.DataDir, false)
		if err != nil || (r.Conflict != nil) != tc.conflict || f.refreshes != tc.refreshes || r.Unverified {
			t.Fatal("unexpected endpoint selection or salt refresh")
		}
	}
}

func TestConfigSaltPublication(t *testing.T) {
	dir := t.TempDir()
	var results [24]configSalt
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			salt, err := ensureConfigSalt(dir)
			if err != nil {
				t.Error(err)
			}
			results[i] = salt
		}(i)
	}
	close(start)
	wg.Wait()
	for _, v := range results {
		if v == (configSalt{}) || v != results[0] {
			t.Fatal("readers did not agree on a complete salt")
		}
	}
	info, err := os.Stat(filepath.Join(dir, "config.salt"))
	if err != nil || info.Size() != 32 || runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatal("invalid salt size or permissions")
	}
}

// The children synchronize before publication and again before checking
// the winner. Only the barrier signals travel over the pipes.
func TestConfigSaltAcrossProcesses(t *testing.T) {
	const child = "_GRAYMATTER_SALT_TEST_ROOT"
	if root := os.Getenv(child); root != "" {
		barrier := func() {
			t.Helper()
			if _, err := os.Stdout.WriteString("+"); err != nil {
				t.Fatal(err)
			}
			var signal [1]byte
			if _, err := io.ReadFull(os.Stdin, signal[:]); err != nil {
				t.Fatal(err)
			}
		}
		var previous configSalt
		for _, store := range []string{"first", "second"} {
			dir := filepath.Join(root, store)
			barrier()
			salt, err := ensureConfigSalt(dir)
			if err != nil || salt == previous {
				t.Fatal("expected a distinct salt for each store")
			}
			barrier()
			if got, err := readConfigSalt(dir); err != nil || got != salt {
				t.Fatal("processes disagreed on the published salt")
			}
			previous = salt
		}
		return
	}

	root := t.TempDir()
	for _, store := range []string{"first", "second"} {
		if err := os.Mkdir(filepath.Join(root, store), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	var children [2]*exec.Cmd
	var inputs [2]io.WriteCloser
	var outputs [2]io.ReadCloser
	for i := range children {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestConfigSaltAcrossProcesses$")
		cmd.Env = append(os.Environ(), child+"="+root)
		if testing.CoverMode() != "" {
			cmd.Env = append(cmd.Env, "GOCOVERDIR="+t.TempDir())
		}
		var err error
		if inputs[i], err = cmd.StdinPipe(); err != nil {
			t.Fatal(err)
		}
		if outputs[i], err = cmd.StdoutPipe(); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		children[i] = cmd
		t.Cleanup(func() {
			if cmd.ProcessState == nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		})
	}
	for range 4 {
		for _, output := range outputs {
			var signal [1]byte
			if _, err := io.ReadFull(output, signal[:]); err != nil || signal[0] != '+' {
				t.Fatal("a publisher failed before the barrier")
			}
		}
		for _, input := range inputs {
			if _, err := io.WriteString(input, "+"); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i, cmd := range children {
		_ = inputs[i].Close()
		if _, err := io.Copy(io.Discard, outputs[i]); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestConfigSecretScopeAndRotation(t *testing.T) {
	cfg := isolatedConfig(t)
	const key = "synthetic-" + "credential"
	t.Setenv("OPENAI_API_KEY", key)
	cfg.OpenAIAPIKey = key
	openAI := func() string { return "openai" }
	f := configFixture{load: captureDaemonConfig(cfg, openAI, false, "default")}
	f.entries = f.load()
	if !reflect.DeepEqual(f.entries, f.load()) {
		t.Fatal("ping changed with a stable configuration")
	}
	wire, err := json.Marshal(f.entries)
	if err != nil || strings.Contains(string(wire), key) {
		t.Fatal("unexpected private material in ping")
	}
	other := cfg
	other.DataDir = t.TempDir()
	if reflect.DeepEqual(f.entries, captureDaemonConfig(other, openAI, false, "default")()) {
		t.Fatal("the same key was recognizable across stores")
	}
	name := filepath.Join(cfg.DataDir, "config.salt")
	remove := func() {
		if err := os.Remove(name); err != nil {
			t.Fatal(err)
		}
	}
	remove()
	check := func(readOnly bool, count int, unverified bool, refreshes int) {
		t.Helper()
		f.refreshes = 0
		r, err := CheckConfig(t.Context(), &f, cfg.DataDir, readOnly)
		if f.refreshes != refreshes {
			t.Fatalf("got %d extra pings, want %d", f.refreshes, refreshes)
		}
		if err != nil || r.Conflict != nil || len(r.Warnings) != count || r.Unverified != unverified {
			t.Fatal("unexpected key comparison")
		}
		if r.Unverified != readOnly || (readOnly && !strings.Contains(r.Detail, "key.openai comparison unavailable")) {
			t.Fatal("missing salt was mistaken for a completed comparison")
		}
		for _, e := range f.entries {
			if e.Class == "secret" && e.Value != "" && strings.Contains(fmt.Sprint(r), e.Value) {
				t.Fatal("private metadata in diagnostics")
			}
		}
		if strings.Contains(fmt.Sprint(r), key) {
			t.Fatal("key in diagnostics")
		}
	}
	check(true, 0, true, 1)
	if _, err := os.Stat(name); !os.IsNotExist(err) {
		t.Fatal("diagnostics created a salt")
	}
	f.rotate = remove
	check(false, 0, false, 2)
	if f.rotate != nil || !reflect.DeepEqual(f.entries, f.load()) {
		t.Fatal("client did not refresh after the salt changed during negotiation")
	}
	check(false, 0, false, 1)
	t.Setenv("OPENAI_API_KEY", "another-synthetic-value")
	check(false, 1, false, 1)
	t.Setenv("OPENAI_API_KEY", "")
	check(false, 0, false, 0)
	// A cold restore may have the database but no salt.
	remove()
	restored := captureDaemonConfig(cfg, func() string { return "openai" }, false, "default")
	if _, err := readConfigSalt(cfg.DataDir); err != nil || reflect.DeepEqual(f.entries, restored()) {
		t.Fatal("a fresh daemon did not regenerate the missing salt")
	}
}

func TestConfigWireUsesStoreSaltAndReportsDefaultMode(t *testing.T) {
	cfg := isolatedConfig(t)
	cfg.VoyageAPIKey = "synthetic-voyage-value"
	for _, dir := range []string{cfg.DataDir, t.TempDir()} {
		cfg.DataDir = dir
		load := captureDaemonConfig(cfg, func() string { return "voyage" }, false, "default")
		salt, err := readConfigSalt(dir)
		if err != nil {
			t.Fatal(err)
		}
		mac := hmac.New(sha256.New, salt[:])
		mac.Write([]byte(cfg.VoyageAPIKey))
		want := hex.EncodeToString(mac.Sum(nil)[:8])
		found, mode := false, false
		for _, entry := range load() {
			switch entry.Name {
			case "embedding.mode":
				mode = entry.Class == "identity" && entry.Value == "auto" && entry.Source == "default"
			case "key.voyage":
				found = entry.Class == "secret" && entry.Value == want && entry.Source == "env"
			default:
				if entry.Value == want || strings.Contains(entry.Value, cfg.VoyageAPIKey) {
					t.Fatal("unexpected private material in a configuration entry")
				}
			}
		}
		if !found || !mode {
			t.Fatal("missing default mode or store-scoped fingerprint")
		}
	}
}

func TestConfigComparesOnlyActiveSelections(t *testing.T) {
	cfg := isolatedConfig(t)
	cfg.OllamaModel = "remote-model"
	cfg.OpenAIAPIKey = "first-sample"
	cfg.StemKeywords = false
	cfg.AnthropicAPIKey = "sample-extraction"
	t.Setenv("GRAYMATTER_KG_LLM_EXTRACT", "1")
	remote := captureDaemonConfig(cfg, func() string { return "ollama" }, true, "flag")()
	t.Setenv("GRAYMATTER_KG_LLM_EXTRACT", "")
	salt, err := readConfigSalt(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	compare := func() ConfigReport {
		local := snapshotConfig(graymatter.DefaultConfig(), "", false, "default")
		return compareConfig(local.entries(salt, true), remote, "sample", true)
	}
	if r := compare(); len(r.Warnings)+len(r.Extraction) != 0 || r.Conflict != nil {
		t.Fatal("defaults implied a selection")
	}
	t.Setenv("GRAYMATTER_OLLAMA_MODEL", "remote-model:latest")
	t.Setenv("OPENAI_BASE_URL", "https://other.invalid/v1")
	t.Setenv("OPENAI_API_KEY", "second-sample")
	if r := compare(); len(r.Warnings) != 0 || r.Conflict != nil {
		t.Fatal("inactive provider or equivalent model caused a conflict")
	}
	t.Setenv("GRAYMATTER_STEM_KEYWORDS", "yes")
	t.Setenv("ANTHROPIC_API_KEY", "second-sample")
	t.Setenv("ANTHROPIC_BASE_URL", "https://other.invalid")
	if r := compare(); len(r.Warnings) != 1 || len(r.Extraction) != 2 || r.Conflict != nil {
		t.Fatal("wrong scope for extraction or recall settings")
	}
	t.Setenv("GRAYMATTER_OLLAMA_MODEL", "local-model")
	if r := compare(); r.Conflict == nil || strings.Contains(r.Conflict.Error(), "local-model") {
		t.Fatal("expected a private model conflict")
	}
	t.Setenv("GRAYMATTER_OLLAMA_MODEL", "")
	t.Setenv("GRAYMATTER_OLLAMA_URL", "https://private.invalid")
	if r := compare(); r.Conflict == nil || strings.Contains(r.Conflict.Error(), "private.invalid") {
		t.Fatal("expected a private endpoint conflict")
	}
	remote = captureDaemonConfig(cfg, func() string { return "keyword" }, false, "default")()
	if r := compare(); r.Conflict != nil || len(r.Extraction) != 0 {
		t.Fatal("inactive extraction or embeddings produced a warning")
	}
}

func TestConfigChecksOnlyExplicitGraphSelections(t *testing.T) {
	cfg := isolatedConfig(t)
	for _, marker := range []bool{false, true} {
		dir := t.TempDir()
		if marker {
			if err := os.WriteFile(KGSentinelPath(dir), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		for _, env := range []string{"", "0", "yes", "1"} {
			t.Setenv("GRAYMATTER_KG", env)
			auto, origin := kgAutoSelection(dir, false)
			local := snapshotConfig(cfg, "", auto, origin).public
			for _, enabled := range []bool{false, true} {
				remote := snapshotConfig(cfg, "keyword", enabled, source(enabled)).public
				peer := configFixture{entries: remote}
				got, err := CheckConfig(t.Context(), &peer, dir, false)
				want := compareConfig(local, remote, "sample-project", true)
				warn := env == "1" && !enabled
				if err != nil || !reflect.DeepEqual(got, want) || (len(got.Warnings) > 0) != warn {
					t.Fatalf("unexpected graph comparison for marker=%t, env=%q, daemon=%t", marker, env, enabled)
				}
			}
		}
	}
}

func TestConfigToleratesUnknownEntriesAndOlderDaemons(t *testing.T) {
	cfg := isolatedConfig(t)
	t.Setenv("GRAYMATTER_KG", "1")
	local := snapshotConfig(cfg, "", true, "env").public
	remote := snapshotConfig(cfg, "keyword", false, "default").public
	remote = append(remote, rpc.ConfigEntry{Name: "future", Class: "identity", Source: "flag"})
	if r := compareConfig(local, remote, "older", false); r.Detail != "" || r.Conflict != nil {
		t.Fatal("older daemon lost compatibility")
	}
	r := compareConfig(local, remote, "/private/path", true)
	if r.Conflict != nil || len(r.Warnings) != 1 || strings.Contains(r.Detail, "private") || !strings.Contains(r.Detail, "kg.auto") {
		t.Fatal("unexpected graph diagnostic")
	}
	if r := compareConfig(snapshotConfig(cfg, "", true, "store").public, remote, "manual", true); len(r.Warnings) != 0 {
		t.Fatal("inherited store settings implied a client selection")
	}
}
