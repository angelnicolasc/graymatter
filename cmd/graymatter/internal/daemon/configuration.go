package daemon

import (
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"

	graymatter "github.com/angelnicolasc/graymatter"
	"github.com/angelnicolasc/graymatter/internal/providerurl"
	"github.com/angelnicolasc/graymatter/pkg/memory/rpc"
)

// Keep startup choices separate from the active family and store salt.
// Both can change while a daemon is running.
type configSnapshot struct {
	public []rpc.ConfigEntry
	keys   []configKey
}

type configKey struct{ name, value string }

const ollamaEndpointSecret = "secret.ollama_endpoint"

func (s configSnapshot) entries(salt configSalt, valid bool) []rpc.ConfigEntry {
	out := append([]rpc.ConfigEntry(nil), s.public...)
	if valid {
		for _, k := range s.keys {
			out = append(out, rpc.ConfigEntry{
				Name: k.name, Class: "secret", Value: salt.fingerprint(k.value), Source: source(k.value != ""),
			})
		}
	}
	return out
}

func captureDaemonConfig(cfg graymatter.Config, family func() string, kgAuto bool, kgSource string) func() []rpc.ConfigEntry {
	snapshot := snapshotConfig(cfg, "", kgAuto, kgSource)
	_, _ = ensureConfigSalt(cfg.DataDir)
	return func() []rpc.ConfigEntry {
		salt, err := readConfigSalt(cfg.DataDir)
		active := family()
		visible := snapshot
		if n := len(visible.keys); active != "ollama" && n > 0 && visible.keys[n-1].name == ollamaEndpointSecret {
			visible.keys = visible.keys[:n-1]
		}
		entries := visible.entries(salt, err == nil)
		// Automatic selection can adopt a provider after startup. Read its
		// current family without changing the startup mode or its origin.
		if active != "" {
			entries = append(entries, rpc.ConfigEntry{Name: "embedding.family", Class: "identity", Value: active, Source: "default"})
		}
		return entries
	}
}

func source(selected bool) string {
	if selected {
		return "env"
	}
	return "default"
}

func switchSource(name string) string {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "0", "true", "false", "yes", "no", "on", "off":
		return "env"
	}
	return "default"
}

func ollamaTag(model string) string {
	return strings.TrimSuffix(model, ":latest")
}

// Cloud providers append paths to a parsed directory URL. Ollama appends
// directly to the supplied base, so preserve its exact path.
func configEndpoint(provider, raw string) string {
	var u *url.URL
	var err error
	if provider == "ollama" {
		// Even an empty query or fragment changes where Ollama appends its route.
		if strings.ContainsAny(raw, "?#") {
			return ""
		}
		u, err = url.Parse(raw)
	} else {
		u, err = providerurl.Parse(provider, raw)
	}
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		(u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	host, port, reason := providerurl.Authority(u.Scheme, u.Host)
	if reason != "" {
		return ""
	}
	if ip, err := netip.ParseAddr(host); err == nil && ip.Is6() {
		u.Host = "[" + ip.String() + "]"
	} else {
		u.Host = strings.Map(func(r rune) rune {
			if r >= 'A' && r <= 'Z' {
				return r + 'a' - 'A'
			}
			return r
		}, host)
	}
	if (u.Scheme == "https" && port != 443) || (u.Scheme == "http" && port != 80) {
		u.Host += ":" + strconv.Itoa(int(port))
	}
	return u.String()
}

func snapshotConfig(cfg graymatter.Config, family string, auto bool, kgSource string) configSnapshot {
	var s configSnapshot
	add := func(name, class, value, origin string) {
		s.public = append(s.public, rpc.ConfigEntry{Name: name, Class: class, Value: value, Source: origin})
	}
	env := func(key string) string { return source(os.Getenv(key) != "") }
	add("embedding.mode", "identity", cfg.EmbeddingChoice(), source(cfg.EmbeddingSelected()))
	if family != "" {
		add("embedding.family", "identity", family, "default")
	}
	add("embedding.model.ollama", "identity", ollamaTag(cfg.OllamaModel), env("GRAYMATTER_OLLAMA_MODEL"))
	add("embedding.model.openai", "identity", cfg.OpenAIModel, env("GRAYMATTER_OPENAI_MODEL"))
	ollamaEndpoint := configEndpoint("ollama", cfg.OllamaURL)
	add("embedding.url.ollama", "identity", ollamaEndpoint, env("GRAYMATTER_OLLAMA_URL"))
	add("embedding.url.openai", "identity", configEndpoint("openai", cfg.OpenAIBaseURL), env(providerurl.OpenAIEnv))
	add("embedding.url.voyage", "identity", configEndpoint("voyage", cfg.VoyageBaseURL), env(providerurl.VoyageEnv))
	add("consolidate.llm", "setting", cfg.ConsolidateLLM, source(cfg.AnthropicAPIKey != ""))
	add("consolidate.model.ollama", "setting", ollamaTag(cfg.OllamaConsolidateModel), env("GRAYMATTER_OLLAMA_CONSOLIDATE_MODEL"))
	add("url.anthropic", "setting", configEndpoint("anthropic", cfg.AnthropicBaseURL), env(providerurl.AnthropicEnv))
	add("kg.auto", "setting", strconv.FormatBool(auto), kgSource)
	extract := os.Getenv("GRAYMATTER_KG_LLM_EXTRACT")
	add("kg.llm_extract", "setting", strconv.FormatBool(extract == "1"), source(extract == "1" || extract == "0"))
	add("recall.candidate_retrieval", "setting", strconv.FormatBool(cfg.CandidateRetrieval), switchSource("GRAYMATTER_CANDIDATE_RETRIEVAL"))
	add("recall.stem_keywords", "setting", strconv.FormatBool(cfg.StemKeywords), switchSource("GRAYMATTER_STEM_KEYWORDS"))
	add("recall.usage_alias", "setting", strconv.FormatBool(cfg.UsageAliasLearning), switchSource("GRAYMATTER_USAGE_ALIAS"))
	affinity := cfg.UsageAliasAffinityMin
	if affinity == 0 {
		affinity = 3
	} else if affinity < 0 {
		affinity = -1
	}
	_, err := strconv.Atoi(strings.TrimSpace(os.Getenv("GRAYMATTER_USAGE_ALIAS_AFFINITY")))
	add("recall.usage_alias_affinity", "setting", strconv.Itoa(affinity), source(err == nil))
	s.keys = []configKey{
		{"key.openai", cfg.OpenAIAPIKey},
		{"key.voyage", cfg.VoyageAPIKey},
		{"key.anthropic", cfg.AnthropicAPIKey},
	}
	// Keep endpoint mismatches in the identity class. When no public form
	// is safe, compare the exact input through a separate, domain-separated
	// secret in the ping. Never put the raw URL in a public entry.
	if ollamaEndpoint == "" && cfg.OllamaURL != "" && (family == "" || family == "ollama") {
		s.keys = append(s.keys, configKey{ollamaEndpointSecret, "embedding.url.ollama\x00" + cfg.OllamaURL})
	}
	return s
}
