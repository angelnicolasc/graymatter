package embedding

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestOllamaCheckAndRecentFailure(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/api/embeddings" {
			t.Error("an availability check must embed text")
		}
		var req ollamaEmbedRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Model != "example-model" ||
			(calls.Load() == 1 && req.Prompt != "Check embedding availability.") {
			t.Error("unexpected check payload")
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprint(w, "private response")
	}))
	defer server.Close()
	o := AutoDetect(Config{Mode: ModeOllama, OllamaURL: server.URL, OllamaModel: "example-model"}).(*OllamaProvider)
	now := time.Unix(100, 0)
	o.now = func() time.Time { return now }
	var waits []time.Duration
	o.after = func(d time.Duration) <-chan time.Time {
		waits = append(waits, d)
		ch := make(chan time.Time)
		close(ch)
		return ch
	}
	ctx := context.Background()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := Check(canceled, o); !errors.Is(err, context.Canceled) || calls.Load() != 0 || o.attempts() != 3 {
		t.Fatal("a canceled check contacted the provider or changed its retry policy")
	}
	err := Check(ctx, o)
	var failure interface{ OpenFailureReason() string }
	if !errors.As(err, &failure) || failure.OpenFailureReason() != "provider_check" ||
		!strings.Contains(err.Error(), "ollama pull example-model") || strings.Contains(err.Error(), "private response") {
		t.Fatal("expected a safe missing-model diagnostic")
	}
	if calls.Load() != 1 || CallTimeout(o) != 30*time.Second {
		t.Fatal("the check must make one attempt and limit the next call")
	}
	now = now.Add(30*time.Second - time.Nanosecond)
	if _, err := o.Embed(ctx, "example"); err == nil || calls.Load() != 2 {
		t.Fatal("a recent failure must limit the next request to one attempt")
	}
	planned, timeout := PlanCall(ctx, o)
	if timeout != 30*time.Second {
		t.Fatal("unexpected call budget during failure window")
	}
	now = now.Add(30 * time.Second)
	if o.attempts() != 3 || CallTimeout(o) != 91500*time.Millisecond {
		t.Fatal("normal retry policy did not resume at the end of the failure window")
	}
	if _, err := o.Embed(planned, "example"); err == nil || calls.Load() != 3 {
		t.Fatal("an already planned call exceeded its single-attempt budget")
	}
	if len(waits) != 0 {
		t.Fatal("a single attempt entered backoff")
	}
	now = now.Add(30 * time.Second)
	if _, err := o.Embed(ctx, "example"); err == nil || calls.Load() != 6 ||
		!slices.Equal(waits, []time.Duration{500 * time.Millisecond, time.Second}) {
		t.Fatal("normal retry delays and attempts did not resume at the boundary")
	}
}

func TestPrivateOllamaCheckProtectsProviderDiagnostics(t *testing.T) {
	const endpoint = "https://private-user:private-pass@private-host.invalid?key=private-query#private-fragment"
	ctx := context.Background()
	for _, status := range []int{0, http.StatusNotFound, http.StatusInternalServerError, http.StatusOK} {
		o := AutoDetect(Config{Mode: ModeOllama, OllamaURL: endpoint, OllamaModel: "sample:latest"}).(*OllamaProvider)
		o.httpClient.Transport = echoEndpointTransport{status}
		o.now = func() time.Time { return time.Unix(100, 0) }
		err := Check(ctx, o)
		var failure *checkError
		if !errors.As(err, &failure) || failure.OpenFailureReason() != "provider_check" ||
			!strings.Contains(err.Error(), "ollama") || strings.Contains(err.Error(), "private-") ||
			strings.Contains(err.Error(), "ollama pull sample:latest") != (status == http.StatusNotFound) {
			t.Fatal("unsafe or incomplete provider check diagnostic")
		}
		_, err = o.Embed(ctx, "sample")
		if err == nil || strings.Contains(err.Error(), "private-") {
			t.Fatal("private endpoint material escaped in an embedding error")
		}
		if status == http.StatusNotFound || status == http.StatusInternalServerError {
			var response *ollamaStatusError
			if !errors.As(err, &response) || response.status != status || response.body != "" {
				t.Fatal("lost the status or retained a private response body")
			}
		}
	}
}

