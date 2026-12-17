package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/angelnicolasc/graymatter/pkg/embedding"
	"github.com/angelnicolasc/graymatter/pkg/memory"
	"github.com/angelnicolasc/graymatter/pkg/memory/rpc"
)

// Run the foreground command so process exit closes the writer before
// inspecting the store. No parent process creates a daemon log here.
func rejectAutomaticProvider(t *testing.T, bin, dir string, wantProbes int32) {
	t.Helper()
	const key = "synthetic-startup-key"
	const private = "PRIVATE-STARTUP-VALUE"
	var probes, inferences atomic.Int32
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/tags" {
			probes.Add(1)
		} else {
			inferences.Add(1)
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer endpoint.Close()

	invalid := strings.Replace(endpoint.URL, "://", "://test:"+private+"@", 1) + "/v1"
	cmd := exec.CommandContext(t.Context(), bin, "--dir", dir, "daemon", "run")
	cmd.Dir = filepath.Dir(dir)
	cmd.Env = append(providerURLCLIEnv(cmd.Dir), "GRAYMATTER_OLLAMA_URL="+endpoint.URL,
		"OPENAI_BASE_URL="+invalid, "OPENAI_API_KEY="+key)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("expected startup failure with exit code 1, got %v", err)
	}
	const logMessage = "code=invalid_provider_base_url provider=openai reason=userinfo"
	const diagnostic = "invalid_provider_base_url: provider=openai field=OpenAIBaseURL reason=userinfo"
	if !strings.Contains(string(out), logMessage) || !strings.Contains(string(out), diagnostic) {
		t.Error("missing provider startup diagnostic")
	}
	for _, secret := range []string{key, private, endpoint.URL, invalid} {
		if strings.Contains(string(out), secret) {
			t.Fatal("provider diagnostic disclosed private input")
		}
	}
	if probes.Load() != wantProbes || inferences.Load() != 0 {
		t.Errorf("startup sent %d probes and %d inferences, want %d and 0", probes.Load(), inferences.Load(), wantProbes)
	}
	for _, path := range []string{rpc.PIDFilePath(dir), rpc.DiscoveryFilePath(dir)} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("unexpected %s after rejected startup: %v", filepath.Base(path), err)
		}
	}
}

func TestDaemonRejectsInvalidAutomaticProviderBeforeCreatingStore(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "store")
	rejectAutomaticProvider(t, buildE2EBinary(t), dir, 1)
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	for _, entry := range entries {
		t.Errorf("rejected startup left %s in the new store", entry.Name())
	}
}

// Compare the entire file, including the transaction ID, vector data
// and metadata. Reopening it through the store API could change it.
func startupDatabase(t *testing.T, dir string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "gray.db"))
	if err != nil || len(data) == 0 {
		t.Fatalf("read seeded database: %v", err)
	}
	return data
}

func TestDaemonRejectsInvalidAutomaticProviderWithoutChangingFacts(t *testing.T) {
	bin := buildE2EBinary(t)
	for _, tc := range []struct {
		mode   embedding.Mode
		name   string
		probes int32
	}{
		{embedding.ModeKeyword, "keyword", 1},
		{embedding.ModeOpenAI, "openai", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "store")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			// Keep the successful seed requests separate from the rejected startup.
			seed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/v1/embeddings" {
					t.Error("unexpected request while preparing the store")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				v := make([]float32, 1536)
				v[0] = 1
				_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"embedding": v}}})
			}))
			defer seed.Close()
			provider := embedding.AutoDetect(embedding.Config{
				Mode: tc.mode, OpenAIBaseURL: seed.URL + "/v1", OpenAIAPIKey: "synthetic-seed-key",
			})
			store, err := memory.Open(memory.StoreConfig{DataDir: dir, Embedder: provider})
			if err != nil {
				t.Fatal(err)
			}
			for _, text := range []string{"The calendar uses UTC.", "Shipping starts on Monday."} {
				fact, err := store.PutReturningFact(t.Context(), "sample", text)
				if err != nil || (len(fact.Embedding) > 0) != (tc.mode == embedding.ModeOpenAI) {
					_ = store.Close()
					t.Fatalf("prepare fact with %s: %v", tc.name, err)
				}
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			before := startupDatabase(t, dir)
			rejectAutomaticProvider(t, bin, dir, tc.probes)
			if !bytes.Equal(startupDatabase(t, dir), before) {
				t.Fatal("rejected startup changed facts, vectors, pending work, or provider metadata")
			}
		})
	}
}
