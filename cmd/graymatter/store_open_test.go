package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	graymatter "github.com/angelnicolasc/graymatter"
	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/daemon"
	"github.com/angelnicolasc/graymatter/pkg/memory"
	"github.com/spf13/cobra"
)

func TestDirectHookOpeningLimits(t *testing.T) {
	for _, tc := range []struct {
		phase               string
		total               int
		fallback, deferWork bool
	}{
		{"migrating", 10000, false, false},
		{"migrating", 10001, false, true},
		{"building", 10001, false, false},
		{"building", 10001, true, true},
		{"reembedding", 0, false, true},
	} {
		dir := t.TempDir()
		op := newDirectOpening(t.Context(), dir, daemon.OpenIntent{Quiet: true}, true)
		if err := op.progress(memory.OpenProgress{Phase: "opening"}); err != nil {
			t.Fatal(err)
		}
		err := op.progress(memory.OpenProgress{Phase: tc.phase, Total: tc.total, JSONFallback: tc.fallback})
		if tc.deferWork {
			var deferred *daemon.OpenDeferredError
			if !errors.As(err, &deferred) || deferred.State.Phase != tc.phase || deferred.State.JSONFallback != tc.fallback {
				t.Fatalf("%+v: %v", tc, err)
			}
			if err := op.progress(memory.OpenProgress{Phase: "failed", Err: errors.Join(memory.ErrOpenAborted, err)}); err != nil {
				t.Fatal(err)
			}
		} else {
			if err != nil {
				t.Fatal(err)
			}
			if err := op.owner.Ready(); err != nil {
				t.Fatal(err)
			}
		}
		if p, err := daemon.ReadOpenProgress(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%+v left a record: %+v, %v", tc, p, err)
		}
	}
}

func TestOpeningDiagnosticsAndResume(t *testing.T) {
	oldDir, oldJSON, oldDirect := dataDir, jsonOut, noDaemon
	defer func() { dataDir, jsonOut, noDaemon = oldDir, oldJSON, oldDirect }()
	dataDir, jsonOut, noDaemon = t.TempDir(), true, true
	t.Setenv("GRAYMATTER_EMBEDDING", "auto")
	t.Setenv("GRAYMATTER_OLLAMA_URL", "http://127.0.0.1:1")
	for _, key := range []string{"VOYAGE_API_KEY", "OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GRAYMATTER_HOOK_CHILD"} {
		t.Setenv(key, "")
	}
	path := filepath.Join(dataDir, "open-progress.json")
	for _, phase := range []string{"migrating", "paused"} {
		st := daemon.OpenState{Phase: phase, PID: os.Getpid(), Started: 1, Total: 5, Done: 2, Provider: "test"}
		record, err := json.Marshal(st)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, record, 0600); err != nil {
			t.Fatal(err)
		}
		checks := []func(*cobra.Command) error{runStatus, runDoctorEmbeddings, func(cmd *cobra.Command) error { return daemonStatusCmd().RunE(cmd, nil) }}
		if phase == "paused" {
			checks = append(checks, func(cmd *cobra.Command) error { return daemonStopCmd().RunE(cmd, nil) })
		}
		for _, run := range checks {
			cmd := &cobra.Command{}
			cmd.SetContext(t.Context())
			var out bytes.Buffer
			cmd.SetOut(&out)
			if err := run(cmd); err != nil {
				t.Fatal(err)
			}
			var got struct {
				Opening daemon.OpenState
				Message string
			}
			if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.Opening != st || got.Message != st.Description() {
				t.Fatalf("%s diagnostic: %q, %v", phase, out.String(), err)
			}
		}
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, record) {
			t.Fatalf("%s changed: %v", phase, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dataDir, "gray.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("inspection created the store: %v", err)
	}
	// Both interactive clients keep a reconnecting handle. If the daemon
	// dies during a provider switch, a redial must respect the pause too.
	dead := &fakeStore{}
	dead.dead.Store(true)
	if _, err := newReconnectingStore(dead).ListAgents(); err == nil || !strings.Contains(err.Error(), "paused") {
		t.Fatalf("interactive redial: %v", err)
	}
	if err := runDoctorHealth(&cobra.Command{}); err == nil || !strings.Contains(err.Error(), "paused") {
		t.Fatalf("health: %v", err)
	}
	export := exportCmd()
	if err := export.RunE(export, nil); err == nil || !strings.Contains(err.Error(), "paused") {
		t.Fatalf("export: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "MEMORY.md"), []byte("project"), 0600); err != nil {
		t.Fatal(err)
	}
	if check := hooksStoreCheck(); !strings.Contains(check.Detail, "paused") {
		t.Fatalf("hook inspection: %+v", check)
	}
	t.Setenv("GRAYMATTER_HOOK_CHILD", "1")
	if s, err := openCommandStore(); err == nil {
		_ = s.Close()
		t.Fatal("hook child resumed paused work")
	}
	t.Setenv("GRAYMATTER_HOOK_CHILD", "")
	if s, err := openStore(); err == nil {
		_ = s.Close()
		t.Fatal("ordinary open resumed paused work")
	}
	s, err := openCommandStore()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pause not cleared: %v", err)
	}
}

