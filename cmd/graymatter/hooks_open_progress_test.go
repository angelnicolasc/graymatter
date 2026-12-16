package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/daemon"
	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/procidentity"
	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/session"
)

func TestHookOpeningDeferralByEvent(t *testing.T) {
	for _, phase := range []string{"migrating", "reembedding", "paused"} {
		for _, tc := range []struct{ event, prompt string }{{"session-start", ""}, {"user-prompt", "query"},
			{"user-prompt", "remember: confidential"}, {"user-prompt", "remember shared: confidential"},
			{"pre-compact", ""}, {"session-end", ""}} {
			t.Run(phase+"/"+tc.event+"/"+tc.prompt, func(t *testing.T) {
				dir := withHooksEnv(t)
				old := openHookEventStore
				t.Cleanup(func() { openHookEventStore = old })
				calls := 0
				openHookEventStore = func(ctx context.Context, gotDir string, wait bool) (cliStore, error) {
					calls++
					if gotDir != dir || wait != (tc.event == "pre-compact") {
						t.Fatalf("open dir=%s wait=%t", gotDir, wait)
					}
					return nil, &daemon.OpenDeferredError{State: daemon.OpenState{PID: 1, Phase: phase, Provider: "ollama", Done: 1, Total: 3}}
				}
				out, err := runOpeningHook(t, tc.event, tc.prompt)
				if err != nil || calls != 1 {
					t.Fatalf("hook calls=%d err=%v", calls, err)
				}
				log, err := os.ReadFile(filepath.Join(dir, "hooks.log"))
				var entry struct{ Outcome, Detail string }
				if err != nil || json.Unmarshal(log, &entry) != nil || entry.Outcome != "skipped" || !strings.Contains(entry.Detail, phase) || strings.Contains(entry.Detail, "confidential") {
					t.Fatalf("log=%s err=%v", log, err)
				}
				if tc.event == "pre-compact" || tc.event == "session-end" {
					if out != "" || !strings.Contains(entry.Detail, "Checkpoint skipped") {
						t.Fatalf("output=%q detail=%q", out, entry.Detail)
					}
				} else {
					var msg map[string]string
					if json.Unmarshal([]byte(out), &msg) != nil || len(msg) != 1 || msg["systemMessage"] == "" || !strings.Contains(entry.Detail, msg["systemMessage"]) {
						t.Fatalf("expected system message, got %q", out)
					}
					if phase == "paused" && !strings.Contains(msg["systemMessage"], "graymatter recall <agent-id> <query>") || phase == "reembedding" && !strings.Contains(msg["systemMessage"], "ollama") || phase == "migrating" && !strings.Contains(msg["systemMessage"], "optimizing") {
						t.Fatalf("phase %s is unclear: %q", phase, out)
					}
					if strings.HasPrefix(tc.prompt, "remember") && !strings.Contains(msg["systemMessage"], "not saved") {
						t.Fatalf("missing write outcome: %q", out)
					}
				}
				if _, err := os.Stat(filepath.Join(dir, "gray.db")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("deferred hook touched store: %v", err)
				}
			})
		}
	}
}

func runOpeningHook(t *testing.T, event, prompt string) (string, error) {
	t.Helper()
	return runOpeningHookPolicy(t, event, prompt, "native")
}

func runOpeningHookPolicy(t *testing.T, event, prompt, policy string) (string, error) {
	t.Helper()
	cwd := mustWorkdir()
	t.Setenv("CLAUDE_PROJECT_DIR", cwd)
	input, err := os.CreateTemp(t.TempDir(), "payload-*")
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	if err := json.NewEncoder(input).Encode(hookEventPayload{CWD: cwd, Prompt: prompt}); err != nil {
		t.Fatal(err)
	}
	if _, err := input.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	stdin := os.Stdin
	os.Stdin = input
	defer func() { os.Stdin = stdin }()
	out := captureStdout(t, func() { err = runHookEventWithPolicy(event, false, policy) })
	return out, err
}

func TestPreCompactOpeningDeadlineLogsLastLivePhase(t *testing.T) {
	dir := withHooksEnv(t)
	info, err := procidentity.Inspect(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	state := daemon.OpenState{PID: os.Getpid(), Started: info.Started, Phase: "reembedding", Provider: "ollama", Done: 1, Total: 3}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "open-progress.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	old := openHookEventStore
	t.Cleanup(func() { openHookEventStore = old })
	openHookEventStore = func(context.Context, string, bool) (cliStore, error) { return nil, context.DeadlineExceeded }
	out, err := runOpeningHook(t, "pre-compact", "")
	if err != nil || out != "" {
		t.Fatalf("out=%q err=%v", out, err)
	}
	log, err := os.ReadFile(filepath.Join(dir, "hooks.log"))
	var entry struct{ Outcome, Detail string }
	if err != nil || json.Unmarshal(log, &entry) != nil || entry.Outcome != "skipped" || !strings.Contains(entry.Detail, "deadline (reembedding)") {
		t.Fatalf("log=%s err=%v", log, err)
	}
}
func TestHookDirectOpeningDeferralExplainsAction(t *testing.T) {
	for phase, reason := range map[string]string{"migrating": "optimization", "building": "Rebuilding", "reembedding": "re-embedding"} {
		got := hookDeferredOpenMessage(daemon.OpenState{Phase: phase})
		if !strings.Contains(got, reason) || !strings.Contains(got, "pending") || !strings.Contains(got, "graymatter recall <agent-id> <query>") {
			t.Fatalf("%s direct deferral: %q", phase, got)
		}
	}
}

type checkpointAfterOpening struct {
	*fakeStore
	saved session.Checkpoint
}

func (s *checkpointAfterOpening) CheckpointSave(cp session.Checkpoint) (session.Checkpoint, error) {
	s.saved = cp
	return cp, nil
}

func TestPreCompactOpeningBudgetAndCheckpoint(t *testing.T) {
	old := openHookEventStore
	t.Cleanup(func() { openHookEventStore = old })
	ready := &checkpointAfterOpening{fakeStore: &fakeStore{}}
	before := time.Now()
	openHookEventStore = func(ctx context.Context, _ string, wait bool) (cliStore, error) {
		deadline, ok := ctx.Deadline()
		if !wait || !ok || deadline.Before(before.Add(60*time.Second)) || deadline.After(time.Now().Add(60*time.Second)) {
			t.Fatalf("wait=%t deadline=%v", wait, deadline)
		}
		return ready, nil
	}
	out, err := hookCheckpointAt(runtimeContext{storeDir: t.TempDir(), agentID: "project"}, hookEventPayload{}, "pre-compact")
	if err != nil || out != "" || ready.saved.AgentID != "project" || !ready.closed.Load() {
		t.Fatalf("out=%q saved=%+v err=%v", out, ready.saved, err)
	}
}

func TestSessionEndConsolidationChildRetainsHookIntent(t *testing.T) {
	t.Setenv("GRAYMATTER_HOOK_CHILD", "0")
	route := runtimeContext{storeDir: t.TempDir(), agentID: "project"}
	cmd := hookConsolidateCommand("graymatter", route)
	if !slices.Equal(cmd.Args, []string{"graymatter", "consolidate", "project", "--dir", route.storeDir}) ||
		!slices.Contains(cmd.Environ(), "GRAYMATTER_HOOK_CHILD=1") || slices.Contains(cmd.Environ(), "GRAYMATTER_HOOK_CHILD=0") {
		t.Fatal("consolidation child lost the selected store or hook intent")
	}
}
