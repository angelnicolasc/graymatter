package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/angelnicolasc/graymatter/pkg/memory"
)

func TestRecallAndHooksKeepMissingEmbeddingsInMetadata(t *testing.T) {
	const gap = "vector_index_unembedded"
	const mixed = "vector_index_incomplete"
	facts := map[string][]string{"agent": {"project instructions"}, memory.SharedAgentID: {"shared instructions"}}
	for _, shared := range []string{"", gap, mixed} {
		store := &hookFallbackStub{facts: facts, tokens: map[string]string{"agent": gap, memory.SharedAgentID: shared}}
		block, err := hookRecallBlock(context.Background(), store, "agent", "instructions", 3, 3)
		if !strings.Contains(block, "project instructions") || !strings.Contains(block, "shared instructions") ||
			strings.Contains(block, gap) || strings.Contains(block, mixed) != (shared == mixed) || (err != nil) != (shared == mixed) {
			t.Fatalf("shared=%q block=%q err=%v", shared, block, err)
		}
		var stderr bytes.Buffer
		warnRecallVectorFallback(&stderr, memory.MoreSevereVectorFallback(gap, shared))
		if shared == mixed {
			if !strings.Contains(stderr.String(), mixed) || strings.Count(stderr.String(), "\n") != 1 {
				t.Fatalf("missing actionable warning: %q", stderr.String())
			}
		} else if stderr.Len() != 0 {
			t.Fatalf("unexpected warning: %q", stderr.String())
		}
	}
	policy := &memory.RetrievalMetadata{Policy: memory.ConfidencePolicy, VectorFallback: gap}
	out := captureStdout(t, func() { printRecallPolicy(policy) })
	if strings.Contains(out, gap) || !strings.Contains(out, memory.ConfidencePolicy) || policy.VectorFallback != gap {
		t.Fatalf("interactive rendering changed the policy or lost metadata: %q %+v", out, policy)
	}
}
