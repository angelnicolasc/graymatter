package main

import (
	"context"
	"errors"
	"io"
	"os"

	graymatter "github.com/angelnicolasc/graymatter"
	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/daemon"
	"github.com/angelnicolasc/graymatter/pkg/embedding"
	"github.com/angelnicolasc/graymatter/pkg/memory"
)

// Only the first open for a user-requested memory command can resume work
// on the paused destination. An inherited environment is not such a request.
func initialIntent(resume bool) daemon.OpenIntent {
	if !resume || os.Getenv("GRAYMATTER_HOOK_CHILD") == "1" {
		return daemon.OpenIntent{}
	}
	cfg := graymatter.DefaultConfig()
	return daemon.OpenIntent{ResumePaused: cfg.EmbeddingMode != graymatter.EmbeddingKeyword}
}

// The initial MCP and hook opens can request a different provider. Neither
// a repeated choice nor a change of model within a family resumes a pause.
func providerChangeIntent() daemon.OpenIntent {
	cfg := graymatter.DefaultConfig()
	if os.Getenv("GRAYMATTER_HOOK_CHILD") == "1" || !cfg.EmbeddingSelected() || cfg.ValidateEmbedding() != nil {
		return daemon.OpenIntent{}
	}
	return daemon.OpenIntent{ExplicitFamily: explicitEmbeddingFamily(cfg)}
}

func explicitEmbeddingFamily(cfg graymatter.Config) string {
	switch cfg.EmbeddingMode {
	case graymatter.EmbeddingOllama:
		return "ollama:" + cfg.OllamaModel
	case graymatter.EmbeddingOpenAI:
		if cfg.OpenAIAPIKey != "" {
			return "openai:" + cfg.OpenAIModel
		}
	case graymatter.EmbeddingVoyage, graymatter.EmbeddingAnthropic:
		if cfg.VoyageAPIKey != "" {
			return (&embedding.VoyageProvider{}).Name()
		}
	}
	return ""
}

// openCommandStore is reserved for commands that explicitly request work on
// the store. Preserve a pause that first appears during this invocation.
func openCommandStore() (cliStore, error) {
	if state, err := daemon.ReadOpenProgress(dataDir); err == nil && state.Phase == "paused" {
		return openWithIntent(context.Background(), dataDir, initialIntent(true), false)
	}
	return openStore()
}

func openMCPStoreContext(ctx context.Context, dir string, initial bool) (cliStore, error) {
	var intent daemon.OpenIntent
	if initial {
		intent = providerChangeIntent()
	}
	intent.Quiet = true
	return openWithIntent(ctx, dir, intent, false)
}

func openHookStore(ctx context.Context, dir string, wait bool) (cliStore, error) {
	intent := providerChangeIntent()
	intent.DeferLong = !wait
	intent.Quiet = true
	return openWithIntent(ctx, dir, intent, true)
}

func openWithIntent(ctx context.Context, dir string, intent daemon.OpenIntent, hook bool) (cliStore, error) {
	if noDaemon || os.Getenv("GRAYMATTER_NO_DAEMON") == "1" {
		ds, err := openDirectWithIntent(ctx, dir, intent, hook)
		if err != nil {
			return nil, err
		}
		return ds, nil
	}
	intent.StartedBy = daemonProject(ctx)
	notices := new(commandNotices)
	connect := func(ctx context.Context, policy daemon.OpenIntent) (cliStore, error) {
		client, err := daemon.ConnectWithIntent(ctx, dir, policy)
		if err != nil {
			return nil, err
		}
		return checkedStore(ctx, client, notices, policy.Quiet, false)
	}
	store, err := connect(ctx, intent)
	if err != nil {
		return nil, err
	}
	redial := daemon.OpenIntent{StartedBy: intent.StartedBy, Quiet: intent.Quiet, DeferLong: intent.DeferLong}
	return newReconnectingStoreAt(store, func() (cliStore, error) {
		return connect(ctx, redial)
	}), nil
}

type directOpening struct {
	ctx      context.Context
	owner    *daemon.OpenOwner
	hook     bool
	writable bool
}

func newDirectOpening(ctx context.Context, dir string, intent daemon.OpenIntent, hook bool) *directOpening {
	var notice io.Writer
	if !intent.Quiet {
		notice = os.Stderr
	}
	return &directOpening{ctx: ctx, owner: daemon.NewDirectOpenOwner(dir, notice), hook: hook}
}

func (o *directOpening) progress(p memory.OpenProgress) error {
	if p.Phase == "opening" {
		o.writable = true
	}
	if !o.writable {
		return o.ctx.Err()
	}
	if p.Err != nil {
		var deferred *daemon.OpenDeferredError
		if errors.As(p.Err, &deferred) {
			return o.owner.Defer()
		}
		return o.owner.Fail(p.Err)
	}
	if err := o.ctx.Err(); err != nil {
		return err
	}
	if o.hook && !p.Unavailable && (p.Phase == "reembedding" || p.Phase == "migrating" && p.Total > 10000 || p.JSONFallback && p.Total > 10000) {
		return &daemon.OpenDeferredError{State: daemon.OpenState{Phase: p.Phase, Total: p.Total, Provider: p.Provider, JSONFallback: p.JSONFallback}}
	}
	return o.owner.Progress(p)
}