func TestExplicitOpeningFamily(t *testing.T) {
	t.Setenv("GRAYMATTER_EMBEDDING", "auto")
	cfg := graymatter.DefaultConfig()
	cfg.OpenAIAPIKey = "test"
	if got := explicitEmbeddingFamily(cfg); got != "" {
		t.Fatalf("automatic selection requested %q", got)
	}
	cfg.EmbeddingMode = graymatter.EmbeddingOpenAI
	family := explicitEmbeddingFamily(cfg)
	if family != "openai:"+cfg.OpenAIModel {
		t.Fatalf("family = %q", family)
	}
	intent := daemon.OpenIntent{ExplicitFamily: family}
	st := daemon.OpenState{Phase: "paused", Provider: family}
	if intent.Check(st) == nil {
		t.Fatal("same family resumed a pause")
	}
	st.Provider = "ollama:another"
	if err := intent.Check(st); err != nil {
		t.Fatal(err)
	}
	cfg.OpenAIAPIKey = ""
	if got := explicitEmbeddingFamily(cfg); got != "" {
		t.Fatalf("missing key requested %q", got)
	}
}

type openingTestProvider struct {
	dims   int
	before func() error
}

func (p openingTestProvider) Name() string    { return "test" }
func (p openingTestProvider) Dimensions() int { return p.dims }
func (p openingTestProvider) Embed(ctx context.Context, text string) ([]float32, error) {
	if p.before != nil {
		if err := p.before(); err != nil {
			return nil, err
		}
	}
	v := make([]float32, p.dims)
	v[0] = float32(len(text))
	return v, nil
}

func TestOpenStopBetweenFacts(t *testing.T) {
	dir := t.TempDir()
	cfg := memory.StoreConfig{DataDir: dir, StrictWrite: true, Embedder: openingTestProvider{dims: 4}}
	s, err := memory.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"active project", "stored preference", "team convention"} {
		if err := s.Put(t.Context(), "example", text); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	calls := 0
	cfg.Embedder = openingTestProvider{dims: 8, before: func() error {
		calls++
		state, err := daemon.ReadOpenProgress(dir)
		if err != nil || !state.Adopted || state.Deadline.IsZero() || state.Phase != "reembedding" {
			t.Errorf("provider state: %+v, %v", state, err)
			return errors.New("unexpected provider state")
		}
		if calls == 1 {
			// Simulate stop arriving while the provider has the first request.
			if err := daemon.RequestOpenStop(dir, state); err != nil {
				t.Error(err)
				return err
			}
		}
		return nil
	}}
	open := func(resume bool) (*memory.Store, error) {
		intent := daemon.OpenIntent{Quiet: true, ResumePaused: resume}
		op := newDirectOpening(t.Context(), dir, intent, false)
		if err := op.owner.WaitForOpen(t.Context(), intent); err != nil {
			return nil, err
		}
		cfg.OnOpenProgress = op.progress
		store, err := memory.Open(cfg)
		if err == nil {
			if err := op.owner.Ready(); err != nil {
				_ = store.Close()
				return nil, err
			}
		}
		return store, err
	}
	s, err = open(false)
	if s != nil {
		_ = s.Close()
	}
	if !errors.Is(err, daemon.ErrOpenPaused) || calls != 1 {
		t.Fatalf("stop: %v, calls %d", err, calls)
	}
	st, err := daemon.ReadOpenProgress(dir)
	if err != nil || st.Phase != "paused" || st.Done != 1 || st.Total != 3 || !strings.Contains(st.Description(), "2 facts left") {
		t.Fatalf("pause: %+v, %v", st, err)
	}
	s, err = open(true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if calls != 3 || s.PendingVectorCount() != 0 {
		t.Fatalf("resume: %d calls, %d pending", calls, s.PendingVectorCount())
	}
}
