package rpc

import (
	"context"
	"testing"
)

func TestInspectKeywordIndexThroughDaemon(t *testing.T) {
	dir, _ := startServer(t, "")
	ctx := context.Background()
	c := dialT(t, dir)
	if err := c.Put(ctx, "one", "A shipping route."); err != nil {
		t.Fatal(err)
	}
	covered, err := c.InspectHealthCoverage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if index := covered.Embedding.VectorIndex; index == nil || index.State != "disabled" {
		t.Fatalf("keyword index = %+v", index)
	}
	if covered.Coverage == nil || covered.Coverage.UnembeddedByNamespace["one"] != 1 || covered.Embedding.KeywordWrites != 0 {
		t.Fatalf("coverage without an automatic provider = %+v", covered)
	}
}

func TestInspectHealthCoverageThroughDaemon(t *testing.T) {
	s, _, c, _ := inspectionEmbedderServer(t)
	ctx := context.Background()
	for _, text := range []string{"coverage fact one", "coverage fact two"} {
		if err := s.Put(ctx, "a", text); err != nil {
			t.Fatal(err)
		}
	}
	plain, err := c.InspectHealth(ctx)
	if err != nil || plain.Coverage != nil {
		t.Fatalf("plain health carried coverage: %+v %v", plain.Coverage, err)
	}
	if plain.Embedding.GuardState != "adopted" || plain.Embedding.ProviderFamily != "" || !plain.ProviderConfigured {
		t.Fatalf("external provider = %+v", plain)
	}
	covered, err := c.InspectHealthCoverage(ctx)
	if err != nil || covered.Coverage == nil || covered.Coverage.EligibleFacts != 2 {
		t.Fatalf("coverage: %+v %v", covered.Coverage, err)
	}
	if covered.Embedding.VectorIndex == nil || covered.Embedding.VectorIndex.State != "built" {
		t.Fatalf("daemon health lacks its index: %+v", covered.Embedding.VectorIndex)
	}
}
