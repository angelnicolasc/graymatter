package daemon

import (
	"os"
	"path/filepath"
	"testing"
)

// TestKGAutoEnabled_DecisionTable pins the OR-semantics in one place: flag,
// environment, or the init --kg sentinel each enable auto-population; none
// means off. This is the function that keeps a hand-run daemon and one
// spawned by an MCP client in agreement.
func TestKGAutoEnabled_DecisionTable(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GRAYMATTER_KG", "")

	if kgAutoEnabled(dir, false) {
		t.Error("nothing opted in: auto-population must be off")
	}

	t.Setenv("GRAYMATTER_KG", "1")
	if !kgAutoEnabled(dir, false) {
		t.Error("GRAYMATTER_KG=1 must enable regardless of sentinel")
	}
	os.Unsetenv("GRAYMATTER_KG")

	if err := os.WriteFile(KGSentinelPath(dir), nil, 0o644); err != nil {
		t.Fatalf("write sentinel: %v", err)
	}
	if !kgAutoEnabled(dir, false) {
		t.Error("sentinel must enable auto-population")
	}
	if got, want := KGSentinelPath(dir), filepath.Join(dir, "kg.auto"); got != want {
		t.Errorf("KGSentinelPath = %q, want %q", got, want)
	}
}

func TestKGAutoSelectionPrecedence(t *testing.T) {
	cfg := isolatedConfig(t)
	for _, marker := range []bool{false, true} {
		dir := t.TempDir()
		if marker {
			if err := os.WriteFile(KGSentinelPath(dir), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		for _, flag := range []bool{false, true} {
			for _, env := range []string{"0", "1"} {
				t.Setenv("GRAYMATTER_KG", env)
				auto, origin := kgAutoSelection(dir, flag)
				want := "default"
				switch {
				case flag:
					want = "flag"
				case env == "1":
					want = "env"
				case marker:
					want = "store"
				}
				if origin != want || auto != (want != "default") {
					t.Fatalf("flag=%t env=%s marker=%t: got %t from %s, want source %s", flag, env, marker, auto, origin, want)
				}
				peer := configFixture{entries: snapshotConfig(cfg, "keyword", auto, origin).public}
				for _, client := range []string{"", "1"} {
					t.Setenv("GRAYMATTER_KG", client)
					got, err := CheckConfig(t.Context(), &peer, dir, true)
					if err != nil || got.Conflict != nil || (len(got.Warnings) != 0) != (client == "1" && !auto) {
						t.Fatalf("flag=%t env=%s marker=%t client=%q: unexpected comparison", flag, env, marker, client)
					}
				}
			}
		}
	}
}

// TestDaemonSpawnHonorsInitKGSentinel is the acceptance test for the whole
// mechanism: `graymatter init --kg` writes the marker; later, an MCP client
// spawns a daemon WITHOUT any flag or environment — and KGState must report
// auto-population on. Uses a real built binary and the real spawn path.
func TestDaemonSpawnHonorsInitKGSentinel(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a binary; skipped in -short")
	}
	withBuiltDaemon(t)
	t.Setenv("GRAYMATTER_KG", "")

	dir := t.TempDir()
	if err := os.WriteFile(KGSentinelPath(dir), nil, 0o644); err != nil {
		t.Fatalf("simulate init --kg: %v", err)
	}

	c, err := ConnectWithIntent(t.Context(), dir, OpenIntent{StartedBy: "project-a"})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = c.Shutdown(); _ = c.Close() }()

	state, err := c.KGState()
	if err != nil {
		t.Fatalf("KGState: %v", err)
	}
	if !state.AutoPopulate {
		t.Fatal("spawned daemon ignored the kg.auto sentinel")
	}

	// Changing the store marker or attaching from a second project must
	// not change the running daemon's configuration or origin.
	if err := os.Remove(KGSentinelPath(dir)); err != nil {
		t.Fatal(err)
	}
	dedicated, err := ConnectContextWithIntent(t.Context(), dir, OpenIntent{StartedBy: "project-b"})
	if err != nil {
		t.Fatal(err)
	}
	defer dedicated.Close()
	for _, client := range []*Client{c, dedicated} {
		entries, by, ok := client.DaemonConfig()
		if !ok || by != "project-a" {
			t.Fatal("daemon did not report the launching project's ID")
		}
		var graph, auto, family bool
		for _, entry := range entries {
			switch entry.Name {
			case "kg.auto":
				graph = entry.Source == "store" && entry.Value == "true"
			case "embedding.mode":
				auto = entry.Source == "default" && entry.Value == "auto"
			case "embedding.family":
				family = true
			}
		}
		if !graph || !auto || family {
			t.Fatal("expected graph auto-population and automatic embedding with no active provider")
		}
	}
}

// TestDaemonSpawnWithoutSentinelStaysOff guards the other half of the
// contract: without any opt-in, a spawned daemon must not wire extraction.
func TestDaemonSpawnWithoutSentinelStaysOff(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a binary; skipped in -short")
	}
	withBuiltDaemon(t)
	t.Setenv("GRAYMATTER_KG", "")

	dir := t.TempDir()
	c, err := Connect(dir)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = c.Shutdown(); _ = c.Close() }()

	state, err := c.KGState()
	if err != nil {
		t.Fatalf("KGState: %v", err)
	}
	if state.AutoPopulate {
		t.Fatal("daemon wired extraction with no flag, env, or sentinel")
	}
}
