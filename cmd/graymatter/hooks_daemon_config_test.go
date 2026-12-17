package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/daemon"
	"github.com/angelnicolasc/graymatter/pkg/memory/rpc"
)

const hookEndpointMismatch = "This project selects a different embedding endpoint. Stop the daemon and try again."

func TestHookPrivateOllamaEndpoint(t *testing.T) {
	const raw = "https://private-user:private-pass@private-host.invalid?key=private-query#private-fragment"
	salt := make([]byte, 32)
	fingerprint := func(endpoint string) string {
		mac := hmac.New(sha256.New, salt)
		mac.Write([]byte("embedding.url.ollama\x00" + endpoint))
		return hex.EncodeToString(mac.Sum(nil)[:8])
	}
	tag := fingerprint(raw)
	for _, tc := range []struct{ name, endpoint, status, outcome string }{
		{"same", raw, "ok", "ok"},
		{"different", raw + "-changed", "fail", "skipped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GRAYMATTER_OLLAMA_URL", tc.endpoint)
			stderr, err := os.CreateTemp(t.TempDir(), "stderr-*")
			if err != nil {
				t.Fatal(err)
			}
			original := os.Stderr
			os.Stderr = stderr
			t.Cleanup(func() {
				os.Stderr = original
				stderr.Close()
			})
			dir := configServer(t, func() []rpc.ConfigEntry {
				return []rpc.ConfigEntry{
					{Name: "embedding.family", Class: "identity", Value: "ollama", Source: "default"},
					{Name: "embedding.url.ollama", Class: "identity", Source: "env"},
					{Name: "secret.ollama_endpoint", Class: "secret", Value: tag, Source: "env"},
				}
			})
			if err := os.WriteFile(filepath.Join(dir, "config.salt"), salt, 0o600); err != nil {
				t.Fatal(err)
			}
			old := dataDir
			dataDir = dir
			t.Cleanup(func() { dataDir = old })
			out, err := runOpeningHook(t, "user-prompt", "remember shared: sample fact")
			if err != nil {
				t.Fatal("hook failed")
			}
			log, err := os.ReadFile(filepath.Join(dir, "hooks.log"))
			var entry struct{ Outcome string }
			if err != nil || json.Unmarshal(log, &entry) != nil || entry.Outcome != tc.outcome {
				t.Fatal("wrong hook outcome")
			}
			check := checkDaemonConfig(dir)
			if check == nil || check.Status != tc.status || !strings.Contains(check.Detail, "embedding.url.ollama") {
				t.Fatal("wrong diagnostic status")
			}
			if tc.status == "ok" && !strings.Contains(out, "Saved to shared memory") ||
				tc.status == "fail" && !strings.Contains(out, "different embedding endpoint") {
				t.Fatal("wrong hook message")
			}
			diagnostics, err := os.ReadFile(stderr.Name())
			if err != nil {
				t.Fatal(err)
			}
			for _, text := range []string{out, string(log), string(diagnostics), check.Detail, check.Hint} {
				if strings.Contains(text, "private-") || strings.Contains(text, tag) || strings.Contains(text, fingerprint(tc.endpoint)) {
					t.Fatal("private endpoint or fingerprint in output")
				}
			}
		})
	}
}

func TestHookDaemonMismatchSkipsWithoutBlocking(t *testing.T) {
	for _, tc := range []struct{ event, prompt string }{
		{"session-start", ""}, {"user-prompt", "private text"}, {"user-prompt", "remember: private text"},
		{"user-prompt", "remember shared: private text"}, {"pre-compact", ""}, {"session-end", ""},
	} {
		t.Run(tc.event+"/"+tc.prompt, func(t *testing.T) {
			dir := withHooksEnv(t)
			old := openHookEventStore
			t.Cleanup(func() { openHookEventStore = old })
			openHookEventStore = func(ctx context.Context, _ string, wait bool) (cliStore, error) {
				if got := daemonProject(ctx); got != deriveAgentID(mustWorkdir()) || wait != (tc.event == "pre-compact") {
					t.Fatalf("project=%q wait=%t", got, wait)
				}
				return nil, fmt.Errorf("private transport detail: %w", &daemon.ConfigError{Message: hookEndpointMismatch})
			}
			out, err := runOpeningHook(t, tc.event, tc.prompt)
			if err != nil {
				t.Fatal(err)
			}
			log, err := os.ReadFile(filepath.Join(dir, "hooks.log"))
			var entry struct{ Outcome, Detail string }
			if err != nil || json.Unmarshal(log, &entry) != nil || entry.Outcome != "skipped" ||
				strings.Count(entry.Detail, hookEndpointMismatch) != 1 || strings.Contains(out+entry.Detail, "private") {
				t.Fatalf("output=%q log=%s err=%v", out, log, err)
			}
			if tc.event == "pre-compact" || tc.event == "session-end" {
				if out != "" || !strings.Contains(entry.Detail, "Checkpoint skipped") {
					t.Fatalf("output=%q detail=%q", out, entry.Detail)
				}
				return
			}
			var msg map[string]string
			if json.Unmarshal([]byte(out), &msg) != nil || len(msg) != 1 || strings.Count(msg["systemMessage"], hookEndpointMismatch) != 1 {
				t.Fatalf("expected a single system message, got %q", out)
			}
			if strings.HasPrefix(tc.prompt, "remember") && !strings.Contains(msg["systemMessage"], "not saved") {
				t.Fatalf("missing write outcome: %q", out)
			}
		})
	}
}

type hookWarningStore struct {
	*fakeStore
	warnings []string
}

