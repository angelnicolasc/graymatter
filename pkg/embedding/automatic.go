package embedding

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
)

// ErrUnavailable means the store's embeddings cannot be used with the
// available providers.
var ErrUnavailable = errors.New("embedding provider unavailable")

// UnavailableError reports why automatic selection could not adopt a
// provider for a store that already has embeddings.
type UnavailableError struct {
	Family string
	Reason string
}

func (e *UnavailableError) Error() string {
	return fmt.Sprintf("%s (%s)", ErrUnavailable, e.Reason)
}

func (e *UnavailableError) Unwrap() error { return ErrUnavailable }

// Family identifies a built-in provider without inferring its identity
// from a display name or vector length.
func Family(p Provider) string {
	switch v := p.(type) {
	case *Automatic:
		return v.Family()
	case *OllamaProvider:
		return "ollama"
	case *OpenAIProvider:
		return "openai"
	case *VoyageProvider:
		return "voyage"
	case *KeywordProvider:
		return "keyword"
	default:
		return ""
	}
}

// Automatic selects at most one provider for a store. Selection and retry
// are serialized. Readers never wait for a network probe or a store write.
type Automatic struct {
	cfg   Config
	probe func(context.Context, string) bool
	mu    sync.Mutex
	state atomic.Pointer[selection]
}

// StoreIdentity describes the store before automatic provider selection.
// Bound is true for live vectors or an unfinished provider switch, even
// when the store has no usable family or dimension on record.
type StoreIdentity struct {
	Family          string
	Dimensions      int
	Bound           bool
	RegisteredModel string
}

type selection struct {
	active Provider
	store  StoreIdentity
	dims   int
	origin string
	reason string
	retry  bool
}

func (a *Automatic) current() selection {
	if s := a.state.Load(); s != nil {
		return *s
	}
	return selection{}
}

// Family reports the active family, or the empty string before adoption.
func (a *Automatic) Family() string { return Family(a.current().active) }

// Origin reports how the provider was selected.
func (a *Automatic) Origin() string { return a.current().origin }

// Reason reports why the store's provider is unavailable.
func (a *Automatic) Reason() string { return a.current().reason }

// Unavailable reports whether the store needs a provider that could not
// be adopted. A store with an unknown dimension can still have live vectors.
func (a *Automatic) Unavailable() bool { return a.current().reason != "" }

// TemporaryKeyword reports whether automatic selection fell back to keyword
// search for a store without an existing provider requirement.
func (a *Automatic) TemporaryKeyword() bool {
	s := a.state.Load()
	return s != nil && s.active == nil && s.reason == ""
}

// NeedsRetry reports whether a background Ollama probe could enable vectors.
func (a *Automatic) NeedsRetry() bool { return a.current().retry }

// Name returns the active provider's name or the recorded identity while
// the required provider is unavailable.
func (a *Automatic) Name() string {
	s := a.current()
	if s.active != nil {
		return s.active.Name()
	}
	if s.reason != "" {
		if s.store.RegisteredModel != "" {
			return s.store.RegisteredModel
		}
		if s.store.Family != "" {
			return s.store.Family
		}
		return "unknown"
	}
	return "keyword-only"
}

// Dimensions reports the startup dimension, independent of response length.
// An unavailable provider preserves the recorded dimension, including zero.
func (a *Automatic) Dimensions() int {
	s := a.current()
	if s.reason != "" {
		return s.store.Dimensions
	}
	return s.dims
}

// Embed never selects a provider or probes the network for availability.
func (a *Automatic) Embed(ctx context.Context, text string) ([]float32, error) {
	s := a.current()
	if s.active != nil {
		return s.active.Embed(ctx, text)
	}
	if s.reason != "" {
		return nil, &UnavailableError{Family: s.store.Family, Reason: s.reason}
	}
	return nil, nil
}

// PreparedSelection holds an unpublished choice for one store. Discard
// it if the store changed while the caller was acquiring the file lock.
type PreparedSelection struct {
	owner  *Automatic
	choice *selection
}

