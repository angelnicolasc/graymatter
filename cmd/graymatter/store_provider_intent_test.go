package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/daemon"
	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/procidentity"
	"github.com/angelnicolasc/graymatter/pkg/memory"
)

func writeProviderPause(t *testing.T, dir, provider string) daemon.OpenState {
	t.Helper()
	state := daemon.OpenState{
		Phase: "paused", Provider: provider, Previous: "voyage",
		PID: 42, Started: 1, Adopted: true, Total: 8, Done: 3,
	}
	b, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "open-progress.json"), b, 0600); err != nil {
		t.Fatal(err)
	}
	return state
}

func TestProviderChangePermissions(t *testing.T) {
	t.Setenv("GRAYMATTER_OLLAMA_MODEL", "another-model")
	t.Setenv("GRAYMATTER_HOOK_CHILD", "")
	t.Setenv("OPENAI_API_KEY", "synthetic")
	t.Setenv("VOYAGE_API_KEY", "synthetic")
	pause := daemon.OpenState{Phase: "paused", Provider: "ollama:original-model"}
	for _, tc := range []struct {
		choice          string
		command, change bool
	}{
		{"auto", true, false}, {"keyword", false, false}, {"ollama", true, false},
		{"openai", true, true}, {"voyage", true, true},
	} {
		t.Run(tc.choice, func(t *testing.T) {
			t.Setenv("GRAYMATTER_EMBEDDING", tc.choice)
			if initialIntent(false).Check(pause) == nil || (initialIntent(true).Check(pause) == nil) != tc.command ||
				(providerChangeIntent().Check(pause) == nil) != tc.change {
				t.Fatal("unexpected permission to resume")
			}
			t.Setenv("GRAYMATTER_HOOK_CHILD", "1")
			if initialIntent(true).Check(pause) == nil || providerChangeIntent().Check(pause) == nil {
				t.Fatal("a background hook child inherited permission to resume")
			}
		})
	}
	t.Setenv("GRAYMATTER_EMBEDDING", "openai")
	if providerChangeIntent().Check(daemon.OpenState{Phase: "paused", Provider: "unknown"}) == nil {
		t.Fatal("an unknown destination was treated as a different provider")
	}
}

func TestPassiveOpensPreserveProviderPause(t *testing.T) {
	dir := withHooksEnv(t)
	t.Setenv("GRAYMATTER_HOOK_CHILD", "")
	t.Setenv("GRAYMATTER_OLLAMA_URL", "http://127.0.0.1:1")
	t.Setenv("GRAYMATTER_EMBEDDING", "ollama")
	initial := writeProviderPause(t, dir, "openai:sample")
	check := func(store cliStore, err error) {
		t.Helper()
		if err == nil {
			_ = store.Close()
			t.Fatal("passive client opened a paused store")
		}
		var deferred *daemon.OpenDeferredError
		if !errors.As(err, &deferred) || deferred.State != initial {
			t.Fatalf("passive client changed a pause: %v", err)
		}
	}
	check(openStore())
	check(openStoreAt(dir))
	check(openTUIStore(false))
	check(openMCPStoreContext(t.Context(), dir, false))
	t.Setenv("GRAYMATTER_HOOK_CHILD", "1")
	check(openCommandStore())
	if _, err := os.Stat(filepath.Join(dir, "gray.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("passive opening touched the database")
	}
	t.Setenv("GRAYMATTER_HOOK_CHILD", "")
	initial = writeProviderPause(t, dir, "ollama:other-model")
	check(openMCPStoreContext(t.Context(), dir, true))
	check(openHookStore(t.Context(), dir, false))
	check(openHookStore(t.Context(), dir, true))
}

func TestDirectProviderDeferralPreservesPause(t *testing.T) {
	if _, err := procidentity.Inspect(os.Getpid()); errors.Is(err, errors.ErrUnsupported) {
		t.Skip(err)
	} else if err != nil {
		t.Fatal(err)
	}
	for _, operation := range []string{"hook", "unavailable", "interrupted"} {
		t.Run(operation, func(t *testing.T) {
			dir := t.TempDir()
			if operation != "interrupted" {
				writeProviderPause(t, dir, "openai:sample")
			}
			intent := daemon.OpenIntent{Quiet: true, ResumePaused: operation != "hook"}
			if operation == "hook" {
				intent.ExplicitFamily = "ollama"
			}
			op := newDirectOpening(t.Context(), dir, intent, operation == "hook")
			if err := op.owner.WaitForOpen(t.Context(), intent); err != nil {
				t.Fatal(err)
			}
			if err := op.progress(memory.OpenProgress{Phase: "opening"}); err != nil {
				t.Fatal(err)
			}
			p := memory.OpenProgress{Phase: "reembedding", Provider: "openai", Adopted: true, Unavailable: true}
			if operation == "hook" {
				p = memory.OpenProgress{Phase: "reembedding", Provider: "ollama", Scanning: true}
			}
			err := op.progress(p)
			if operation == "interrupted" {
				if err != nil {
					t.Fatalf("an unavailable provider blocked keyword use without a pause: %v", err)
				}
				if err := op.owner.Ready(); err != nil {
					t.Fatal(err)
				}
				return
			}
			var deferred *daemon.OpenDeferredError
			if !errors.As(err, &deferred) {
				t.Fatalf("expected a deferral: %v", err)
			}
			if err := op.progress(memory.OpenProgress{Phase: "failed", Err: errors.Join(memory.ErrOpenAborted, err)}); err != nil {
				t.Fatal(err)
			}
			st, err := daemon.ReadOpenProgress(dir)
			if err != nil || st.Phase != "paused" || st.Provider != "openai:sample" || st.Previous != "voyage" ||
				!strings.Contains(st.Description(), "5 facts left") {
				t.Fatalf("pause after deferral: %+v, %v", st, err)
			}
			if operation == "unavailable" && st.Reason != "provider_unavailable" {
				t.Fatalf("lost the reason for retaining the pause: %+v", st)
			}
		})
	}
}

func TestDaemonRunRejectsLatePause(t *testing.T) {
	oldDir := dataDir
	t.Cleanup(func() { dataDir = oldDir })
	dataDir = t.TempDir()
	t.Setenv("GRAYMATTER_EMBEDDING", "auto")
	t.Setenv("GRAYMATTER_OLLAMA_URL", "http://127.0.0.1:1")
	for _, key := range []string{"OPENAI_API_KEY", "VOYAGE_API_KEY", "ANTHROPIC_API_KEY"} {
		t.Setenv(key, "")
	}
	pause := writeProviderPause(t, dataDir, "ollama:sample")
	for _, extra := range [][]string{
		nil,
		{"--pause-owner", "42-2", "--resume-paused"},
		{"--pause-owner", "42-1", "--resume-family", "ollama"},
	} {
		cmd := daemonRunCmd()
		for _, name := range []string{"client-start", "resume-paused", "resume-family", "pause-owner"} {
			if f := cmd.Flags().Lookup(name); f == nil || !f.Hidden {
				t.Fatalf("expected hidden flag %q", name)
			}
		}
		if err := cmd.ParseFlags(append([]string{"--client-start", "--idle-exit", "1s"}, extra...)); err != nil {
			t.Fatal(err)
		}
		var deferred *daemon.OpenDeferredError
		if err := cmd.RunE(cmd, nil); !errors.As(err, &deferred) || deferred.State != pause {
			t.Fatalf("client-started daemon ignored a pause: %v", err)
		}
		if state, err := daemon.ReadOpenProgress(dataDir); err != nil || state != pause {
			t.Fatalf("client-started daemon changed the pause: %+v, %v", state, err)
		}
	}
}
