package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/procidentity"
	"github.com/angelnicolasc/graymatter/pkg/memory"
)

var (
	ErrOpenPaused   = errors.New("re-embedding paused after the provider was adopted")
	ErrOpenCanceled = errors.New("opening canceled before the new provider was adopted")
)

// OpenOwner publishes only after its caller wins the store lock. Its caller
// finishes the record before releasing that lock, including on error.
type OpenOwner struct {
	dir      string
	direct   bool
	mu       sync.Mutex
	state    OpenState
	paused   *OpenState
	policy   PausePolicy
	written  time.Time
	last     OpenState
	finished bool
	timer    *time.Timer
	notices  openNotices
	logf     func(string, ...any)
}

func NewOpenOwner(dir string, notice io.Writer) *OpenOwner {
	return &OpenOwner{dir: dir, notices: openNotices{since: time.Now(), writer: notice}}
}

// NewDirectOpenOwner records that opening occurs inside a CLI or MCP process
// whose lifetime can extend beyond cancellation and release of the store.
func NewDirectOpenOwner(dir string, notice io.Writer) *OpenOwner {
	owner := NewOpenOwner(dir, notice)
	owner.direct = true
	owner.policy.Client = true
	return owner
}

func writeOpenJSON(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	// Open without truncating. An invalid sidecar must never redirect a
	// progress update into another file in the user's store.
	before, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if before != nil && !before.Mode().IsRegular() {
		return fmt.Errorf("opening record %s is not a regular file", path)
	}
	flags := os.O_RDWR
	if before == nil {
		flags |= os.O_CREATE | os.O_EXCL
	}
	f, err := os.OpenFile(path, flags, 0o600)
	if errors.Is(err, os.ErrExist) && before == nil {
		// Another requester may publish the identical cancellation at once.
		return fmt.Errorf("opening record %s was created concurrently: %w", path, err)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	current, err := f.Stat()
	if err != nil {
		return err
	}
	if !current.Mode().IsRegular() || (before != nil && !os.SameFile(before, current)) {
		return fmt.Errorf("opening record %s changed before writing", path)
	}
	if err := checkOpenRecordLinks(f, current); err != nil {
		return err
	}
	// Truncate in place so a reader can keep its handle open on Windows.
	if err := f.Truncate(0); err != nil {
		return err
	}
	_, err = f.Write(data)
	return err
}
func (s OpenState) shouldWrite(last OpenState, elapsed time.Duration) bool {
	if s == last {
		return false
	}
	// Always publish phase, deadline or other metadata changes. Only a
	// change confined to the counter can be throttled.
	completed := s.Done != last.Done && s.Done == s.Total
	last.Done, last.Visited = s.Done, s.Visited
	return s != last || completed || (s.Phase == "migrating" && !s.Scanning) || elapsed >= time.Second
}

func (o *OpenOwner) Progress(p memory.OpenProgress) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.state.PID == 0 {
		// Another owner can pause after the initial check but before this
		// writer wins the lock. Reject that open before changing the record.
		prior, readErr := ReadOpenProgress(o.dir)
		if readErr != nil && !errors.Is(readErr, os.ErrNotExist) && !errors.Is(readErr, errInvalidOpenState) {
			return readErr
		}
		if err := o.policy.check(prior); err != nil {
			return err
		}
		pid := os.Getpid()
		info, err := procidentity.Inspect(pid)
		if errors.Is(err, errors.ErrUnsupported) {
			return nil
		}
		if err != nil {
			return err
		}
		o.state = OpenState{PID: pid, Started: info.Started}
		// The owner holds the writer lock here. Retain the previous pause
		// until the replacement queue is durable or the open succeeds.
		if prior.Phase == "paused" {
			prior.PID, prior.Started, prior.Direct = pid, info.Started, o.direct
			o.paused = &prior
		}
		// Clean requests of former owners before publishing this one.
		entries, err := os.ReadDir(o.dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := entry.Name()
			if !strings.HasPrefix(name, "open-cancel-") {
				continue
			}
			var pid int
			var started int64
			if _, err := fmt.Sscanf(name, "open-cancel-%d-%d.json", &pid, &started); err != nil || name != fmt.Sprintf("open-cancel-%d-%d.json", pid, started) {
				continue
			}
			path := filepath.Join(o.dir, name)
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) && pid == o.state.PID && started == o.state.Started {
				return err
			}
		}
	}
	if o.paused != nil && p.Phase == "reembedding" && p.Adopted {
		// A scan counts rows, not conversions. On the same destination,
		// keep the pause until the first conversion commits or Open succeeds.
		family := providerFamily(p.Provider)
		if family == "" || family != providerFamily(o.paused.Provider) || (!p.Scanning && p.Done > 0) {
			o.paused = nil
		}
	}
	if p.Unavailable || p.Blocked {
		if o.paused == nil {
			// A prior interruption without a pause still allows keyword use.
			return nil
		}
		o.paused.Reason = "provider_unavailable"
		if p.Blocked {
			o.paused.Reason = "pending_vector"
		}
		o.paused.Canceled = false
		return &OpenDeferredError{State: *o.paused}
	}
	s := OpenState{
		PID: o.state.PID, Started: o.state.Started, Direct: o.direct, Visited: p.Visited,
		Phase: p.Phase, Done: p.Done, Total: p.Total, Resumed: p.Resumed,
		Provider: p.Provider, Previous: providerFamily(p.Previous), Deadline: p.Deadline,
		Scanning: p.Scanning, Adopted: p.Adopted, JSONFallback: p.JSONFallback,
	}
	o.state = s
	now := time.Now()
	// Migrating reports committed batches. During scans, record increments
	// at most once a second; always publish phase, total and RPC deadline changes.
	if s.shouldWrite(o.last, now.Sub(o.written)) {
		if err := writeOpenJSON(filepath.Join(o.dir, openProgressFile), s); err != nil {
			return err
		}
		o.last, o.written = s, now
	}
	o.notices.update(now, s)
	if o.notices.writer != nil && o.timer == nil && now.Before(o.notices.since.Add(time.Second)) {
		o.timer = time.AfterFunc(time.Until(o.notices.since.Add(time.Second)), func() {
			o.mu.Lock()
			defer o.mu.Unlock()
			o.notices.update(time.Now(), o.state)
		})
	}
	if s.Phase == "reembedding" && !(s.Adopted && s.Scanning) {
		b, err := readOpenRecord(openCancelPath(o.dir, s), 1024)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		var target struct {
			PID     int
			Started int64
		}
		if err == nil && json.Unmarshal(b, &target) == nil && target.PID == s.PID && target.Started == s.Started {
			if s.Adopted {
				return ErrOpenPaused
			}
			return ErrOpenCanceled
		}
	}
	return nil
}
func openCancelPath(dir string, s OpenState) string {
	return filepath.Join(dir, fmt.Sprintf("open-cancel-%d-%d.json", s.PID, s.Started))
}

