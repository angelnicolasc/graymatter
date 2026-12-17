package embedding

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAutomaticUsesOnlyTheBoundFamily(t *testing.T) {
	var probes, requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			probes.Add(1)
		case "/embeddings":
			requests.Add(1)
			_, _ = fmt.Fprint(w, `{"data":[{"embedding":[1,0]}]}`)
		default:
			t.Error("unexpected request")
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	cfg := Config{
		OllamaURL: srv.URL, OpenAIAPIKey: "example", VoyageAPIKey: "example",
		OpenAIBaseURL: srv.URL, VoyageBaseURL: srv.URL,
	}
	ctx := context.Background()
	for _, tc := range []struct {
		family string
		dims   int
	}{
		{"openai", 1536},
		{"voyage", 1024},
	} {
		a := AutoDetect(cfg).(*Automatic)
		if a.Family() != "" || probes.Load() != 0 {
			t.Fatal("automatic selection ran before the store supplied its identity")
		}
		store := StoreIdentity{Family: tc.family, Dimensions: tc.dims, Bound: true}
		if err := a.Select(ctx, store, nil); err != nil {
			t.Fatal(err)
		}
		if Family(a) != tc.family || a.Origin() != "store" || a.Dimensions() != tc.dims || a.NeedsRetry() || a.TemporaryKeyword() || a.Unavailable() {
			t.Fatalf("did not retain %s", tc.family)
		}
		if v, err := a.Embed(ctx, "example"); err != nil || len(v) != 2 {
			t.Fatal("bound provider did not receive the request")
		}
		if err := a.Retry(ctx, nil); err != nil {
			t.Fatal(err)
		}
	}
	if probes.Load() != 0 || requests.Load() != 2 {
		t.Fatal("a bound cloud provider must never probe Ollama")
	}
}

func TestAutomaticRejectsUnrelatedProviders(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		family string
		dims   int
		bound  bool
		reason string
	}{
		{"", 384, true, "unknown_family"},
		{"", 0, true, "unknown_family"},
		{"custom", 768, true, "unknown_family"},
		{"openai", 1536, true, "not_configured"},
		{"openai", 0, false, "not_configured"},
		{"voyage", 768, true, "dimension_mismatch"},
		{"ollama", 1024, true, "dimension_mismatch"},
		{"ollama", 0, true, "dimension_mismatch"},
	} {
		cfg := Config{OllamaURL: "http://example.invalid", VoyageAPIKey: "example"}
		a := NewAutomaticWithProbe(cfg, func(context.Context, string) bool {
			t.Fatal("unexpected Ollama probe")
			return true
		})
		store := StoreIdentity{Family: tc.family, Dimensions: tc.dims, Bound: tc.bound, RegisteredModel: "recorded-model"}
		err := a.Select(ctx, store, func(string, string, int) error {
			t.Fatal("an unavailable provider changed the store")
			return nil
		})
		if err != nil || a.Family() != "" || a.Reason() != tc.reason || a.NeedsRetry() || a.Dimensions() != tc.dims {
			t.Fatalf("unexpected selection for %q with dimension %d", tc.family, tc.dims)
		}
		if !a.Unavailable() || a.TemporaryKeyword() || a.Name() != store.RegisteredModel {
			t.Fatal("lost the identity of the unavailable provider")
		}
		vector, err := a.Embed(ctx, "example")
		var unavailable *UnavailableError
		if vector != nil || !errors.Is(err, ErrUnavailable) || !errors.As(err, &unavailable) ||
			unavailable.Family != tc.family || unavailable.Reason != tc.reason {
			t.Fatal("missing typed unavailable-provider error")
		}
	}
}

