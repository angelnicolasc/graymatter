package memory

import (
	"context"
	"testing"

	"github.com/angelnicolasc/graymatter/pkg/embedding"
)

func TestInspectionReportsAdoptionWithoutProbing(t *testing.T) {
	ctx := context.Background()
	f, dir := newFamilyFixture(t), t.TempDir()
	s := openFamilyStore(t, f.config(dir, embedding.ModeAuto))
	seedFamilyFacts(t, s)
	_ = s.Close()
	f.online.Store(false)
	s = openFamilyStore(t, f.config(dir, embedding.ModeAuto))
	probes, local, cloud := f.probes.Load(), f.localCalls.Load(), f.cloudCalls.Load()
	h, err := s.InspectHealthCoverage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if h.Provider != "unavailable" || h.ProviderConfigured || h.ProviderReachability != "not probed" ||
		h.Embedding.ProviderFamily != "ollama" || h.Embedding.GuardState != "unreachable" {
		t.Fatalf("unreachable provider reported as active: %+v", h)
	}
	if probes != f.probes.Load() || local != f.localCalls.Load() || cloud != f.cloudCalls.Load() {
		t.Fatal("inspection contacted an embedding provider")
	}
	f.online.Store(true)
	if err := s.retryAutomatic(ctx, s.embedder.(*embedding.Automatic)); err != nil {
		t.Fatal(err)
	}
	h, err = s.InspectHealth(ctx)
	if err != nil || !h.ProviderConfigured || h.Provider != s.embedder.Name() || h.ProviderReachability != "not probed" ||
		h.Embedding.GuardState != "adopted" || h.Embedding.ProviderFamily != "ollama" || h.Coverage != nil {
		t.Fatalf("provider after recovery = %+v, %v", h, err)
	}
}

func TestInspectionPreservesFallbackOrigin(t *testing.T) {
	f, dir := newFamilyFixture(t), t.TempDir()
	f.online.Store(false)
	s := openFamilyStore(t, f.config(dir, embedding.ModeAuto))
	seedFamilyFacts(t, s)
	_ = s.Close()
	f.online.Store(true)
	s = openFamilyStore(t, f.config(dir, embedding.ModeAuto))
	h, err := s.InspectHealthCoverage(context.Background())
	if err != nil || h.Embedding.GuardState != "adopted" || h.Embedding.ProviderFamily != "openai" ||
		h.Embedding.FamilyOrigin != "fallback" || h.Provider != s.embedder.Name() {
		t.Fatalf("fallback after reopening = %+v, %v", h, err)
	}
}

func TestInspectionSeparatesKeywordWritesFromMissingVectors(t *testing.T) {
	ctx := context.Background()
	f := newFamilyFixture(t)
	f.online.Store(false)
	f.cfg.OpenAIAPIKey, f.cfg.VoyageAPIKey = "", ""
	s := openFamilyStore(t, f.config(t.TempDir(), embedding.ModeAuto))
	if err := s.Put(ctx, "one", "A shipping route."); err != nil {
		t.Fatal(err)
	}
	h, err := s.InspectHealthCoverage(ctx)
	if err != nil || h.Provider != "keyword" || h.ProviderConfigured || h.Embedding.GuardState != "keyword" ||
		h.Embedding.KeywordWrites != 1 || h.Embedding.DegradedFacts != 0 || h.Embedding.VectorSearchDegraded ||
		h.Coverage == nil || h.Coverage.UnembeddedByNamespace["one"] != 1 {
		t.Fatalf("automatic keyword selection = %+v, %v", h, err)
	}
	f.online.Store(true)
	if err := s.retryAutomatic(ctx, s.embedder.(*embedding.Automatic)); err != nil {
		t.Fatal(err)
	}
	h, err = s.InspectHealthCoverage(ctx)
	if err != nil || h.Embedding.GuardState != "adopted" || h.Embedding.KeywordWrites != 1 ||
		!h.Embedding.VectorSearchDegraded || h.Embedding.DegradedFacts != 0 ||
		h.Coverage == nil || h.Coverage.UnembeddedByNamespace["one"] != 1 {
		t.Fatalf("missing vectors after recovery = %+v, %v", h, err)
	}
}
