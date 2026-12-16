// Package embedding provides pluggable vector embedding backends for GrayMatter.
//
// Automatic selection follows the store's provider family. A store with no
// live embeddings tries Ollama, OpenAI, Voyage, then keyword-only search.
package embedding

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/angelnicolasc/graymatter/internal/providerhttp"
	"github.com/angelnicolasc/graymatter/internal/providerurl"
)

// maxErrorBodyBytes caps how much of a non-200 response body goes into an
// error message.
//
// The three HTTP providers used to io.ReadAll an error body whole. The Ollama
// URL is user-configurable and the others sit behind whatever proxy the
// network imposes, so a hostile or broken endpoint could answer 500 with an
// endless chunked body and exhaust the memory of whatever is embedding. Eight
// kibibytes is more than any real error message needs.
const maxErrorBodyBytes = 8 << 10

// cacheSize bounds the per-provider embedding cache (see OpenAIProvider and
// VoyageProvider): identical texts are embedded once per process.
const cacheSize = 128

// errorBody reads a bounded prefix of an error response for use in a message.
func errorBody(r io.Reader) string {
	data, err := io.ReadAll(io.LimitReader(r, maxErrorBodyBytes))
	if err != nil && len(data) == 0 {
		return fmt.Sprintf("<unreadable: %v>", err)
	}
	return string(data)
}

// Mode mirrors graymatter.EmbeddingMode to avoid circular imports.
type Mode int

const (
	ModeAuto Mode = iota
	ModeOllama
	ModeAnthropic // Deprecated: alias for ModeVoyage; kept for numeric stability.
	ModeKeyword
	ModeOpenAI
	ModeVoyage
)

// Provider generates float32 vector embeddings from text.
// A nil vector without an error signals keyword-only mode.
type Provider interface {
	// Embed returns a vector for text or an error if the provider is unavailable.
	Embed(ctx context.Context, text string) ([]float32, error)
	// Dimensions returns the embedding dimension, or zero when unknown or unused.
	Dimensions() int
	// Name is a human-readable identifier used in logs and stats.
	Name() string
}

// Config carries provider configuration from graymatter.Config.
type Config struct {
	Mode            Mode
	OllamaURL       string
	OllamaModel     string
	AnthropicAPIKey string // Deprecated: unused by every mode; kept for struct compatibility.
	VoyageAPIKey    string
	OpenAIAPIKey    string
	OpenAIModel     string // defaults to text-embedding-3-small
	OpenAIBaseURL   string // empty uses OPENAI_BASE_URL or https://api.openai.com/v1
	VoyageBaseURL   string // empty uses VOYAGE_BASE_URL or https://api.voyageai.com/v1
}

type httpDoer interface {
	Do(*http.Request) (*http.Response, error)
}

func newEmbeddingHTTPClient(provider, baseURL string) (string, httpDoer, error) {
	base, err := providerurl.Parse(provider, baseURL)
	if err != nil {
		return "", nil, err
	}
	client := providerhttp.New(provider, base, &http.Client{Timeout: 30 * time.Second})
	return providerurl.Endpoint(base, "embeddings"), client, nil
}

// AutoDetect builds an explicit provider or returns an Automatic that waits
// for the store's identity before selecting any provider.
func AutoDetect(cfg Config) Provider {
	switch cfg.Mode {
	case ModeOllama:
		return NewOllama(cfg)
	case ModeAnthropic:
		// Legacy explicit mode: resolves to the same Voyage-backed slot.
		// An Anthropic key cannot reach the embeddings chain (the endpoint it
		// used to target does not exist), so without a Voyage key this is
		// keyword-only — no doomed network calls per Put.
		return voyageOrKeyword(cfg)
	case ModeVoyage:
		return voyageOrKeyword(cfg)
	case ModeOpenAI:
		if cfg.OpenAIAPIKey != "" {
			return NewOpenAI(cfg)
		}
		return NewKeyword()
	case ModeKeyword:
		return NewKeyword()
	default: // ModeAuto
		return NewAutomatic(cfg)
	}
}

// NewAutomatic defers provider selection until the store supplies its identity.
func NewAutomatic(cfg Config) *Automatic {
	return NewAutomaticWithProbe(cfg, nil)
}

// NewAutomaticWithProbe substitutes a caller-supplied Ollama availability
// check. A nil probe uses the standard HTTP check.
func NewAutomaticWithProbe(cfg Config, probe func(context.Context, string) bool) *Automatic {
	cfg.OpenAIBaseURL = providerurl.Select(cfg.OpenAIBaseURL, providerurl.OpenAIEnv, providerurl.OpenAIDefault)
	cfg.VoyageBaseURL = providerurl.Select(cfg.VoyageBaseURL, providerurl.VoyageEnv, providerurl.VoyageDefault)
	if probe == nil {
		probe = ollamaReachable
	}
	return &Automatic{cfg: cfg, probe: probe}
}

// voyageOrKeyword returns a Voyage provider when a Voyage API key is set,
// and the keyword fallback otherwise. The embeddings slot never dials with
// a credential that cannot succeed: a guaranteed-401 call on every Put is
// worse than no vector channel at all, because the failure is silent.
func voyageOrKeyword(cfg Config) Provider {
	if cfg.VoyageAPIKey != "" {
		return NewVoyage(cfg)
	}
	return NewKeyword()
}

// ollamaReachable does a fast GET probe to check if Ollama is up.
// Only a 200 counts as reachable: a captive portal or proxy answers 404/302
// for unknown paths, and treating that as "Ollama is here" sends every
// embedding into guaranteed-failing calls whose failures Put then swallows.
func ollamaReachable(ctx context.Context, baseURL string) bool {
	if baseURL == "" {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/tags", nil)
	if err != nil {
		return false
	}
	c := &http.Client{Timeout: 500 * time.Millisecond}
	resp, err := c.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}
