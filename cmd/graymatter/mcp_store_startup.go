package main

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/daemon"
	gmcp "github.com/angelnicolasc/graymatter/cmd/graymatter/internal/mcp"
)

type mcpOpenAttempt struct {
	done     chan struct{}
	previous daemon.OpenState
	resuming bool
	store    cliStore
	err      error
}

// The transport owns the initial connection and any retry. Canceling one
// request stops that request's wait while other requests can share the open.
type mcpStoreStartup struct {
	ctx      context.Context
	cancel   context.CancelFunc
	open     func(context.Context, bool) (cliStore, error)
	progress func() (daemon.OpenState, error)

	mu      sync.Mutex
	attempt *mcpOpenAttempt
	used    bool
}

func startMCPStore(ctx context.Context, open func(context.Context, bool) (cliStore, error), progress func() (daemon.OpenState, error)) *mcpStoreStartup {
	ctx, cancel := context.WithCancel(ctx)
	s := &mcpStoreStartup{ctx: ctx, cancel: cancel, open: open, progress: progress}
	s.start(true)
	return s
}

// Called before publication, or under mu. Closing done publishes the whole
// result to all waiters, including those joined to an earlier failed attempt.
func (s *mcpStoreStartup) start(initial bool) {
	previous, _ := s.progress()
	a := &mcpOpenAttempt{done: make(chan struct{}), previous: previous}
	a.resuming = initial && previous.Phase == "paused" && providerChangeIntent().Check(previous) == nil
	s.attempt = a
	go func() {
		a.store, a.err = s.open(s.ctx, initial)
		close(a.done)
	}()
}

func (s *mcpStoreStartup) ForInitialize(ctx context.Context) (gmcp.Backend, string) {
	s.mu.Lock()
	s.used = true
	a := s.attempt
	s.mu.Unlock()
	return s.waitForInitialize(ctx, a)
}

func (s *mcpStoreStartup) waitForInitialize(ctx context.Context, a *mcpOpenAttempt) (gmcp.Backend, string) {
	ctx, cancel := context.WithTimeout(ctx, gmcp.InitializeStoreTimeout)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	previous := a.previous
	for {
		state, err := s.progress()
		if err == nil {
			switch {
			case state.Phase == "paused":
				// An explicit provider change may already be replacing the
				// pause this attempt inherited. Avoid announcing the old pause.
				if a.resuming && state.PID == a.previous.PID && state.Started == a.previous.Started && state.Provider == a.previous.Provider {
					select {
					case <-a.done:
					default:
						return nil, ""
					}
				}
				return nil, state.Description()
			case state.Phase == "failed":
				if previous.Phase != "failed" || previous.PID != state.PID || previous.Started != state.Started {
					return nil, ""
				}
			case state.Long() && state.Live():
				return nil, ""
			default:
				previous = state
			}
		}
		select {
		case <-ctx.Done():
			return nil, ""
		case <-s.ctx.Done():
			return nil, ""
		case <-a.done:
			// Recheck progress for a pause committed while the open finished.
			if a.err != nil {
				if state, err := s.progress(); err == nil && state.Phase == "paused" {
					return nil, state.Description()
				}
			}
			return a.store, ""
		case <-ticker.C:
		}
	}
}

func (s *mcpStoreStartup) ForTool(ctx context.Context) (gmcp.Backend, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if err := s.ctx.Err(); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	s.used = true
	select {
	case <-s.attempt.done:
		if s.attempt.err != nil {
			s.start(false)
		}
	default:
	}
	a := s.attempt
	s.mu.Unlock()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	case <-a.done:
		if a.err != nil {
			return nil, fmt.Errorf("open memory: %w", a.err)
		}
		return a.store, nil
	}
}

// Stdio with immediate EOF has historically initialized a new store and
// reported ordinary open errors to the caller even without a handshake.
func (s *mcpStoreStartup) unusedOpenError() error {
	s.mu.Lock()
	used, a := s.used, s.attempt
	s.mu.Unlock()
	if !used {
		s.waitForInitialize(s.ctx, a)
		select {
		case <-a.done:
			if a.err != nil {
				return fmt.Errorf("open memory: %w", a.err)
			}
		default:
		}
	}
	return nil
}

func (s *mcpStoreStartup) close(drain func()) {
	s.mu.Lock()
	s.cancel()
	a := s.attempt
	s.mu.Unlock()
	<-a.done
	if drain != nil {
		drain()
	}
	if a.store != nil {
		_ = a.store.Close()
	}
}
