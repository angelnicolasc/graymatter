package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/procidentity"
)

const openProgressFile = "open-progress.json"

type OpenState struct {
	PID          int       `json:"pid"`
	Started      int64     `json:"started"`
	Phase        string    `json:"phase"`
	Done         int       `json:"done"`
	Direct       bool      `json:"direct,omitempty"`
	Visited      int       `json:"visited,omitempty"`
	Total        int       `json:"total"`
	Resumed      bool      `json:"resumed"`
	Provider     string    `json:"provider,omitempty"`
	Previous     string    `json:"previous,omitempty"`
	Reason       string    `json:"reason,omitempty"`
	Deadline     time.Time `json:"deadline,omitzero"`
	Canceled     bool      `json:"canceled,omitempty"`
	Scanning     bool      `json:"scanning,omitempty"`
	Adopted      bool      `json:"adopted,omitempty"`
	JSONFallback bool      `json:"json_fallback,omitempty"`
}

func (s OpenState) Live() bool {
	info, err := procidentity.Inspect(s.PID)
	return err == nil && info.Live && info.Started == s.Started
}
func (s OpenState) Long() bool { return s.Phase == "migrating" || s.Phase == "reembedding" }

func (s OpenState) Description() string {
	switch s.Phase {
	case "paused":
		msg := fmt.Sprintf("graymatter: re-embedding is paused (%s facts left). Run graymatter recall <agent-id> <query> to resume.", groupedCount(max(0, s.Total-s.Done)))
		if s.Previous != "" {
			msg += fmt.Sprintf(" To return to the previous provider, select %s as the embedding provider.", s.Previous)
		}
		return msg
	case "failed":
		if s.Canceled {
			return "graymatter: opening was canceled before switching the embedding provider; the previous family was preserved"
		}
		if s.Reason == "provider_check" {
			return "graymatter: the embedding provider check failed; verify the provider configuration and run the command again"
		}
		return "graymatter: the daemon failed while opening the memory store; see the daemon log"
	case "ready":
		return "graymatter: the memory store is ready"
	}
	if !s.Live() {
		return s.interrupted()
	}
	return fmt.Sprintf("graymatter: opening the memory store (PID %d, %s, %s of %s facts)", s.PID, s.Phase, groupedCount(s.Done), groupedCount(s.Total))
}

func (s OpenState) interrupted() string {
	action := "optimizing"
	if s.Phase == "reembedding" {
		action = "re-embedding"
	}
	return fmt.Sprintf("graymatter: the owner (PID %d) stopped during %s while %s the memory store; run the command again to resume", s.PID, s.Phase, action)
}

var errInvalidOpenState = errors.New("invalid open progress record")

// readOpenRecord checks the entry before opening it and caps the bytes read,
// including for an interrupted or damaged cancellation request.
func readOpenRecord(path string, limit int64) ([]byte, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, errInvalidOpenState
	}
	f, err := openRecordReader(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || !os.SameFile(before, info) {
		return nil, errInvalidOpenState
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errInvalidOpenState
	}
	return data, nil
}

func ReadOpenProgress(dir string) (OpenState, error) {
	const limit = 64 << 10
	b, err := readOpenRecord(filepath.Join(dir, openProgressFile), limit)
	if err != nil {
		return OpenState{}, err
	}
	var s OpenState
	var required map[string]json.RawMessage
	if len(b) == 0 || b[len(b)-1] != '}' || json.Unmarshal(b, &required) != nil || json.Unmarshal(b, &s) != nil {
		return OpenState{}, errInvalidOpenState
	}
	for _, key := range []string{"pid", "started", "phase", "done", "total", "resumed"} {
		raw := required[key]
		if len(raw) == 0 || string(raw) == "null" {
			return OpenState{}, errInvalidOpenState
		}
	}
	if s.PID <= 0 || s.Started <= 0 || s.Phase == "" || s.Done < 0 || s.Total < 0 || s.Visited < 0 || (s.Phase == "failed" && s.Reason == "") {
		return OpenState{}, errInvalidOpenState
	}
	return s, nil
}

// OpenIntent applies to the initial opening only. A zero value preserves a pause.
type OpenIntent struct {
	StartedBy      string // Project ID to report if this connection starts a daemon.
	ResumePaused   bool
	ExplicitFamily string
	DeferLong      bool
	Quiet          bool
}

func (i OpenIntent) Check(s OpenState) error {
	switch {
	case s.Phase == "paused":
		if i.ResumePaused || (i.ExplicitFamily != "" && s.Provider != "" && !strings.EqualFold(i.ExplicitFamily, s.Provider)) {
			return nil
		}
	case i.DeferLong && s.Long() && s.Live():
	default:
		return nil
	}
	return &OpenDeferredError{State: s}
}

type OpenDeferredError struct{ State OpenState }

func (e *OpenDeferredError) Error() string { return e.State.Description() }

func groupedCount(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

type openNotices struct {
	since                  time.Time
	migrating, reembedding bool
	writer                 io.Writer
}

func (n *openNotices) update(now time.Time, s OpenState) {
	if n.writer == nil || now.Sub(n.since) < time.Second {
		return
	}
	switch s.Phase {
	case "migrating":
		if n.migrating || s.Scanning {
			return
		}
		n.migrating = true
		if s.Resumed {
			fmt.Fprintf(n.writer, "graymatter: finishing the memory store optimization (%s facts left). This may take a moment...\n", groupedCount(s.Total))
		} else {
			fmt.Fprintf(n.writer, "graymatter: optimizing the memory store, one time only (%s facts). This may take a moment...\n", groupedCount(s.Total))
		}
	case "reembedding":
		if n.reembedding || s.Scanning || s.Total == 0 {
			return
		}
		n.reembedding = true
		noun := "facts"
		if s.Total == 1 {
			noun = "fact"
		}
		fmt.Fprintf(n.writer, "graymatter: re-embedding the memory store with %s (%s %s). This may take a while...\n", s.Provider, groupedCount(s.Total), noun)
	}
}
