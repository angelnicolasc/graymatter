package daemon

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	graymatter "github.com/angelnicolasc/graymatter"
	"github.com/angelnicolasc/graymatter/pkg/memory/rpc"
)

// ConfigError stops an operation before the client sends its payload.
type ConfigError struct{ Message string }

func (e *ConfigError) Error() string { return e.Message }

// ConfigReport contains only text suitable for diagnostics. Extraction
// notices belong to the operation that can invoke the extractor.
type ConfigReport struct {
	Detail     string
	Conflict   *ConfigError
	Warnings   []string
	Extraction []string
	Unverified bool
}

type configPeer interface {
	DaemonConfig() ([]rpc.ConfigEntry, string, bool)
	RefreshDaemonConfig(context.Context) error
}

// ValidateEmbedding preserves the same error category for direct opens,
// connection attempts, and hooks that need to explain a skipped operation.
func ValidateEmbedding(cfg graymatter.Config) error {
	if err := cfg.ValidateEmbedding(); err != nil {
		return &ConfigError{Message: err.Error()}
	}
	return nil
}

// Ping rechecks identity after a health probe. A running daemon can adopt
// a provider after the original handshake, making its endpoint relevant.
func (c *Client) Ping() error {
	cfg := graymatter.DefaultConfig()
	if err := ValidateEmbedding(cfg); err != nil {
		return err
	}
	if err := c.Client.Ping(); err != nil {
		return err
	}
	return c.checkPing(context.Background(), cfg)
}

func (c *Client) checkPing(ctx context.Context, cfg graymatter.Config) error {
	entries, started, supported := c.DaemonConfig()
	local := snapshotConfig(cfg, "", false, "default")
	for _, name := range local.selectedSecrets(entries) {
		if name == "embedding.url.ollama" {
			report, err := CheckConfig(ctx, c, c.dataDir, false)
			if err != nil {
				return err
			}
			if report.Conflict != nil {
				return report.Conflict
			}
			return nil
		}
	}
	return checkIdentity(local.public, entries, started, supported)
}

// A scoped search must compare the reply to its own probe. Read the
// salt on either side of that probe only for a private Ollama URL.
func scopedIdentity(cfg graymatter.Config, dir string) func([]rpc.ConfigEntry, string, bool) error {
	local := snapshotConfig(cfg, "", false, "default")
	var before configSalt
	private := false
	for _, key := range local.keys {
		if key.name == ollamaEndpointSecret {
			var err error
			before, err = ensureConfigSalt(dir)
			private = err == nil
		}
	}
	return func(entries []rpc.ConfigEntry, started string, supported bool) error {
		public := local.public
		if private {
			after, err := readConfigSalt(dir)
			if err == nil && before == after {
				public = local.entries(after, true)
			}
		}
		return checkIdentity(public, entries, started, supported)
	}
}

func checkIdentity(local, entries []rpc.ConfigEntry, started string, supported bool) error {
	report := compareConfig(local, entries, started, supported)
	if report.Conflict != nil {
		return report.Conflict
	}
	return nil
}

// CheckConfig uses the negotiated connection. Only a secret comparison needs
// a fresh ping between two reads of the same generation of the store salt.
func CheckConfig(ctx context.Context, peer configPeer, dir string, readOnly bool) (ConfigReport, error) {
	if err := ctx.Err(); err != nil {
		return ConfigReport{}, err
	}
	cfg := graymatter.DefaultConfig()
	if err := ValidateEmbedding(cfg); err != nil {
		return ConfigReport{}, err
	}
	// Only the daemon needs to read kg.auto. An inherited store setting
	// cannot express a client preference, even if the marker has changed.
	auto := kgAutoFromEnv()
	local := snapshotConfig(cfg, "", auto, source(auto))
	entries, started, supported := peer.DaemonConfig()
	var salt configSalt
	stable := false
	if supported && len(local.selectedSecrets(entries)) > 0 {
		for i := 0; i < 3; i++ {
			before, err := readConfigSalt(dir)
			if err != nil && !readOnly {
				before, err = ensureConfigSalt(dir)
			}
			if pingErr := peer.RefreshDaemonConfig(ctx); pingErr != nil {
				return ConfigReport{}, pingErr
			}
			entries, started, supported = peer.DaemonConfig()
			after, readErr := readConfigSalt(dir)
			if err == nil && readErr == nil && before == after {
				salt, stable = after, true
				break
			}
			if err != nil && readErr != nil {
				break
			}
		}
	}
	report := compareWithSaltStatus(local.entries(salt, stable), entries, started, supported, readOnly && !stable)
	if supported && !stable {
		for _, name := range local.selectedSecrets(entries) {
			if readOnly && name == "embedding.url.ollama" {
				// A public endpoint can still be distinguished from a private
				// one. Two private values require the same generation of salt.
				continue
			}
			report.Unverified = true
			report.Detail += " · " + name + " comparison unavailable (store salt unavailable or changed)"
		}
	}
	return report, nil
}

func (s configSnapshot) selectedSecrets(entries []rpc.ConfigEntry) []string {
	var family string
	var graph, extract bool
	for _, item := range entries {
		switch item.Name {
		case "embedding.family":
			family = item.Value
		case "kg.auto":
			graph = item.Value == "true"
		case "kg.llm_extract":
			extract = item.Value == "true"
		}
	}
	var names []string
	for _, k := range s.keys {
		if k.value == "" {
			continue
		}
		switch k.name {
		case ollamaEndpointSecret:
			if family == "ollama" {
				names = append(names, "embedding.url.ollama")
			}
		case "key.anthropic":
			if graph && extract {
				names = append(names, k.name)
			}
		case "key.openai", "key.voyage":
			if k.name == "key."+family {
				names = append(names, k.name)
			}
		}
	}
	return names
}

