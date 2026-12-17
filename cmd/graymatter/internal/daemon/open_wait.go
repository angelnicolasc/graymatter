package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/angelnicolasc/graymatter/pkg/memory/rpc"
	bolt "go.etcd.io/bbolt"
)

type openMode int

const (
	openConnect openMode = iota
	openDirect
	openStop
)

type openWait struct {
	stopOwner      OpenState // live owner observed before the RPC handoff
	dir            string
	mode           openMode
	intent         OpenIntent
	policy         PausePolicy
	notices        openNotices
	read           func() (OpenState, error)
	live           func(OpenState) bool
	now            func() time.Time
	sleep          func(context.Context, time.Duration) error
	dial           func(context.Context) (*Client, error)
	spawn          func(context.Context) error
	requestStop    func(OpenState) error
	directReleased func() (bool, error)
}

func newOpenWait(dir string, mode openMode, intent OpenIntent, dedicated bool) (*openWait, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("daemon: resolve data dir: %w", err)
	}
	var notice io.Writer = os.Stderr
	if intent.Quiet || mode == openStop {
		notice = nil
	}
	w := &openWait{
		dir: abs, mode: mode, intent: intent, notices: openNotices{since: time.Now(), writer: notice},
		read: func() (OpenState, error) { return ReadOpenProgress(abs) }, live: OpenState.Live, now: time.Now,
		sleep: func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				return nil
			}
		},
		requestStop: func(s OpenState) error { return RequestOpenStop(abs, s) },
	}
	w.spawn = func(ctx context.Context) error {
		return spawnDaemonContext(ctx, abs, intent.StartedBy, w.policy)
	}
	w.directReleased = func() (bool, error) { return directStoreReleased(abs) }
	w.dial = func(ctx context.Context) (*Client, error) {
		opts := rpc.DialOptions{DataDir: abs, PingOnDial: true}
		dial := rpc.DialSharedContext
		if dedicated {
			dial = rpc.DialContext
		}
		c, err := dial(ctx, opts)
		if err != nil {
			return nil, err
		}
		return &Client{Client: c, dataDir: abs}, nil
	}
	return w, nil
}

// directStoreReleased takes the same shared lock bbolt readers use. The
// existing-file opener also suppresses bbolt's default O_CREATE. A direct
// MCP process can keep serving its transport after its opening was canceled.
func directStoreReleased(dir string) (bool, error) {
	db, err := bolt.Open(filepath.Join(dir, "gray.db"), 0o600, &bolt.Options{
		ReadOnly: true, Timeout: time.Millisecond,
		OpenFile: func(name string, _ int, _ os.FileMode) (*os.File, error) { return os.Open(name) },
	})
	if errors.Is(err, bolt.ErrTimeout) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("verify the canceled opening released gray.db: %w", err)
	}
	return true, db.Close()
}

func sameOwner(a, b OpenState) bool { return a.PID == b.PID && a.Started == b.Started }

type ownerWatch struct {
	last    OpenState
	changed time.Time
}

