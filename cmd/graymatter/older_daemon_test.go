package main

import (
	"bytes"
	"strings"
	"sync"
	"testing"

	"github.com/angelnicolasc/graymatter/pkg/memory"
)

type fakeOlderDaemon bool

func (f fakeOlderDaemon) OlderDaemon() bool { return bool(f) }

// The CLI warns once per process on stderr and goes on.
func TestWarnOlderDaemonOncePerProcess(t *testing.T) {
	var out bytes.Buffer
	prevWriter := olderDaemonWriter
	olderDaemonWriter, olderDaemonOnce = &out, sync.Once{}
	t.Cleanup(func() { olderDaemonWriter, olderDaemonOnce = prevWriter, sync.Once{} })

	warnOlderDaemon(fakeOlderDaemon(false))
	if out.Len() != 0 {
		t.Fatalf("current daemon warned: %q", out.String())
	}
	warnOlderDaemon(fakeOlderDaemon(true))
	warnOlderDaemon(fakeOlderDaemon(true))
	if got := strings.Count(out.String(), "older version"); got != 1 {
		t.Fatalf("warnings = %d: %q", got, out.String())
	}
	if !strings.Contains(out.String(), "graymatter daemon stop") {
		t.Fatalf("warning lacks the remedy: %q", out.String())
	}
}

type doctorOlderDaemon struct{ doctorRecordingDaemon }

func (*doctorOlderDaemon) OlderDaemon() bool { return true }

// Doctor's store check flags an older daemon without extra RPCs.
func TestDoctorFlagsOlderDaemon(t *testing.T) {
	dir := t.TempDir()
	seedGrayDB(t, dir, 1)
	d := &doctorOlderDaemon{doctorRecordingDaemon{agents: []string{"doc-agent"}, stats: map[string]memory.MemoryStats{"doc-agent": {FactCount: 1}}}}
	c := doctorDaemonStore(d, dir)
	if c.Status != "warn" || !strings.Contains(c.Detail, "older version") || !strings.Contains(c.Hint, "graymatter daemon stop") {
		t.Fatalf("older daemon not flagged: %+v", c)
	}
}
