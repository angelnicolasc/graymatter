package memory

import (
	"context"
	"slices"
	"testing"
)

// The plain recalls and the hook recall return the token that
// RecallWithOptions puts in Retrieval, with the facts of the plain calls.
func TestPlainRecallsReportVectorFallback(t *testing.T) {
	s := openNativeTestStore(t, t.TempDir(), 4, nil)
	defer s.Close()
	seedNativeFacts(t, s, "lengths", 3)
	seedNativeFacts(t, s, SharedAgentID, 2)
	ctx := context.Background()
	sorted := func(facts []string) []string {
		out := slices.Clone(facts)
		slices.Sort(out)
		return out
	}

	for _, tc := range []struct {
		dims int
		want string
	}{{6, vectorIndexIncomplete}, {4, ""}} {
		s.embedder = lengthEmbedder{tc.dims}

		facts, feedback, token, err := s.RecallDetailedVectorFallback(ctx, "lengths", "native", 8)
		plain, plainFeedback, plainErr := s.RecallDetailed(ctx, "lengths", "native", 8)
		if err != nil || plainErr != nil || token != tc.want || len(facts) == 0 ||
			!slices.Equal(sorted(facts), sorted(plain)) || feedback != plainFeedback {
			t.Fatalf("dims %d detailed: %v %q %q %v; plain %v %q %v", tc.dims, facts, feedback, token, err, plain, plainFeedback, plainErr)
		}

		shared, token, err := s.RecallSharedVectorFallback(ctx, "native", 8)
		plainShared, plainErr := s.RecallShared(ctx, "native", 8)
		if err != nil || plainErr != nil || token != tc.want || len(shared) == 0 || !slices.Equal(sorted(shared), sorted(plainShared)) {
			t.Fatalf("dims %d shared: %v %q %v; plain %v %v", tc.dims, shared, token, err, plainShared, plainErr)
		}

		all, token, err := s.RecallAllVectorFallback(ctx, "lengths", "native", 8)
		plainAll, plainErr := s.RecallAll(ctx, "lengths", "native", 8)
		if err != nil || plainErr != nil || token != tc.want || len(all) == 0 || !slices.Equal(sorted(all), sorted(plainAll)) {
			t.Fatalf("dims %d all: %v %q %v; plain %v %v", tc.dims, all, token, err, plainAll, plainErr)
		}

		hook, token, err := s.RecallForHooksDetailed(ctx, "lengths", "native", 8, RecallOptions{})
		plainHook, plainErr := s.RecallForHooks(ctx, "lengths", "native", 8)
		if err != nil || plainErr != nil || token != tc.want || len(hook) == 0 || !slices.Equal(sorted(hook), sorted(plainHook)) {
			t.Fatalf("dims %d hook: %v %q %v; plain %v %v", tc.dims, hook, token, err, plainHook, plainErr)
		}
	}
}

// RecallAll keeps the token of the degraded namespace when the other
// one is clean, and the more severe of two tokens.
func TestRecallAllVectorFallbackTakesTheMoreSevereNamespace(t *testing.T) {
	s := openNativeTestStore(t, t.TempDir(), 4, nil)
	defer s.Close()
	seedNativeFacts(t, s, "agent", 3)
	s.embedder = lengthEmbedder{6}
	seedNativeFacts(t, s, SharedAgentID, 2)
	ctx := context.Background()
	if _, token, err := s.RecallAllVectorFallback(ctx, "agent", "native", 8); err != nil || token != vectorIndexIncomplete {
		t.Fatalf("clean shared namespace: token = %q, %v; want %q", token, err, vectorIndexIncomplete)
	}
	s.vectors = failingQueryBackend{s.vectors}
	if _, token, err := s.RecallAllVectorFallback(ctx, "agent", "native", 8); err != nil || token != vectorIndexUnavailable {
		t.Fatalf("failing shared query: token = %q, %v; want %q", token, err, vectorIndexUnavailable)
	}
}
