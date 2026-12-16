package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/daemon"
	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/procidentity"
	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/session"
)

func providerEventEnv(t *testing.T, choice string) string {
	t.Helper()
	dir := withHooksEnv(t)
	for _, k := range []string{"GRAYMATTER_HOOK_CHILD", "GRAYMATTER_KG", "OPENAI_API_KEY", "VOYAGE_API_KEY", "ANTHROPIC_API_KEY"} {
		t.Setenv(k, "")
	}
	t.Setenv("GRAYMATTER_OLLAMA_URL", "http://127.0.0.1:1")
	t.Setenv("GRAYMATTER_OLLAMA_MODEL", "another-model")
	t.Setenv("GRAYMATTER_EMBEDDING", choice)
	if choice == "" {
		if err := os.Unsetenv("GRAYMATTER_EMBEDDING"); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func liveProviderOpening(t *testing.T, dir string) daemon.OpenState {
	t.Helper()
	info, err := procidentity.Inspect(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	state := daemon.OpenState{
		PID: os.Getpid(), Started: info.Started, Phase: "reembedding",
		Provider: "ollama:original-model", Adopted: true, Done: 1, Total: 3,
	}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "open-progress.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	return state
}

func providerHookDetail(t *testing.T, dir, event, outcome string) string {
	t.Helper()
	log, err := os.ReadFile(filepath.Join(dir, "hooks.log"))
	var entry struct{ Event, Outcome, Detail string }
	if err != nil || json.Unmarshal(log, &entry) != nil || entry.Event != event || entry.Outcome != outcome {
		t.Fatalf("expected one %s record for %s, got %s, err=%v", outcome, event, log, err)
	}
	return entry.Detail
}

func TestHookProviderOpeningPolicy(t *testing.T) {
	for _, mode := range []struct{ name, choice string }{
		{"unset", ""}, {"automatic", "auto"}, {"keyword", "keyword"}, {"same-family", "ollama"},
		{"child", "openai"}, {"in-progress", "ollama"},
	} {
		for _, tc := range []struct{ event, policy, prompt string }{
			{"session-start", "native", ""},
			{"user-prompt", "native", "private text"},
			{"user-prompt", "lexical", "private text"},
			{"user-prompt", "native", "remember: private text"},
			{"user-prompt", "lexical", "remember shared: private text"},
			{"pre-compact", "native", ""},
			{"session-end", "native", ""},
		} {
			// The waiting path uses a virtual clock in TestPreCompactProviderDeadline.
			if mode.name == "in-progress" && tc.event == "pre-compact" {
				continue
			}
			t.Run(mode.name+"/"+tc.event+"/"+tc.policy+"/"+tc.prompt, func(t *testing.T) {
				dir := providerEventEnv(t, mode.choice)
				var state daemon.OpenState
				if mode.name == "in-progress" {
					state = liveProviderOpening(t, dir)
				} else {
					state = writeProviderPause(t, dir, "ollama:original-model")
				}
				if mode.name == "child" {
					t.Setenv("OPENAI_API_KEY", "synthetic")
					t.Setenv("OPENAI_BASE_URL", "http://127.0.0.1:1")
					t.Setenv("GRAYMATTER_HOOK_CHILD", "1")
				}
				oldOpen, oldChild := openHookEventStore, newHookConsolidateCommand
				t.Cleanup(func() { openHookEventStore, newHookConsolidateCommand = oldOpen, oldChild })
				newHookConsolidateCommand = func(string, runtimeContext) *exec.Cmd {
					t.Fatal("skipped checkpoint started consolidation")
					return nil
				}
				calls := 0
				openHookEventStore = func(ctx context.Context, path string, wait bool) (cliStore, error) {
					calls++
					if wait != (tc.event == "pre-compact") {
						t.Fatalf("unexpected wait=%t", wait)
					}
					return oldOpen(ctx, path, wait)
				}
				out, err := runOpeningHookPolicy(t, tc.event, tc.prompt, tc.policy)
				if err != nil || calls != 1 {
					t.Fatalf("opens=%d err=%v", calls, err)
				}
				if got, err := daemon.ReadOpenProgress(dir); err != nil || got != state {
					t.Fatalf("opening state changed: %+v, err=%v", got, err)
				}
				if _, err := os.Stat(filepath.Join(dir, "gray.db")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("deferred hook touched the database: %v", err)
				}
				detail := providerHookDetail(t, dir, tc.event, "skipped")
				if !strings.Contains(detail, state.Phase) || strings.Contains(detail+out, "private text") {
					t.Fatalf("unexpected detail=%q output=%q", detail, out)
				}
				if tc.event == "pre-compact" || tc.event == "session-end" {
					if out != "" || !strings.Contains(detail, "Checkpoint skipped") {
						t.Fatalf("output=%q detail=%q", out, detail)
					}
					return
				}
				var msg map[string]string
				if json.Unmarshal([]byte(out), &msg) != nil || len(msg) != 1 || msg["systemMessage"] == "" || !strings.Contains(detail, msg["systemMessage"]) {
					t.Fatalf("expected only the opening notice, got %q", out)
				}
				if strings.HasPrefix(tc.prompt, "remember") && !strings.Contains(msg["systemMessage"], "not saved") {
					t.Fatalf("missing write outcome: %q", out)
				}
			})
		}
	}
}

type providerCheckpointStore struct {
	*fakeStore
	saved []session.Checkpoint
}

func (s *providerCheckpointStore) CheckpointSave(cp session.Checkpoint) (session.Checkpoint, error) {
	s.saved = append(s.saved, cp)
	return cp, nil
}

func TestPreCompactProviderDeadline(t *testing.T) {
	for _, mode := range []string{"ready", "canceled", "late-store"} {
		t.Run(mode, func(t *testing.T) {
			dir := providerEventEnv(t, "ollama")
			liveProviderOpening(t, dir)
			synctest.Test(t, func(t *testing.T) {
				store := &providerCheckpointStore{fakeStore: &fakeStore{}}
				old := openHookEventStore
				defer func() { openHookEventStore = old }()
				calls := 0
				openHookEventStore = func(ctx context.Context, path string, wait bool) (cliStore, error) {
					calls++
					deadline, ok := ctx.Deadline()
					if !wait || !ok || deadline.Sub(time.Now()) != 60*time.Second {
						t.Fatalf("wait=%t deadline=%v", wait, deadline)
					}
					var ready <-chan time.Time
					if mode == "ready" {
						ready = time.After(60*time.Second - time.Nanosecond)
					}
					select {
					case <-ready:
						return store, nil
					case <-ctx.Done():
						if mode == "late-store" {
							return store, nil
						}
						return nil, ctx.Err()
					}
				}
				out, err := runOpeningHook(t, "pre-compact", "")
				if err != nil || calls != 1 || out != "" {
					t.Fatalf("opens=%d output=%q err=%v", calls, out, err)
				}
				if mode == "ready" {
					if len(store.saved) != 1 || store.saved[0].Metadata["event"] != "pre-compact" || !store.closed.Load() {
						t.Fatalf("saved=%+v closed=%t", store.saved, store.closed.Load())
					}
					if got := providerHookDetail(t, dir, "pre-compact", "ok"); got != "checkpointed" {
						t.Fatalf("detail=%q", got)
					}
					return
				}
				detail := providerHookDetail(t, dir, "pre-compact", "skipped")
				if len(store.saved) != 0 || store.closed.Load() != (mode == "late-store") || !strings.Contains(detail, "deadline (reembedding)") {
					t.Fatalf("saved=%+v closed=%t detail=%q", store.saved, store.closed.Load(), detail)
				}
			})
		})
	}
}
