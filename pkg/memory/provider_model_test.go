package memory

import (
	"context"
	"testing"

	"github.com/angelnicolasc/graymatter/pkg/embedding"
)

func TestModelWarningKeepsUsingVectorsUntilConversionFinishes(t *testing.T) {
	f, dir := newFamilyFixture(t), t.TempDir()
	f.cfg.OllamaModel = "nomic-embed-text"
	s := openFamilyStore(t, f.config(dir, embedding.ModeAuto))
	if familyRecord(t, s).model != "" {
		t.Fatal("opening a store recorded a model before any embedding write")
	}
	seedFamilyFacts(t, s)
	want := familyRecord(t, s).model
	if want != "ollama:nomic-embed-text" {
		t.Fatal("the first embedding did not establish the model")
	}
	_ = s.Close()
	f.cfg.OllamaModel = "nomic-embed-text:latest"
	s = openFamilyStore(t, f.config(dir, embedding.ModeAuto))
	if _, warning := recallFallback(t, s, "sample", "shipping", RecallOptions{}); warning != "" {
		t.Fatal("equivalent model tags produced a warning")
	}
	_ = s.Close()
	f.cfg.OllamaModel = "another-model"
	for _, readOnly := range []bool{true, false} {
		cfg := f.config(dir, embedding.ModeAuto)
		cfg.ReadOnly = readOnly
		s = openFamilyStore(t, cfg)
		before := f.localCalls.Load()
		res, warning := recallFallback(t, s, "sample", "shipping", RecallOptions{})
		ranked := false
		for _, r := range res.Receipts {
			ranked = ranked || r.Ranks.VectorRank > 0
		}
		if !ranked || warning != vectorModelMismatch || f.localCalls.Load() <= before {
			t.Fatal("a model change must warn and still use the provider")
		}
		if !readOnly {
			if err := s.Put(context.Background(), "sample", "Fresh dispatch instructions."); err != nil {
				t.Fatal(err)
			}
			if _, warning := recallFallback(t, s, "sample", "shipping", RecallOptions{}); warning != vectorModelMismatch {
				t.Fatal("writing one new vector hid the model change")
			}
		}
		if familyRecord(t, s).model != want {
			t.Fatal("a partial model change replaced the recorded model")
		}
		_ = s.Close()
	}
	f.failAt.Store(3)
	s = openFamilyStore(t, f.config(dir, embedding.ModeVoyage))
	if familyRecord(t, s).model != want || s.PendingVectorCount() == 0 {
		t.Fatal("a partial conversion replaced the recorded model")
	}
	s.reconcileVectors()
	if s.PendingVectorCount() != 0 || familyRecord(t, s).model != s.activeModel() || s.differentModel() {
		t.Fatal("completed conversion left the prior model registered")
	}
}

func TestPreviewNeverEstablishesModelIdentity(t *testing.T) {
	f, dir := newFamilyFixture(t), t.TempDir()
	s := openFamilyStore(t, f.config(dir, embedding.ModeKeyword))
	if err := s.Put(context.Background(), "sample", "Shipping instructions."); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	s = openFamilyStore(t, f.config(dir, embedding.ModeAuto))
	before := familyRecord(t, s)
	if _, err := s.RecallPreview(context.Background(), "sample", "shipping", 3); err != nil {
		t.Fatal(err)
	}
	if before.model != "" || before.family != "" || familyRecord(t, s) != before {
		t.Fatal("preview established provider identity")
	}
}