func TestAutomaticMissingOllamaModelKeepsSelection(t *testing.T) {
	var probes, calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			probes.Add(1)
		case "/api/embeddings":
			calls.Add(1)
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Error("unexpected fallback request")
		}
	}))
	defer server.Close()
	ctx := context.Background()
	a := NewAutomatic(Config{OllamaURL: server.URL, OpenAIAPIKey: "example", OpenAIBaseURL: server.URL})
	if err := a.Select(ctx, StoreIdentity{}, nil); err != nil {
		t.Fatal(err)
	}
	o, ok := a.current().active.(*OllamaProvider)
	if !ok || probes.Load() != 1 || calls.Load() != 0 {
		t.Fatal("selection must use a single availability probe")
	}
	ready := make(chan time.Time)
	close(ready)
	o.after = func(time.Duration) <-chan time.Time { return ready }
	for i := 1; i <= 2; i++ {
		if _, err := a.Embed(ctx, "sample"); err == nil {
			t.Fatal("a missing model produced a successful embedding")
		}
		if err := a.Retry(ctx, nil); err != nil || a.Family() != "ollama" || a.Unavailable() || a.NeedsRetry() ||
			probes.Load() != 1 || calls.Load() != int32(i*3) || CallTimeout(a) != 91500*time.Millisecond {
			t.Fatal("a model error changed the selection or automatic retry behavior")
		}
	}
}

func TestCloudCheckBypassesCacheAndRejectsFailedResponses(t *testing.T) {
	for _, family := range []string{"openai", "voyage"} {
		t.Run(family, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct{ Input []string }
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Input) != 1 || req.Input[0] != "Check embedding availability." {
					t.Error("expected the fixed availability probe")
				}
				switch calls.Add(1) {
				case 1:
					_, _ = fmt.Fprint(w, `{"data":[{"embedding":[1]}]}`)
				case 2:
					_, _ = fmt.Fprint(w, `{"data":[{"embedding":[]}]}`)
				default:
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = fmt.Fprint(w, "private response")
				}
			}))
			defer server.Close()
			var p Provider
			if family == "openai" {
				p = NewOpenAI(Config{OpenAIBaseURL: server.URL, OpenAIAPIKey: "example"})
			} else {
				p = NewVoyage(Config{VoyageBaseURL: server.URL, VoyageAPIKey: "example"})
			}
			if err := Check(context.Background(), p); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				err := Check(context.Background(), p)
				if err == nil || !strings.Contains(err.Error(), family) || strings.Contains(err.Error(), "private response") {
					t.Fatal("check accepted a cached or failed response or exposed the response body")
				}
			}
			if calls.Load() != 3 || CallTimeout(p) != 30*time.Second {
				t.Fatal("each check must make one request")
			}
		})
	}
}

func TestOllamaDimensionsAreSafeDuringConcurrentEmbedding(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			return
		}
		_ = json.NewEncoder(w).Encode(ollamaEmbedResponse{Embedding: make([]float32, 1024)})
	}))
	defer server.Close()
	cfg := Config{OllamaURL: server.URL, OllamaModel: "example-model"}
	ctx := context.Background()
	o := NewOllama(cfg)
	startup := o.Dimensions()
	if err := Check(ctx, o); err != nil || startup != 768 || o.Dimensions() != 1024 {
		t.Fatal("expected separate startup and observed dimensions")
	}
	a := AutoDetect(cfg).(*Automatic)
	if err := a.Select(ctx, StoreIdentity{Family: "ollama", Dimensions: startup, Bound: true}, nil); err != nil {
		t.Fatal(err)
	}
	active := a.current().active.(*OllamaProvider)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, err := a.Embed(ctx, "example")
			if err != nil || len(v) != 1024 || active.Dimensions() != 1024 || a.Dimensions() != startup {
				t.Error("a response length changed the automatic provider's startup dimension")
			}
		}()
	}
	wg.Wait()
}

func TestOllamaCheckRejectsEmptyVector(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = fmt.Fprint(w, `{"embedding":[]}`)
	}))
	defer server.Close()
	p := NewOllama(Config{OllamaURL: server.URL})
	if err := Check(context.Background(), p); err == nil || calls.Load() != 1 || p.attempts() != 1 {
		t.Fatal("an empty vector must fail the check and limit further attempts")
	}
}

type deadlineTransport struct{ calls atomic.Int32 }

func (d *deadlineTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	d.calls.Add(1)
	_ = r.Body.Close()
	return nil, context.DeadlineExceeded
}

func TestExplicitCheckStopsOnTransportTimeout(t *testing.T) {
	provider := NewOllama(Config{OllamaURL: "http://private-host.invalid"})
	transport := new(deadlineTransport)
	provider.httpClient.Transport = transport
	provider.now = func() time.Time { return time.Unix(10, 0) }
	provider.after = func(time.Duration) <-chan time.Time { t.Fatal("unexpected retry"); return nil }
	err := Check(context.Background(), provider)
	var failure *checkError
	if !errors.As(err, &failure) || failure.OpenFailureReason() != "provider_check" || strings.Contains(err.Error(), "private-host") || transport.calls.Load() != 1 || provider.attempts() != 1 {
		t.Fatal("a timed-out check must stop after one attempt and record the recent failure")
	}
}