// RequestOpenStop addresses only the owner the caller observed. A stale
// requester cannot overwrite or cancel a different process's request.
func RequestOpenStop(dir string, s OpenState) error {
	if s.Phase != "reembedding" || !s.Live() {
		return fmt.Errorf("cannot cancel an inactive opening")
	}
	current, err := ReadOpenProgress(dir)
	if errors.Is(err, os.ErrNotExist) || (err == nil && (!sameOwner(current, s) || current.Phase != "reembedding")) {
		return nil
	}
	if err != nil && !errors.Is(err, errInvalidOpenState) {
		return err
	}
	target := struct {
		PID     int   `json:"pid"`
		Started int64 `json:"started"`
	}{s.PID, s.Started}
	path := openCancelPath(dir, s)
	err = writeOpenJSON(path, target)
	if errors.Is(err, os.ErrExist) {
		return writeOpenJSON(path, target)
	}
	return err
}

func (o *OpenOwner) finish(phase string, cause error) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.finished || o.state.PID == 0 || o.state.Phase == "" {
		return nil
	}
	o.finished = true
	if o.timer != nil {
		o.timer.Stop()
	}
	o.notices.writer = nil
	o.state.Phase = phase
	o.state.Deadline = time.Time{}
	if phase == "failed" {
		o.state.Reason = "error"
		o.state.Canceled = errors.Is(cause, ErrOpenCanceled)
		var failure interface {
			error
			OpenFailureReason() string
		}
		if errors.As(cause, &failure) && failure.OpenFailureReason() == "provider_check" {
			o.state.Reason = "provider_check"
			// A waiting client reads the log as soon as the terminal state
			// appears. Publish only the provider's sanitized check error.
			if o.logf != nil {
				o.logf("daemon: %s", failure.Error())
			}
		}
	}
	if o.paused != nil && phase != "ready" {
		// A failed check, a pre-commit cancellation, or a deferred hook must
		// not discard the original destination or change its remaining count.
		if phase == "failed" {
			o.paused.Reason, o.paused.Canceled = o.state.Reason, o.state.Canceled
		}
		o.state = *o.paused
		o.state.Deadline = time.Time{}
		phase = "paused"
	}
	if phase == "" {
		// A deferred direct opening releases the lock without reporting a failure. If a reader holds the marker, leave an inert record.
		o.state.Phase = "ready"
	}
	if err := writeOpenJSON(filepath.Join(o.dir, openProgressFile), o.state); err != nil {
		return err
	}
	if err := os.Remove(openCancelPath(o.dir, o.state)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if phase == "failed" || phase == "paused" {
		return nil
	}
	for attempt := 0; attempt < 6; attempt++ {
		err := os.Remove(filepath.Join(o.dir, openProgressFile))
		if err == nil || errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if attempt < 5 {
			time.Sleep(100 * time.Millisecond)
		}
	}
	// A reader may still hold the Windows file. The ready record is terminal.
	return nil
}
func (o *OpenOwner) Ready() error { return o.finish("ready", nil) }
func (o *OpenOwner) Fail(err error) error {
	var deferred *OpenDeferredError
	if errors.Is(err, ErrOpenPaused) || (errors.As(err, &deferred) && deferred.State.Phase == "paused") {
		return o.finish("paused", err)
	}
	return o.finish("failed", err)
}
func (o *OpenOwner) Defer() error { return o.finish("", nil) }
