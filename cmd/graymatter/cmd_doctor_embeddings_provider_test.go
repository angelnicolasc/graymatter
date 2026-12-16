package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/angelnicolasc/graymatter/pkg/memory"
)

func TestDoctorEmbeddingsExplainsProviderSelection(t *testing.T) {
	for _, tc := range []struct {
		state, family, origin, detail, hint, status string
	}{
		{"unknown_family", "", "", "no known provider family", "GRAYMATTER_EMBEDDING", "warn"},
		{"dimension_mismatch", "ollama", "explicit", "dimension", "GRAYMATTER_EMBEDDING", "warn"},
		{"not_configured", "openai", "store", "not configured", "GRAYMATTER_EMBEDDING", "warn"},
		{"unreachable", "ollama", "historical", "did not respond", "GRAYMATTER_EMBEDDING", "warn"},
		{"adopted", "openai", "fallback", "fallback", "GRAYMATTER_EMBEDDING=ollama", "info"},
		{"adopted", "ollama", "historical", "embed_dims", "", "ok"},
	} {
		t.Run(tc.state+"/"+tc.origin, func(t *testing.T) {
			provider := "unavailable"
			if tc.state == "adopted" {
				provider = tc.family
			}
			d := &fakeEmbeddingsDaemon{health: memory.InspectionHealth{
				Provider: provider,
				Embedding: memory.EmbeddingHealth{
					GuardState: tc.state, ProviderFamily: tc.family, FamilyOrigin: tc.origin,
					EmbedDims: 768, VectorIndex: &memory.VectorIndexHealth{State: "built"},
				},
				Coverage: &memory.EmbeddingCoverage{EligibleFacts: 1, FactsWithVector: 1},
			}}
			withEmbeddingsDaemon(t, d)
			rep := runEmbeddingsDoctorJSON(t, t.TempDir())
			f := finding2(t, rep, "embedding-provider")
			if !d.closed || rep.Source != "daemon" || rep.Provider != provider || rep.ProviderFamily != tc.family ||
				rep.FamilyOrigin != tc.origin || rep.GuardState != tc.state || rep.Verdict != tc.status ||
				f.Status != tc.status || !strings.Contains(f.Detail, tc.detail) || !strings.Contains(f.Hint, tc.hint) {
				t.Fatalf("provider selection = %+v, finding = %+v", rep, f)
			}
		})
	}
}

func TestDoctorEmbeddingsSeparatesModelAndProviderHealth(t *testing.T) {
	h := memory.InspectionHealth{
		Provider: "ollama",
		Embedding: memory.EmbeddingHealth{
			GuardState: "adopted", ProviderFamily: "ollama",
			RegisteredModel: "sample:latest", ActiveModel: "other:latest",
		},
	}
	rep := embeddingsReportFromHealth(h, "daemon", nil)
	f := finding2(t, rep, "embedding-model")
	if f.Status != "warn" || !strings.Contains(f.Detail, "vector_model_mismatch") ||
		!strings.Contains(f.Detail, "sample:latest") || !strings.Contains(f.Detail, "other:latest") ||
		finding2(t, rep, "embedding-provider").Status != "ok" {
		t.Fatalf("model warning = %+v", rep)
	}
	h.Embedding.ActiveModel = h.Embedding.RegisteredModel
	f = finding2(t, embeddingsReportFromHealth(h, "daemon", nil), "embedding-model")
	if f.Status != "ok" || strings.Count(f.Detail, "sample:latest") != 1 {
		t.Fatalf("matching model = %+v", f)
	}
}

