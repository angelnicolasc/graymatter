package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/configwarnings"
	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/daemon"
)

type hookConnection struct {
	store cliStore
	ctx   context.Context
	close func() error
}

// Keep the concrete store available to callers that check RPC capabilities.
// Collect warnings on both sides of the operation in case it reconnects.
func openHookConnection(ctx context.Context, route runtimeContext, payload hookEventPayload, event string, wait bool) (*hookConnection, error) {
	start := timeNow()
	var notes configwarnings.Collector
	ctx = withExtractionWarnings(withDaemonProject(ctx, route.agentID), notes.Add)
	store, err := openHookEventStore(ctx, route.storeDir, wait)
	if err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}
	notes.Add(configwarnings.FromStore(store))
	return &hookConnection{store: store, ctx: ctx, close: func() error {
		notes.Add(configwarnings.FromStore(store))
		err := store.Close()
		if warnings := notes.List(); len(warnings) > 0 {
			hookLogAt(route, payload, event, timeNow().Sub(start), "warning", strings.Join(warnings, " "))
		}
		return err
	}}, nil
}

func hookConfigError(err error) *daemon.ConfigError {
	var mismatch *daemon.ConfigError
	if errors.As(err, &mismatch) {
		return mismatch
	}
	return nil
}

// If one namespace remained available, keep its facts. A connection failure
// in the other namespace still needs a visible, safe explanation.
func hookRecallDegradation(route runtimeContext, payload hookEventPayload, event string, start time.Time, err error) string {
	if err == nil {
		return ""
	}
	if mismatch := hookConfigError(err); mismatch != nil {
		hookLogAt(route, payload, event, timeNow().Sub(start), "error", mismatch.Error())
		return "_Memory recall was incomplete. " + mismatch.Error() + "_"
	}
	hookLogAt(route, payload, event, timeNow().Sub(start), "error", err.Error())
	return ""
}
