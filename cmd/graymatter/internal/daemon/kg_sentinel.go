package daemon

import (
	"os"
	"path/filepath"
)

// KGSentinelFile is the marker `graymatter init --kg` drops into the data
// directory to request knowledge-graph auto-population for every future
// daemon — spawned automatically by MCP clients (which launch their servers
// with their own environment, so an exported GRAYMATTER_KG in a shell does
// not reach them) or run by hand. It is runtime state written by one of our
// commands, not user-authored configuration: same statute as the HTTP token
// file, and no change to the no-config-files promise.
const KGSentinelFile = "kg.auto"

// KGSentinelPath returns the sentinel's location inside dataDir.
func KGSentinelPath(dataDir string) string {
	return filepath.Join(dataDir, KGSentinelFile)
}

func kgAutoEnabled(dataDir string, flagKG bool) bool {
	enabled, _ := kgAutoSelection(dataDir, flagKG)
	return enabled
}

func kgAutoFromEnv() bool {
	return os.Getenv("GRAYMATTER_KG") == "1"
}

// kgAutoSelection reports the first request to enable extraction during
// consolidation, in order of precedence:
//
//   - --kg flag (explicit, strongest)
//   - GRAYMATTER_KG=1 in the daemon's own environment
//   - the kg.auto sentinel left by `graymatter init --kg`
//
// The engine contract is untouched either way: SetKG stays an explicit call
// the daemon makes here, and pkg/memory's wiring-contract test keeps pinning
// that shipped defaults never auto-wire on their own.
func kgAutoSelection(dataDir string, flagKG bool) (bool, string) {
	if flagKG {
		return true, "flag"
	}
	if kgAutoFromEnv() {
		return true, "env"
	}
	if _, err := os.Stat(KGSentinelPath(dataDir)); err == nil {
		return true, "store"
	}
	return false, "default"
}