func (t *ownerWatch) observe(s OpenState, now time.Time) {
	if t.last.Phase != s.Phase || t.last.Done != s.Done || t.last.Visited != s.Visited || !t.last.Deadline.Equal(s.Deadline) {
		t.changed = now
	}
	t.last = s
}
func (t *ownerWatch) expired(now time.Time) bool {
	if !t.last.Deadline.IsZero() {
		return !now.Before(t.last.Deadline.Add(5 * time.Second))
	}
	return !now.Before(t.changed.Add(hostCallTimeout))
}
func (w *openWait) interrupted(s OpenState) error {
	return fmt.Errorf("%s%s", s.interrupted(), daemonLogTail(w.dir))
}
func (w *openWait) stalled(s OpenState) error {
	return fmt.Errorf("graymatter: PID %d stopped making progress while opening the memory store (%s); if it is hung, terminate that process and run the command again", s.PID, s.Phase)
}
func (w *openWait) run(ctx context.Context) (*Client, OpenState, error) {
	var watch ownerWatch
	var baseline OpenState
	var lastErr error
	var rechecked bool
	started := w.now()
	deadline := started.Add(connectBudget)
	delay := 25 * time.Millisecond
	spawned, ready, stopping, polled := false, false, false, false
	for {
		if err := ctx.Err(); err != nil {
			return nil, OpenState{}, err
		}
		now := w.now()
		s, err := w.read()
		missing := errors.Is(err, os.ErrNotExist)
		partial := errors.Is(err, errInvalidOpenState)
		if err != nil && !missing && !partial {
			// Windows can deny an open while the daemon removes its ready
			// record. Only during a known handoff, use the next scheduled
			// poll once. The new observation goes through all normal checks.
			if w.mode == openConnect && !rechecked && !watch.last.Direct &&
				(spawned || watch.last.PID != 0) && progressRemovalConflict(err) &&
				w.now().Add(delay).Before(deadline) {
				rechecked = true
				if err := w.sleep(ctx, delay); err != nil {
					return nil, OpenState{}, err
				}
				if !w.now().Before(deadline) {
					return nil, OpenState{}, err
				}
				continue
			}
			return nil, OpenState{}, err
		}
		if partial && watch.last.PID == 0 && polled && !now.Before(started.Add(time.Second)) {
			// A killed writer can leave a permanently truncated record. Once
			// several polls have yielded no owner, try the ordinary path;
			// bbolt still arbitrates writers. A previously observed owner
			// always keeps its own stall deadline.
			partial, missing = false, true
		}
		if !polled {
			baseline = s
			w.policy = w.intent.pausePolicy(s)
		}
		seen := watch.last.PID != 0
		active := false
		switch {
		case partial:
			// A writer can be between truncation and its single write.
			if seen {
				if !w.live(watch.last) {
					return nil, watch.last, w.interrupted(watch.last)
				}
				active = true
			}
		case !missing:
			if seen && !sameOwner(watch.last, s) {
				return nil, watch.last, w.interrupted(watch.last)
			}
			switch s.Phase {
			case "failed", "paused":
				if w.mode == openStop {
					if !stopping && !w.live(s) {
						return nil, s, nil
					}
					stopping = true
					if s.Direct {
						released, err := w.directReleased()
						if err != nil || released {
							return nil, s, err
						}
					} else if !w.live(s) {
						return nil, s, nil
					}
					// The owner has recorded cancellation but is still releasing the store.
					watch.observe(s, now)
					active = true
				} else if s.Phase == "paused" {
					if seen || (polled && baseline != s) {
						deferred := &OpenDeferredError{State: s}
						if s.Reason == "provider_check" && !s.Direct {
							return nil, s, fmt.Errorf("%w%s", deferred, daemonLogTail(w.dir))
						}
						return nil, s, deferred
					}
					if err := w.intent.Check(s); err != nil {
						return nil, s, err
					}
				} else if seen || (polled && baseline != s) {
					return nil, s, fmt.Errorf("%s%s", s.Description(), daemonLogTail(w.dir))
				}
			case "ready":
				if w.mode == openStop && w.stopOwner.PID == 0 && !s.Direct && w.live(s) {
					w.stopOwner = s
				}
				if !ready {
					deadline = now.Add(connectBudget)
					ready = true
				}
				watch = ownerWatch{}
			default:
				if w.live(s) {
					if w.mode == openStop {
						w.stopOwner = s
					}
					if w.intent.DeferLong && s.Long() && w.mode != openStop {
						return nil, s, &OpenDeferredError{State: s}
					}
					watch.observe(s, now)
					active = true
					if w.mode == openStop && s.Phase == "reembedding" && !stopping {
						if err := w.requestStop(s); err != nil {
							return nil, s, err
						}
						stopping = true
					}
					w.notices.update(now, s)
				} else if seen {
					return nil, s, w.interrupted(s)
				} else if w.mode == openStop {
					return nil, s, nil
				}
			}
		}
		if active {
			if w.intent.DeferLong && !now.Before(deadline) {
				return nil, watch.last, fmt.Errorf("graymatter: opening the memory store (%s) exceeded the %s hook budget", watch.last.Phase, connectBudget)
			}
			if stopping && (watch.last.Phase == "paused" || watch.last.Phase == "failed") && watch.expired(now) {
				if watch.last.Direct {
					return nil, watch.last, fmt.Errorf("graymatter: the direct opening ended (%s), but gray.db is still locked; check the store owner", watch.last.Phase)
				}
				return nil, watch.last, fmt.Errorf("graymatter: the store opening ended (%s), but owner PID %d is still running; check that process before assuming it exited", watch.last.Phase, watch.last.PID)
			}
			if watch.expired(now) {
				return nil, watch.last, w.stalled(watch.last)
			}
		} else if !partial {
			if w.mode != openConnect {
				return nil, OpenState{}, nil
			}
			// A disappeared record might have passed through ready between polls.
			// Try the socket once before deciding that the observed owner failed.
			remaining := deadline.Sub(now)
			if seen && missing {
				remaining = connectBudget
			}
			if remaining <= 0 {
				break
			}
			dialCtx, cancel := context.WithTimeout(ctx, remaining)
			client, dialErr := w.dial(dialCtx)
			cancel()
			if dialErr == nil {
				return client, OpenState{}, nil
			}
			if ctx.Err() != nil {
				return nil, OpenState{}, ctx.Err()
			}
			lastErr = dialErr
			if seen && missing {
				if watch.last.Direct && w.live(watch.last) {
					return nil, watch.last, fmt.Errorf("graymatter: direct store owner PID %d is still running and no daemon is listening; wait for the direct command to release gray.db, then run this command again", watch.last.PID)
				}
				return nil, watch.last, w.interrupted(watch.last)
			}
			if !spawned && (!ready || !polled || baseline.Phase == "ready") {
				if err := w.spawn(ctx); err != nil {
					return nil, OpenState{}, fmt.Errorf("daemon not running and auto-start failed: %w", err)
				}
				spawned = true
			}
		} else if !now.Before(deadline) {
			return nil, OpenState{}, fmt.Errorf("graymatter: could not read the opening progress record: %w", errInvalidOpenState)
		}
		polled = true
		if err := w.sleep(ctx, delay); err != nil {
			return nil, OpenState{}, err
		}
		delay = min(delay*8/5, 400*time.Millisecond)
	}
	return nil, OpenState{}, fmt.Errorf("daemon did not come up within %s: %w%s\nhint: another process may hold %s open; graymatter doctor can diagnose this", connectBudget, lastErr, daemonLogTail(w.dir), filepath.Join(w.dir, "gray.db"))
}

// WaitForOpen observes an opening and retains the permission to verify
// after a direct caller acquires the writer lock.
func (o *OpenOwner) WaitForOpen(ctx context.Context, intent OpenIntent) error {
	w, err := newOpenWait(o.dir, openDirect, intent, false)
	if err != nil {
		return err
	}
	_, _, err = w.run(ctx)
	o.policy = w.policy
	return err
}

// WaitForOpenStop never spawns. An empty state means to try the normal RPC
// stop. A terminal state describes the outcome. A nonterminal state with a
// dead owner means there was no running opener at the first observation.
func WaitForOpenStop(ctx context.Context, dir string) (OpenState, error) {
	w, err := newOpenWait(dir, openStop, OpenIntent{}, false)
	if err != nil {
		return OpenState{}, err
	}
	_, s, err := w.run(ctx)
	return s, err
}