func TestDoctorEmbeddingsSeparatesLifetimeCountsFromLiveCoverage(t *testing.T) {
	d := &fakeEmbeddingsDaemon{health: memory.InspectionHealth{
		Provider: "keyword",
		Embedding: memory.EmbeddingHealth{
			GuardState: "keyword", KeywordWrites: 12, VectorIndex: &memory.VectorIndexHealth{State: "built"},
		},
		Coverage: &memory.EmbeddingCoverage{
			EligibleFacts: 3, UnembeddedByNamespace: map[string]int{"west": 1, "east": 2},
		},
	}}
	withEmbeddingsDaemon(t, d)
	dir := t.TempDir()
	rep := runEmbeddingsDoctorJSON(t, dir)
	if rep.Verdict != "info" || rep.KeywordWrites != 12 || rep.DegradedFacts != 0 ||
		rep.UnembeddedFacts != 3 || rep.UnembeddedByNamespace["east"] != 2 ||
		finding2(t, rep, "keyword-writes").Status != "info" || finding2(t, rep, "embed-degradation").Status != "ok" {
		t.Fatalf("automatic keyword report = %+v", rep)
	}
	var output bytes.Buffer
	renderEmbeddings(&output, rep)
	if !strings.Contains(output.String(), `"east" (2), "west" (1)`) || !strings.Contains(output.String(), "12 lifetime write(s)") {
		t.Fatalf("missing or unordered coverage: %s", output.String())
	}
	if again := runEmbeddingsDoctorJSON(t, dir); !sameReport(t, rep, again) {
		t.Fatal("report changed on repeated reads")
	}

	d.health.Provider = "ollama"
	d.health.Embedding.GuardState = "adopted"
	d.health.Embedding.ProviderFamily = "ollama"
	d.health.Embedding.VectorSearchDegraded = true
	d.health.Embedding.DegradedFacts = 1
	rep = runEmbeddingsDoctorJSON(t, dir)
	f := finding2(t, rep, "unembedded-facts")
	if rep.Verdict != "warn" || f.Status != "warn" || !strings.Contains(f.Hint, "vector_index_unembedded") ||
		rep.UnembeddedFacts != 3 || rep.DegradedFacts != 1 || rep.KeywordWrites != 12 ||
		finding2(t, rep, "keyword-writes").Status != "info" {
		t.Fatalf("report after provider recovery = %+v", rep)
	}
	for _, f := range rep.Findings {
		if strings.Contains(f.Hint, "_API_KEY") {
			t.Fatalf("unexpected credential advice: %+v", f)
		}
	}
}

func TestDoctorEmbeddingsOfflineIgnoresStaleDimensions(t *testing.T) {
	h := memory.InspectionHealth{
		Provider: "offline",
		Embedding: memory.EmbeddingHealth{
			GuardState: "offline", ProviderFamily: "voyage", FamilyOrigin: "historical", EmbedDims: 1024,
		},
		Coverage: &memory.EmbeddingCoverage{EligibleFacts: 1},
	}
	rep := embeddingsReportFromHealth(h, "store", nil)
	if rep.ProviderFamily != "" || rep.FamilyOrigin != "" || rep.EmbedDims != 1024 || rep.GuardState != "offline" {
		t.Fatalf("stale dimension presented as provider evidence: %+v", rep)
	}
	h.Coverage.FactsWithVector = 1
	rep = embeddingsReportFromHealth(h, "store", nil)
	f := finding2(t, rep, "embedding-provider")
	if rep.ProviderFamily != "voyage" || rep.FamilyOrigin != "historical" || !strings.Contains(f.Detail, "embed_dims") ||
		!strings.Contains(f.Detail, "active provider is unknown") {
		t.Fatalf("historical routing hint = %+v", rep)
	}
}

func TestDoctorEmbeddingsOlderDaemonDoesNotImplyAdoption(t *testing.T) {
	h := memory.InspectionHealth{Provider: "ollama", Coverage: &memory.EmbeddingCoverage{EligibleFacts: 3, FactsWithVector: 1}}
	rep := embeddingsReportFromHealth(h, "daemon", nil)
	if rep.GuardState != "" || rep.ProviderFamily != "" || rep.UnembeddedFacts != 2 ||
		len(rep.UnembeddedByNamespace) != 0 || strings.Contains(finding2(t, rep, "embedding-provider").Detail, "adopted") {
		t.Fatalf("invented provider or coverage information: %+v", rep)
	}
}
