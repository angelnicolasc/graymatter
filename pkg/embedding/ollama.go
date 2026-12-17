package embedding

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// OllamaProvider calls the local Ollama HTTP API to generate embeddings.
// Default model: nomic-embed-text (768 dimensions).
type OllamaProvider struct {
	baseURL     string
	model       string
	httpClient  *http.Client
	dims        atomic.Int64
	automatic   bool
	now         func() time.Time
	after       func(time.Duration) <-chan time.Time
	lastFailure atomic.Pointer[time.Time]
}

// NewOllama creates an Ollama-backed embedding provider.
func NewOllama(cfg Config) *OllamaProvider {
	url := cfg.OllamaURL
	if url == "" {
		url = "http://localhost:11434"
	}
	model := cfg.OllamaModel
	if model == "" {
		model = "nomic-embed-text"
	}
	o := &OllamaProvider{
		baseURL: url,
		model:   model,
		now:     time.Now,
		after:   time.After,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
	o.dims.Store(int64(o.DeclaredDimensions()))
	return o
}

type ollamaEmbedRequest struct {
	Model  string `json:"model"`
	Prompt string `json:"prompt"`
}

type ollamaEmbedResponse struct {
	Embedding []float32 `json:"embedding"`
}

func (o *OllamaProvider) attempts() int {
	if !o.automatic {
		if failed := o.lastFailure.Load(); failed != nil && o.now().Before(failed.Add(30*time.Second)) {
			return 1
		}
	}
	return 3
}

func (o *OllamaProvider) Embed(ctx context.Context, text string) ([]float32, error) {
	if ctx.Value(singleAttemptKey{}) == o {
		return o.embed(ctx, text, 1)
	}
	return o.embed(ctx, text, o.attempts())
}

type ollamaStatusError struct {
	status int
	body   string
}

func (e *ollamaStatusError) Error() string {
	if e.body == "" {
		return fmt.Sprintf("status %d", e.status)
	}
	return fmt.Sprintf("status %d: %s", e.status, e.body)
}

func (o *OllamaProvider) embed(ctx context.Context, text string, attempts int) (vector []float32, err error) {
	defer func() {
		if err != nil && !o.automatic && ctx.Err() == nil {
			failed := o.now()
			o.lastFailure.Store(&failed)
		}
	}()
	body, err := json.Marshal(ollamaEmbedRequest{Model: o.model, Prompt: text})
	if err != nil {
		return nil, err
	}

	// Retry up to 3 attempts with exponential backoff.
	// Each attempt rebuilds the request because the body reader is consumed.
	backoff := 500 * time.Millisecond
	// Transport errors and response bodies can echo endpoint credentials
	// into the store's embedding diagnostics.
	private := strings.ContainsAny(o.baseURL, "@?#")
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-o.after(backoff):
				backoff *= 2
			}
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			o.baseURL+"/api/embeddings", bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("ollama embed: invalid request URL")
		}
		if req.URL.Host == "" || (req.URL.Scheme != "http" && req.URL.Scheme != "https") {
			private = true
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := o.httpClient.Do(req)
		if err != nil {
			lastErr = err
			if private {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				lastErr = fmt.Errorf("request failed")
			}
			continue
		}

		if resp.StatusCode != http.StatusOK {
			// A private endpoint can echo its credentials in the response.
			// Keep the status for the missing-model hint even in that case.
			status := &ollamaStatusError{status: resp.StatusCode}
			if !private {
				status.body = errorBody(resp.Body)
			}
			resp.Body.Close()
			lastErr = status
			continue
		}

		var result ollamaEmbedResponse
		decErr := json.NewDecoder(resp.Body).Decode(&result)
		resp.Body.Close()
		if decErr != nil {
			if private {
				lastErr = fmt.Errorf("invalid response")
			} else {
				lastErr = fmt.Errorf("ollama embed decode: %w", decErr)
			}
			continue
		}

		if len(result.Embedding) == 0 {
			return nil, fmt.Errorf("ollama embed: empty vector")
		}
		o.dims.Store(int64(len(result.Embedding)))
		return result.Embedding, nil
	}

	return nil, fmt.Errorf("ollama embed: %w", lastErr)
}

// DeclaredDimensions is the stable value used for provider selection.
// Dimensions can change after a successful request.
func (o *OllamaProvider) DeclaredDimensions() int { return 768 }

func (o *OllamaProvider) Dimensions() int { return int(o.dims.Load()) }
func (o *OllamaProvider) Name() string    { return "ollama:" + o.model }