// Prepare validates only the provider selected for this identity. It
// neither publishes the choice nor requires an open database.
func (a *Automatic) Prepare(ctx context.Context, store StoreIdentity) (*PreparedSelection, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state.Load() != nil {
		return nil, errAlreadySelected
	}
	choice, err := a.choose(ctx, store)
	if err != nil {
		return nil, err
	}
	return &PreparedSelection{owner: a, choice: choice}, nil
}

var errAlreadySelected = errors.New("automatic provider selection already initialized")

// Commit publishes the prepared provider after its metadata is durable.
// It does not probe again. A failed commit leaves the provider unpublished.
func (p *PreparedSelection) Commit(persist func(family, origin string, dims int) error) error {
	a := p.owner
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state.Load() != nil {
		return errAlreadySelected
	}
	return a.publish(p.choice, persist)
}

// Select applies the store's routing information. A bound store without a
// known family cannot select a provider automatically. Pass nil for persist
// when opening read-only. A candidate becomes visible only after persistence
// succeeds.
func (a *Automatic) Select(ctx context.Context, store StoreIdentity, persist func(family, origin string, dims int) error) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state.Load() != nil {
		return errAlreadySelected
	}
	return a.selectProvider(ctx, store, persist)
}

// Retry probes only Ollama. The store schedules retries and owns the
// cancellation context.
func (a *Automatic) Retry(ctx context.Context, persist func(family, origin string, dims int) error) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.current()
	if !s.retry {
		return nil
	}
	return a.selectProvider(ctx, s.store, persist)
}

func (a *Automatic) selectProvider(ctx context.Context, store StoreIdentity, persist func(string, string, int) error) error {
	choice, err := a.choose(ctx, store)
	if err != nil {
		return err
	}
	return a.publish(choice, persist)
}

func (a *Automatic) choose(ctx context.Context, store StoreIdentity) (*selection, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	family, dims, bound := store.Family, store.Dimensions, store.Bound
	s := &selection{store: store, origin: "store"}
	unavailable := func(reason string, retry bool) (*selection, error) {
		s.reason, s.retry = reason, retry
		return s, nil
	}
	if bound && family == "" {
		return unavailable("unknown_family", false)
	}
	var candidate Provider
	switch family {
	case "", "ollama":
		ollama := NewOllama(a.cfg)
		ollama.automatic = true
		if bound && ollama.Dimensions() != dims {
			return unavailable("dimension_mismatch", false)
		}
		reachable := a.cfg.OllamaURL != "" && a.probe(ctx, a.cfg.OllamaURL)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		switch {
		case reachable:
			candidate = ollama
			if family == "" {
				s.origin = "default"
			}
		case family == "ollama":
			return unavailable("unreachable", a.cfg.OllamaURL != "")
		case a.cfg.OpenAIAPIKey != "":
			candidate, s.origin = NewOpenAI(a.cfg), "fallback"
		case a.cfg.VoyageAPIKey != "":
			candidate, s.origin = NewVoyage(a.cfg), "fallback"
		default:
			s.origin = "default"
			return unavailable("", a.cfg.OllamaURL != "")
		}
	case "openai":
		if a.cfg.OpenAIAPIKey == "" {
			return unavailable("not_configured", false)
		}
		candidate = NewOpenAI(a.cfg)
	case "voyage":
		if a.cfg.VoyageAPIKey == "" {
			return unavailable("not_configured", false)
		}
		candidate = NewVoyage(a.cfg)
	default:
		return unavailable("unknown_family", false)
	}
	if bound && candidate.Dimensions() != dims {
		return unavailable("dimension_mismatch", false)
	}
	if p, ok := candidate.(interface{ InitializationError() error }); ok {
		if err := p.InitializationError(); err != nil {
			return nil, err
		}
	}
	s.active, s.dims = candidate, candidate.Dimensions()
	return s, nil
}

func (a *Automatic) publish(s *selection, persist func(string, string, int) error) error {
	if s.active != nil && persist != nil {
		if err := persist(Family(s.active), s.origin, s.dims); err != nil {
			return err
		}
	}
	a.state.Store(s)
	return nil
}