const modeConflict = "the running daemon cannot confirm this project's GRAYMATTER_EMBEDDING choice. Close other clients, run `graymatter daemon stop`, and try again."

func compareConfig(local, remote []rpc.ConfigEntry, started string, supported bool) ConfigReport {
	return compareWithSaltStatus(local, remote, started, supported, false)
}

func compareWithSaltStatus(local, remote []rpc.ConfigEntry, started string, supported, diagnosticWithoutSalt bool) ConfigReport {
	var report ConfigReport
	if !supported {
		for _, want := range local {
			if want.Name == "embedding.mode" && (want.Source == "env" || want.Source == "flag") {
				report.Detail = "daemon does not report embedding.mode"
				report.Conflict = &ConfigError{Message: modeConflict}
				break
			}
		}
		return report
	}
	if started == "" || ProjectID(started) != started {
		started = "unknown"
	}
	report.Detail = "daemon started by " + started
	byName := make(map[string]rpc.ConfigEntry)
	for _, item := range remote {
		switch item.Source {
		case "env", "default", "store", "flag":
			byName[item.Name] = item
		}
	}
	family := byName["embedding.family"].Value
	graph := byName["kg.auto"].Value == "true"
	extract := graph && byName["kg.llm_extract"].Value == "true"
	for _, want := range local {
		if want.Source != "env" && want.Source != "flag" {
			continue
		}
		got, ok := byName[want.Name]
		if want.Name == "embedding.mode" {
			// Even an explicit auto requires a verified mode. Auto does not
			// select a family, and an unavailable provider may have none yet.
			switch {
			case !ok || got.Class != "identity" || got.Value == "":
				report.Detail += " · embedding.mode unavailable"
				report.Conflict = &ConfigError{Message: modeConflict}
			case got.Value != want.Value || (want.Value != "auto" && family != "" && family != want.Value):
				report.Detail += " · embedding.mode or family differs"
				report.Conflict = &ConfigError{Message: modeConflict}
			default:
				report.Detail += fmt.Sprintf(" · embedding.mode (client %s, daemon %s) same", want.Source, got.Source)
			}
			continue
		}
		if !ok || got.Class != want.Class {
			continue
		}
		extraction := false
		label := want.Name
		switch want.Name {
		case "embedding.model." + family:
			if family == "ollama" {
				got.Value = ollamaTag(got.Value)
			}
			label = "embedding model"
		case "embedding.url." + family:
			label = "embedding endpoint"
			if diagnosticWithoutSalt && family == "ollama" && want.Value == "" && got.Value == "" {
				report.Unverified = true
				report.Detail += " · cannot verify the embedding endpoint (store salt unavailable or changed)"
				continue
			}
		case "key.openai", "key.voyage":
			if want.Name != "key."+family {
				continue
			}
		case "url.anthropic", "key.anthropic":
			if !extract {
				continue
			}
			extraction = true
		case "kg.llm_extract":
			if !graph {
				continue
			}
		case "recall.usage_alias_affinity":
			if byName["recall.usage_alias"].Value != "true" {
				continue
			}
		case "kg.auto", "recall.candidate_retrieval", "recall.stem_keywords", "recall.usage_alias":
		default:
			continue
		}
		status := "same"
		same := want.Value == got.Value
		if strings.Contains(want.Name, "url.") && want.Value == "" {
			same = want.Name == "embedding.url.ollama" && got.Value == "" &&
				samePrivateEndpoint(local, byName[ollamaEndpointSecret])
		}
		if !same {
			status = "different"
			var warning string
			switch want.Class {
			case "identity":
				if report.Conflict == nil {
					report.Conflict = &ConfigError{fmt.Sprintf("this project selects a different %s from the running daemon (started by %s). Stop the daemon and try again.", label, started)}
				}
			case "secret":
				name := map[string]string{"key.openai": "OpenAI", "key.voyage": "Voyage", "key.anthropic": "Anthropic"}[want.Name]
				if got.Value == "" {
					status = "missing on daemon"
					warning = fmt.Sprintf("the running daemon has no %s key (started by %s). This project supplies one.", name, started)
				} else {
					warning = fmt.Sprintf("this project's %s key differs from the running daemon's key (started by %s). The daemon keeps its own key.", name, started)
				}
			case "setting":
				// Different thresholds can produce the same warning after a
				// reconnect. Only include a validated public number.
				if want.Name == "recall.usage_alias_affinity" {
					if n, err := strconv.Atoi(got.Value); err == nil {
						label += fmt.Sprintf(" (daemon threshold %d)", n)
					}
				}
				warning = fmt.Sprintf("this project and the running daemon use different settings for %s (started by %s).", label, started)
			}
			if warning != "" {
				if extraction {
					report.Extraction = append(report.Extraction, warning)
				} else {
					report.Warnings = append(report.Warnings, warning)
				}
			}
		}
		report.Detail += fmt.Sprintf(" · %s (client %s, daemon %s) %s", want.Name, want.Source, got.Source, status)
	}
	return report
}

// Empty public endpoints alone never establish identity. Both peers must
// have supplied a fingerprint from the same generation of the store salt.
func samePrivateEndpoint(local []rpc.ConfigEntry, remote rpc.ConfigEntry) bool {
	if remote.Class != "secret" || remote.Value == "" {
		return false
	}
	for _, item := range local {
		if item.Name == ollamaEndpointSecret && item.Class == "secret" {
			return item.Value == remote.Value
		}
	}
	return false
}
