package graymatter

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultConfigCapturesEmbeddingChoice(t *testing.T) {
	t.Setenv("GRAYMATTER_EMBEDDING", "")
	if err := os.Unsetenv("GRAYMATTER_EMBEDDING"); err != nil {
		t.Fatal(err)
	}
	defaults := DefaultConfig()
	if defaults.EmbeddingSelected() || defaults.EmbeddingChoice() != "auto" || defaults.ValidateEmbedding() != nil {
		t.Fatal("unset selection must retain implicit automatic mode")
	}
	t.Setenv("OPENAI_API_KEY", "example")
	t.Setenv("VOYAGE_API_KEY", "example")
	for _, tc := range []struct {
		name string
		mode EmbeddingMode
	}{
		{"auto", EmbeddingAuto},
		{"ollama", EmbeddingOllama},
		{"openai", EmbeddingOpenAI},
		{"voyage", EmbeddingVoyage},
		{"keyword", EmbeddingKeyword},
	} {
		t.Setenv("GRAYMATTER_EMBEDDING", tc.name)
		cfg := DefaultConfig()
		t.Setenv("GRAYMATTER_EMBEDDING", "changed")
		if !cfg.EmbeddingSelected() || cfg.EmbeddingMode != tc.mode || cfg.EmbeddingChoice() != tc.name {
			t.Errorf("selection %q was not captured", tc.name)
		}
		if err := cfg.ValidateEmbedding(); err != nil {
			t.Errorf("choice %q failed validation: %v", tc.name, err)
		}
	}
}

func TestBlankEmbeddingChoiceUsesDefault(t *testing.T) {
	for _, value := range []string{"", "   ", "\t "} {
		t.Setenv("GRAYMATTER_EMBEDDING", value)
		cfg := DefaultConfig()
		if err := cfg.ValidateEmbedding(); err != nil {
			t.Errorf("blank choice %q failed validation: %v", value, err)
		}
		if cfg.EmbeddingSelected() || cfg.EmbeddingMode != EmbeddingAuto || cfg.EmbeddingChoice() != "auto" {
			t.Errorf("blank choice %q did not retain implicit automatic mode", value)
		}
	}
}

func TestInvalidEmbeddingChoiceFailsBeforeOpen(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("VOYAGE_API_KEY", "")
	for _, tc := range []struct{ choice, required string }{
		{"anthropic", "GRAYMATTER_EMBEDDING"},
		{"unknown-value", "GRAYMATTER_EMBEDDING"},
		{" openai", "GRAYMATTER_EMBEDDING"},
		{"openai", "OPENAI_API_KEY"},
		{"voyage", "VOYAGE_API_KEY"},
	} {
		t.Setenv("GRAYMATTER_EMBEDDING", tc.choice)
		cfg := DefaultConfig()
		t.Setenv("GRAYMATTER_EMBEDDING", "auto")
		dir := filepath.Join(t.TempDir(), "unopened")
		cfg.DataDir = dir
		if !cfg.EmbeddingSelected() || cfg.ValidateEmbedding() == nil {
			t.Fatalf("invalid choice %q accepted", tc.choice)
		}
		m, err := NewWithConfig(cfg)
		if m != nil {
			_ = m.Close()
			t.Fatal("an invalid choice opened the store")
		}
		if err == nil || !strings.Contains(err.Error(), tc.required) || strings.Contains(err.Error(), "unknown-value") {
			t.Errorf("expected a diagnostic naming %s without echoing invalid input", tc.required)
		}
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Error("invalid configuration touched the store directory")
		}
	}
}

func TestEmbeddingLibraryModesWithoutEnvironmentChoice(t *testing.T) {
	t.Setenv("GRAYMATTER_EMBEDDING", "unknown-value")
	for _, mode := range []EmbeddingMode{EmbeddingOpenAI, EmbeddingVoyage, EmbeddingAnthropic} {
		cfg := Config{EmbeddingMode: mode}
		if cfg.EmbeddingSelected() || cfg.ValidateEmbedding() != nil {
			t.Fatalf("programmatic mode %d inherited a later environment choice", mode)
		}
	}
}

func TestLibraryModesPreserveFallback(t *testing.T) {
	t.Setenv("GRAYMATTER_EMBEDDING", "invalid")
	for _, mode := range []EmbeddingMode{EmbeddingOpenAI, EmbeddingVoyage, EmbeddingAnthropic, EmbeddingKeyword} {
		m, err := NewWithConfig(Config{DataDir: t.TempDir(), EmbeddingMode: mode})
		if err != nil {
			t.Fatal(err)
		}
		if got := m.EmbeddingFamily(); got != "keyword" {
			t.Errorf("mode %d: got %q, want keyword", mode, got)
		}
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
