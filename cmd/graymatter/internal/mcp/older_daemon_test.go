package mcp

import (
	"strings"
	"testing"

	"github.com/angelnicolasc/graymatter"
)

type olderDaemonBackend struct{ Backend }

func (olderDaemonBackend) OlderDaemon() bool { return true }

// An MCP session served by an older daemon is told so at initialize.
func TestInitializeNamesOlderDaemon(t *testing.T) {
	cfg := graymatter.DefaultConfig()
	cfg.DataDir = t.TempDir()
	mem, err := graymatter.NewWithConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mem.Close() })
	for _, full := range []bool{true, false} {
		var opts []Option
		if full {
			opts = append(opts, WithFullCatalog())
		}
		got := initializeInstructions(t, New(olderDaemonBackend{NewDirectBackend(mem, nil)}, "test", opts...))
		if !strings.Contains(got, olderDaemonInstructions) {
			t.Fatalf("full=%v: initialize lacks the older-daemon notice: %q", full, got)
		}
		current := initializeInstructions(t, New(NewDirectBackend(mem, nil), "test", opts...))
		if strings.Contains(current, olderDaemonInstructions) {
			t.Fatalf("full=%v: current daemon got the notice", full)
		}
	}
}
