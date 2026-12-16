package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	graymatter "github.com/angelnicolasc/graymatter"
	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/daemon"
	"github.com/angelnicolasc/graymatter/pkg/memory"
	"github.com/spf13/cobra"
)

const pausedProviderFact = "The order ledger uses UTC."

// Cancel through the owner's stop file after adoption, before the first
// pending fact reaches the new provider. Count only that fact, so a query
// or the preflight request cannot masquerade as a resumed conversion.
func pauseProviderConversion(t *testing.T, destination string) (string, daemon.OpenState, *atomic.Int32) {
	t.Helper()
	previous := "openai"
	if destination == "openai" {
		previous = "ollama"
	}
	dir := providerEventEnv(t, previous)
	var conversions atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			t.Error("a known cloud provider or an explicit choice must not probe Ollama")
			return
		}
		var req struct {
			Input  []string
			Prompt string
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/embeddings":
			if destination == "openai" && len(req.Input) == 1 && req.Input[0] == pausedProviderFact {
				conversions.Add(1)
			}
			_, _ = io.WriteString(w, `{"data":[{"embedding":[0,1]}]}`)
		case "/api/embeddings":
			if destination == "ollama" && req.Prompt == pausedProviderFact {
				conversions.Add(1)
			}
			_, _ = io.WriteString(w, `{"embedding":[1,0]}`)
		default:
			t.Errorf("unexpected provider path %q", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("OPENAI_API_KEY", "synthetic")
	t.Setenv("GRAYMATTER_OPENAI_MODEL", "text-embedding-3-small")
	t.Setenv("OPENAI_BASE_URL", srv.URL)
	t.Setenv("GRAYMATTER_OLLAMA_URL", srv.URL)

	store, err := openDirectStore()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Remember(t.Context(), "sample", pausedProviderFact); err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	t.Setenv("GRAYMATTER_EMBEDDING", destination)
	cfg := graymatter.DefaultConfig()
	cfg.DataDir = dir
	intent := daemon.OpenIntent{Quiet: true}
	opening := newDirectOpening(t.Context(), dir, intent, false)
	if err := opening.owner.WaitForOpen(t.Context(), intent); err != nil {
		t.Fatal(err)
	}
	requested := false
	cfg.OnOpenProgress = func(p memory.OpenProgress) error {
		if err := opening.progress(p); err != nil {
			return err
		}
		if !requested && p.Phase == "reembedding" && p.Adopted && !p.Scanning && p.Total == 1 && p.Done == 0 {
			state, err := daemon.ReadOpenProgress(dir)
			if err != nil {
				return err
			}
			requested = true
			return daemon.RequestOpenStop(dir, state)
		}
		return nil
	}
	mem, err := graymatter.NewWithConfig(cfg)
	if mem != nil {
		_ = mem.Close()
	}
	if !requested || !errors.Is(err, daemon.ErrOpenPaused) || conversions.Load() != 0 {
		t.Fatalf("stop requested=%t conversions=%d err=%v", requested, conversions.Load(), err)
	}
	state, err := daemon.ReadOpenProgress(dir)
	if err != nil || state.Phase != "paused" || state.Previous != previous || !state.Adopted || state.Total != 1 || state.Done != 0 {
		t.Fatalf("expected one pending conversion: %+v, err=%v", state, err)
	}
	return dir, state, &conversions
}

func runProviderCommand(t *testing.T, cmd *cobra.Command, args ...string) error {
	t.Helper()
	cmd.SetContext(t.Context())
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	if err := cmd.ValidateArgs(args); err != nil {
		t.Fatal(err)
	}
	var err error
	captureStdout(t, func() { err = cmd.RunE(cmd, args) })
	return err
}

func TestCommandsResumePausedProvider(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memories.json")
	if err := os.WriteFile(path, []byte(`[{"id":"source-id","agent_id":"origin","text":"The catalog is searchable."}]`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		command func() *cobra.Command
		args    []string
	}{
		{"remember", rememberCmd, []string{"sample", "The warehouse has a loading dock."}},
		{"recall", recallCmd, []string{"sample", "order"}},
		{"import", importCmd, []string{"sample", path}},
		{"consolidate", consolidateCmd, []string{"sample"}},
		{"consolidate-json", consolidateCmd, []string{"sample"}},
		{"pin", pinCmd, []string{"sample", pausedProviderFact}},
		{"unpin", unpinCmd, []string{"sample", pausedProviderFact}},
		{"revise", reviseCmd, []string{"sample", pausedProviderFact, "The order ledger uses local time."}},
		{"forget", forgetCmd, []string{"sample", pausedProviderFact}},
		{"checkpoint-save", checkpointSaveCmd, []string{"sample"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, _, conversions := pauseProviderConversion(t, "ollama")
			oldJSON, oldQuiet := jsonOut, quiet
			t.Cleanup(func() { jsonOut, quiet = oldJSON, oldQuiet })
			jsonOut, quiet = tc.name == "consolidate-json", true
			if err := runProviderCommand(t, tc.command(), tc.args...); err != nil {
				t.Fatal(err)
			}
			if n := conversions.Load(); n != 1 {
				t.Fatalf("converted the pending fact %d times", n)
			}
			if state, err := daemon.ReadOpenProgress(dir); !errors.Is(err, os.ErrNotExist) && (err != nil || state.Phase != "ready") {
				t.Fatalf("opening did not finish: %+v, err=%v", state, err)
			}
		})
	}
}

func TestRecallResumesRecordedDestination(t *testing.T) {
	for _, mode := range []string{"unset", "auto", "missing-key"} {
		t.Run(mode, func(t *testing.T) {
			dir, pause, conversions := pauseProviderConversion(t, "openai")
			if mode == "auto" {
				t.Setenv("GRAYMATTER_EMBEDDING", "auto")
			} else if err := os.Unsetenv("GRAYMATTER_EMBEDDING"); err != nil {
				t.Fatal(err)
			}
			if mode == "missing-key" {
				t.Setenv("OPENAI_API_KEY", "")
			}
			err := runProviderCommand(t, recallCmd(), "sample", "order")
			state, readErr := daemon.ReadOpenProgress(dir)
			if mode == "missing-key" {
				var deferred *daemon.OpenDeferredError
				pause.Reason = "provider_unavailable"
				if !errors.As(err, &deferred) || readErr != nil || state != pause || conversions.Load() != 0 {
					t.Fatalf("expected original queue to stay paused: %+v open=%v read=%v", state, err, readErr)
				}
				return
			}
			if err != nil || conversions.Load() != 1 || !errors.Is(readErr, os.ErrNotExist) && (readErr != nil || state.Phase != "ready") {
				t.Fatalf("conversion failed: %+v conversions=%d open=%v read=%v", state, conversions.Load(), err, readErr)
			}
		})
	}
}

func TestPassiveCommandsKeepProviderPause(t *testing.T) {
	dir, pause, conversions := pauseProviderConversion(t, "ollama")
	oldJSON := jsonOut
	t.Cleanup(func() { jsonOut = oldJSON })
	jsonOut = false
	check := func(t *testing.T) {
		t.Helper()
		got, err := daemon.ReadOpenProgress(dir)
		if err != nil || got != pause || conversions.Load() != 0 {
			t.Fatalf("pause changed: %+v conversions=%d err=%v", got, conversions.Load(), err)
		}
	}
	for _, tc := range []struct {
		name string
		cmd  *cobra.Command
		args []string
	}{
		{"export", exportCmd(), nil},
		{"server", serverCmd(), nil},
		{"checkpoint-list", checkpointListCmd(), []string{"sample"}},
		{"checkpoint-resume", checkpointResumeCmd(), []string{"sample"}},
		{"sessions-list", sessionsListCmd(), nil},
		{"alias-list", aliasListCmd(), []string{"sample"}},
		{"hook-child", consolidateCmd(), []string{"sample"}},
		{"keyword", recallCmd(), []string{"sample", "order"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			switch tc.name {
			case "hook-child":
				t.Setenv("GRAYMATTER_HOOK_CHILD", "1")
			case "keyword":
				t.Setenv("GRAYMATTER_EMBEDDING", "keyword")
			case "server":
				// Even a regression in pause handling cannot start a listener.
				if err := tc.cmd.ParseFlags([]string{"--addr=127.0.0.1:65536", "--token=synthetic"}); err != nil {
					t.Fatal(err)
				}
			}
			err := runProviderCommand(t, tc.cmd, tc.args...)
			var deferred *daemon.OpenDeferredError
			if !errors.As(err, &deferred) || deferred.State != pause {
				t.Fatalf("expected current pause, got %v", err)
			}
			check(t)
		})
	}
	for _, tc := range []struct {
		name string
		run  func(*cobra.Command) error
	}{{"status", runStatus}, {"diagnostic", runDoctorEmbeddings}} {
		t.Run(tc.name, func(t *testing.T) {
			jsonOut = true
			defer func() { jsonOut = false }()
			var out bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetContext(t.Context())
			cmd.SetOut(&out)
			var report struct{ Opening daemon.OpenState }
			if err := tc.run(cmd); err != nil || json.Unmarshal(out.Bytes(), &report) != nil || report.Opening != pause {
				t.Fatalf("report=%s err=%v", out.String(), err)
			}
			check(t)
		})
	}
	t.Run("read-only", func(t *testing.T) {
		store, err := openTUIStore(true)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		check(t)
	})
}

func TestInitialProviderChangeAndRedial(t *testing.T) {
	for _, mode := range []string{"initial", "redial", "hook", "checkpoint"} {
		t.Run(mode, func(t *testing.T) {
			dir, pause, conversions := pauseProviderConversion(t, "ollama")
			t.Setenv("GRAYMATTER_EMBEDDING", "openai")
			var store cliStore
			var err error
			switch mode {
			case "hook", "checkpoint":
				store, err = openHookStore(t.Context(), dir, mode == "checkpoint")
			default:
				store, err = openMCPStoreContext(t.Context(), dir, mode == "initial")
			}
			if store != nil {
				_ = store.Close()
			}
			state, readErr := daemon.ReadOpenProgress(dir)
			if conversions.Load() != 0 {
				t.Fatal("resumed the old destination")
			}
			if mode == "initial" {
				if err != nil || store == nil || !errors.Is(readErr, os.ErrNotExist) && (readErr != nil || state.Phase != "ready") {
					t.Fatalf("initial provider change failed: %+v open=%v read=%v", state, err, readErr)
				}
				return
			}
			// A direct hook can request the change, but cannot own a long
			// conversion. A redial cannot request the change at all.
			phase := "reembedding"
			if mode == "redial" {
				phase = "paused"
			}
			var deferred *daemon.OpenDeferredError
			if !errors.As(err, &deferred) || deferred.State.Phase != phase || readErr != nil || state != pause {
				t.Fatalf("expected %s with pause intact: %+v open=%v read=%v", phase, state, err, readErr)
			}
		})
	}
}