func (s *hookWarningStore) DaemonConfigWarnings() []string { return s.warnings }

func (s *hookWarningStore) Remember(ctx context.Context, _, _ string) error {
	s.warnings = []string{"First warning.", "New warning."}
	if !reportExtractionWarnings(ctx, []string{"Extraction warning.", "Extraction warning."}) {
		return errors.New("missing warning receiver")
	}
	return nil
}

func (s *hookWarningStore) PutShared(ctx context.Context, text string) error {
	return s.Remember(ctx, "", text)
}

func TestHookWarningsOncePerEventAndOnlyInLog(t *testing.T) {
	dir := withHooksEnv(t)
	old := openHookEventStore
	t.Cleanup(func() { openHookEventStore = old })
	var store *hookWarningStore
	openHookEventStore = func(context.Context, string, bool) (cliStore, error) {
		store = &hookWarningStore{fakeStore: &fakeStore{}, warnings: []string{"First warning."}}
		return store, nil
	}
	for i, prompt := range []string{"remember: private text", "remember shared: private text"} {
		out, err := runOpeningHook(t, "user-prompt", prompt)
		if err != nil || !store.closed.Load() || !strings.HasPrefix(out, "Saved to") || strings.Contains(out, "warning") {
			t.Fatalf("output=%q err=%v", out, err)
		}
		log, err := os.ReadFile(filepath.Join(dir, "hooks.log"))
		if err != nil || strings.Contains(string(log), "private text") || strings.Count(string(log), `"outcome":"warning"`) != i+1 {
			t.Fatalf("log=%s err=%v", log, err)
		}
		for _, want := range []string{"First warning.", "New warning.", "Extraction warning."} {
			if strings.Count(string(log), want) != i+1 {
				t.Fatalf("expected one %q per event: %s", want, log)
			}
		}
	}
}

func TestHookDaemonMismatchDuringReconnect(t *testing.T) {
	withHooksEnv(t)
	old := openHookEventStore
	t.Cleanup(func() { openHookEventStore = old })
	dead := &fakeStore{}
	dead.dead.Store(true)
	openHookEventStore = func(context.Context, string, bool) (cliStore, error) {
		return newReconnectingStoreAt(dead, func() (cliStore, error) {
			return nil, &daemon.ConfigError{Message: hookEndpointMismatch}
		}), nil
	}
	out, err := runOpeningHook(t, "user-prompt", "remember: private text")
	if err != nil || !dead.closed.Load() || !strings.Contains(out, hookEndpointMismatch) || strings.Contains(out, "private text") {
		t.Fatalf("output=%q err=%v", out, err)
	}
}

type hookConfigRecallStore struct{ *hookRecallStub }

func (*hookConfigRecallStore) Close() error { return nil }

func TestHookPartialDaemonMismatchPreservesRecall(t *testing.T) {
	for _, policy := range []string{"native", "lexical"} {
		t.Run(policy, func(t *testing.T) {
			route := runtimeContext{agentID: "example", storeDir: t.TempDir()}
			payload := hookEventPayload{Prompt: "shipping", SessionID: "session"}
			old := openHookEventStore
			t.Cleanup(func() { openHookEventStore = old })
			openHookEventStore = func(context.Context, string, bool) (cliStore, error) {
				return &hookConfigRecallStore{&hookRecallStub{
					agentFacts: []string{"shipping records"},
					sharedErr:  &daemon.ConfigError{Message: hookEndpointMismatch},
				}}, nil
			}
			for i := range 2 {
				out, err := hookUserPromptWithPolicyAt(route, payload, policy)
				if err != nil || strings.Count(out, hookEndpointMismatch) != 1 || strings.Contains(out, "shipping records") != (i == 0) {
					t.Fatalf("turn %d output=%q err=%v", i, out, err)
				}
			}
		})
	}
}

func TestHookConnectionsReportKeyDifferencesOnce(t *testing.T) {
	const privateKey = "synthetic-client-value"
	const remoteFingerprint = "123456789abcdef0"
	for _, event := range []string{"session-start", "user-prompt", "pre-compact", "session-end"} {
		t.Run(event, func(t *testing.T) {
			dir := configServer(t, func() []rpc.ConfigEntry {
				return []rpc.ConfigEntry{
					{Name: "embedding.family", Class: "identity", Value: "openai", Source: "default"},
					{Name: "key.openai", Class: "secret", Value: remoteFingerprint, Source: "env"},
					{Name: "key.voyage", Class: "secret", Value: remoteFingerprint, Source: "env"},
				}
			})
			t.Setenv("OPENAI_API_KEY", privateKey)
			t.Setenv("VOYAGE_API_KEY", "synthetic-inactive-value")
			route := runtimeContext{agentID: "project", storeDir: dir}
			payload := hookEventPayload{Prompt: "private hook prompt"}
			conn, err := openHookConnection(t.Context(), route, payload, event, event == "pre-compact")
			if err != nil {
				t.Fatal(err)
			}
			if err := conn.close(); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(filepath.Join(dir, "hooks.log"))
			var record struct{ Event, Outcome, Detail string }
			if err != nil || json.Unmarshal(raw, &record) != nil || record.Event != event ||
				record.Outcome != "warning" || strings.Count(record.Detail, "OpenAI") != 1 {
				t.Fatal("expected exactly one warning for the active provider")
			}
			for _, hidden := range []string{privateKey, remoteFingerprint, payload.Prompt, "Voyage", "synthetic-inactive-value"} {
				if strings.Contains(string(raw), hidden) {
					t.Fatal("hook logged private material or an inactive provider")
				}
			}
		})
	}
}