func TestAutomaticFallbackIsSticky(t *testing.T) {
	ctx := context.Background()
	for _, family := range []string{"openai", "voyage"} {
		cfg := Config{
			OllamaURL: "http://example.invalid", VoyageAPIKey: "example",
			OpenAIBaseURL: "http://example.invalid", VoyageBaseURL: "http://example.invalid",
		}
		if family == "openai" {
			cfg.OpenAIAPIKey = "example"
		}
		probes := 0
		a := NewAutomaticWithProbe(cfg, func(context.Context, string) bool {
			probes++
			return probes > 1
		})
		var persisted bool
		if err := a.Select(ctx, StoreIdentity{Dimensions: 384}, func(chosen, origin string, dims int) error {
			persisted = chosen == family && origin == "fallback" && dims > 0 && a.Family() == ""
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := a.Retry(ctx, nil); err != nil {
			t.Fatal(err)
		}
		if !persisted || a.Family() != family || a.Origin() != "fallback" || a.NeedsRetry() || probes != 1 {
			t.Fatalf("automatic selection did not keep its %s fallback", family)
		}
	}
}

func TestAutomaticRetryPublishesAfterCommit(t *testing.T) {
	ctx := context.Background()
	cfg := Config{OllamaURL: "http://example.invalid", OpenAIAPIKey: "example", OpenAIBaseURL: "invalid"}
	reachable := false
	a := NewAutomaticWithProbe(cfg, func(context.Context, string) bool { return reachable })
	store := StoreIdentity{Family: "ollama", Dimensions: 768, Bound: true, RegisteredModel: "ollama:old-model"}
	if err := a.Select(ctx, store, nil); err != nil {
		t.Fatal(err)
	}
	if !a.NeedsRetry() || a.Reason() != "unreachable" || !a.Unavailable() || a.Name() != store.RegisteredModel {
		t.Fatal("store did not wait for its Ollama provider")
	}
	reachable = true
	aborted := errors.New("write transaction aborted")
	if err := a.Retry(ctx, func(string, string, int) error { return aborted }); !errors.Is(err, aborted) {
		t.Fatal("retry hid a failed commit")
	}
	if !a.NeedsRetry() || a.Family() != "" || a.Name() != store.RegisteredModel {
		t.Fatal("provider became visible after a failed commit")
	}
	err := a.Retry(ctx, func(family, origin string, dims int) error {
		if family != "ollama" || origin != "store" || dims != 768 {
			t.Error("unexpected store identity")
		}
		if _, err := a.Embed(ctx, "example"); !errors.Is(err, ErrUnavailable) || a.Family() != "" {
			t.Error("provider became visible before commit")
		}
		return nil
	})
	if err != nil || a.Family() != "ollama" || a.NeedsRetry() || a.Unavailable() || a.Name() != "ollama:nomic-embed-text" {
		t.Fatal("successful commit did not activate the provider")
	}
}

func TestAutomaticProbeIsCancelableAndNeverBlocksReaders(t *testing.T) {
	started := make(chan struct{})
	calls := 0
	a := NewAutomaticWithProbe(Config{OllamaURL: "http://example.invalid"}, func(ctx context.Context, _ string) bool {
		calls++
		if calls == 1 {
			return false
		}
		close(started)
		<-ctx.Done()
		return false
	})
	if err := a.Select(context.Background(), StoreIdentity{Dimensions: 1024}, nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.Retry(ctx, nil) }()
	<-started
	v, err := a.Embed(context.Background(), "example")
	if err != nil || v != nil || a.Name() != "keyword-only" || a.Dimensions() != 0 || a.Family() != "" ||
		!a.TemporaryKeyword() || a.Unavailable() {
		t.Fatal("new store must remain usable while the probe is in flight")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled probe returned %v", err)
	}
}

func TestAutomaticValidatesOnlyTheSelectedEndpoint(t *testing.T) {
	cfg := Config{
		OllamaURL: "http://example.invalid", OpenAIAPIKey: "example",
		OpenAIBaseURL: "https://private-user:private-password@private-host.invalid",
	}
	for _, reachable := range []bool{true, false} {
		a := NewAutomaticWithProbe(cfg, func(context.Context, string) bool { return reachable })
		err := a.Select(context.Background(), StoreIdentity{}, nil)
		if reachable {
			if err != nil || a.Family() != "ollama" {
				t.Fatal("an inactive endpoint blocked Ollama")
			}
		} else if err == nil || !strings.Contains(err.Error(), "openai") || strings.Contains(err.Error(), "private-") || a.Family() != "" {
			t.Fatal("invalid selected endpoint was accepted or disclosed")
		}
	}
}

func TestPreparedSelectionStaysPrivateUntilCommit(t *testing.T) {
	probes := 0
	a := NewAutomaticWithProbe(Config{OllamaURL: "http://example.invalid"}, func(context.Context, string) bool {
		probes++
		return true
	})
	ctx := context.Background()
	choice, err := a.Prepare(ctx, StoreIdentity{})
	if err != nil {
		t.Fatal(err)
	}
	if a.Family() != "" || a.NeedsRetry() || a.TemporaryKeyword() {
		t.Fatal("preparation published the choice")
	}
	rollback := errors.New("write failed")
	err = choice.Commit(func(family, origin string, dims int) error {
		if family != "ollama" || origin != "default" || dims != 768 || a.Family() != "" {
			t.Fatal("invalid pending selection")
		}
		return rollback
	})
	if !errors.Is(err, rollback) || a.Family() != "" {
		t.Fatal("failed write published a provider")
	}
	if err := choice.Commit(nil); err != nil || a.Family() != "ollama" || probes != 1 {
		t.Fatalf("commit did not reuse the prepared choice: %v", err)
	}
	if err := choice.Commit(nil); err == nil {
		t.Fatal("committed the same selection twice")
	}
	if _, err := a.Prepare(ctx, StoreIdentity{}); err == nil || probes != 1 {
		t.Fatal("reselected a committed provider")
	}
}
