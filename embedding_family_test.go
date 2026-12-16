package graymatter

import (
	"testing"

	"github.com/angelnicolasc/graymatter/pkg/embedding"
)

func TestEmbeddingFamilyUsesActiveProvider(t *testing.T) {
	// An external provider can reuse a built-in provider's display name.
	type customProvider struct{ *embedding.OllamaProvider }
	for _, tc := range []struct {
		provider embedding.Provider
		want     string
	}{
		{&embedding.OllamaProvider{}, "ollama"},
		{&embedding.OpenAIProvider{}, "openai"},
		{&embedding.VoyageProvider{}, "voyage"},
		{&embedding.KeywordProvider{}, "keyword"},
		{customProvider{&embedding.OllamaProvider{}}, ""},
		{nil, ""},
	} {
		m := &Memory{embedder: tc.provider, cfg: Config{OpenAIModel: "configured-model"}}
		if got := m.EmbeddingFamily(); got != tc.want {
			t.Errorf("family of %T = %q, want %q", tc.provider, got, tc.want)
		}
	}
}
