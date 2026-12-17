package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/angelnicolasc/graymatter/pkg/memory"
	"github.com/spf13/cobra"
)

// hookFallbackStub answers the hook recall of each namespace with canned
// facts and a canned vector token.
type hookFallbackStub struct {
	cliStore
	facts  map[string][]string
	tokens map[string]string
}

func (s *hookFallbackStub) RecallForHooksDetailed(_ context.Context, namespace, _ string, _ int) ([]string, string, error) {
	return s.facts[namespace], s.tokens[namespace], nil
}

// The hook block gets one line only when vector search degraded,
// with the more severe token of its two namespaces, and the degrade error the
// caller writes to hooks.log names it.
func TestHookBlockNamesVectorDegradation(t *testing.T) {
	facts := map[string][]string{"a": {"agent fact"}, memory.SharedAgentID: {"shared fact"}}

	degraded := &hookFallbackStub{facts: facts, tokens: map[string]string{"a": "vector_index_incomplete", memory.SharedAgentID: "embedding_provider_unavailable"}}
	block, degrade := hookRecallBlock(context.Background(), degraded, "a", "q", 3, 3)
	if !strings.Contains(block, "agent fact") || !strings.Contains(block, "shared fact") ||
		strings.Count(block, "Semantic search was degraded") != 1 || !strings.Contains(block, "(embedding_provider_unavailable)") {
		t.Fatalf("degraded block: %q", block)
	}
	if degrade == nil || !strings.Contains(degrade.Error(), "vector search degraded (embedding_provider_unavailable)") {
		t.Fatalf("degrade receipt: %v", degrade)
	}

	clean := &hookFallbackStub{facts: facts}
	block, degrade = hookRecallBlock(context.Background(), clean, "a", "q", 3, 3)
	if strings.Contains(block, "Semantic search") || degrade != nil || !strings.Contains(block, "agent fact") {
		t.Fatalf("clean block: %q %v", block, degrade)
	}

	empty := &hookFallbackStub{tokens: map[string]string{"a": "vector_index_unavailable"}}
	if block, degrade := hookRecallBlock(context.Background(), empty, "a", "q", 3, 3); block != "" || degrade != nil {
		t.Fatalf("empty recall must inject nothing: %q %v", block, degrade)
	}
}

type lexicalSignalStore struct{ cliStore }

func (lexicalSignalStore) RecallForHooksDetailed(_ context.Context, ns, query string, k int) ([]string, string, error) {
	if ns == memory.SharedAgentID {
		return []string{"shared dispatch"}, "pending_vector_index", nil
	}
	if query == "native fallback" && k == 32 {
		return []string{"duplicate dispatch", "duplicate dispatch"}, "vector_index_incomplete", nil
	}
	return []string{"project dispatch"}, "embedding_provider_unavailable", nil
}

func TestLexicalHookPublishesSelectedRecallDegradation(t *testing.T) {
	for _, tc := range []struct{ query, effective string }{{"dispatch", "lexical"}, {"native fallback", "native"}} {
		block, receipt, err := hookRecallLexicalBlock(context.Background(), lexicalSignalStore{}, "agent", tc.query)
		if receipt.Project.Effective != tc.effective || !strings.Contains(block, "project dispatch") ||
			strings.Count(block, "Semantic search was degraded") != 1 || !strings.Contains(block, "(embedding_provider_unavailable)") ||
			err == nil || !strings.Contains(err.Error(), "vector search degraded (embedding_provider_unavailable)") {
			t.Fatalf("%s: receipt=%+v block=%q err=%v", tc.query, receipt, block, err)
		}
	}
}

type mixedRecallBatchStore struct {
	*fakeStore
	empty bool
}

func (s *mixedRecallBatchStore) BatchRecallScoped(_ context.Context, _ string, queries []string, _ int, _ bool, _ *memory.RecallOptions) ([]memory.BatchResult, error) {
	rows := []memory.BatchResult{
		{Query: "one", Facts: []string{"first"}, Retrieval: &memory.RetrievalMetadata{VectorFallback: "vector_index_incomplete"}},
		{Query: "two", Facts: []string{"second"}, Retrieval: &memory.RetrievalMetadata{VectorFallback: "embedding_provider_unavailable"}},
	}
	if queries[0] == "two" {
		rows[0], rows[1] = rows[1], rows[0]
	}
	if s.empty {
		for i := range rows {
			rows[i].Facts = nil
		}
	}
	return rows, nil
}

func TestRecallBatchJSONAndStderrUseMostSevereVectorFallback(t *testing.T) {
	previousReopen, previousNoDaemon, previousJSON := reopenStore, noDaemon, jsonOut
	t.Cleanup(func() { reopenStore, noDaemon, jsonOut = previousReopen, previousNoDaemon, previousJSON })
	t.Setenv("GRAYMATTER_NO_DAEMON", "")
	noDaemon, jsonOut = false, true
	reopenStore = func() (cliStore, error) { return &mixedRecallBatchStore{fakeStore: &fakeStore{}}, nil }
	zero := 0.0
	for _, queries := range [][]string{{"one", "two"}, {"two", "one"}} {
		first := "vector_index_incomplete"
		if queries[0] == "two" {
			first = "embedding_provider_unavailable"
		}
		for _, opts := range []memory.RecallOptions{{}, {ConfidenceWeight: &zero}} {
			cmd := &cobra.Command{}
			var stderr bytes.Buffer
			cmd.SetErr(&stderr)
			var err error
			raw := captureStdout(t, func() { err = runRecallBatch(cmd, "agent", queries, 5, recallSettings{options: opts}) })
			var payload struct {
				Retrieval *memory.RetrievalMetadata `json:"retrieval"`
				Rows      []struct {
					Retrieval *memory.RetrievalMetadata `json:"retrieval"`
				} `json:"per_query"`
			}
			if err != nil || json.Unmarshal([]byte(raw), &payload) != nil || payload.Retrieval == nil ||
				payload.Retrieval.VectorFallback != "embedding_provider_unavailable" ||
				strings.Count(stderr.String(), "\n") != 1 || !strings.Contains(stderr.String(), "("+payload.Retrieval.VectorFallback+")") {
				t.Fatalf("options=%+v batch=%s stderr=%q err=%v", opts, raw, stderr.String(), err)
			}
			if opts.Requested() && (len(payload.Rows) != 2 || payload.Rows[0].Retrieval == nil || payload.Rows[0].Retrieval.VectorFallback != first) {
				t.Fatalf("batch summary changed per-query metadata: %s", raw)
			}
		}
	}
	jsonOut = false
	reopenStore = func() (cliStore, error) { return &mixedRecallBatchStore{fakeStore: &fakeStore{}, empty: true}, nil }
	cmd := &cobra.Command{}
	var stderr bytes.Buffer
	cmd.SetErr(&stderr)
	var err error
	text := captureStdout(t, func() { err = runRecallBatch(cmd, "agent", []string{"one", "two"}, 5) })
	if err != nil || strings.Contains(text, "Retrieval policy") || strings.Contains(text, "embedding_provider_unavailable") || !strings.Contains(stderr.String(), "(embedding_provider_unavailable)") {
		t.Fatalf("plain empty batch: stdout=%q stderr=%q err=%v", text, stderr.String(), err)
	}
}

// recallFallbackStub answers the plain recalls with canned facts and tokens.
type recallFallbackStub struct{ cliStore }

func (recallFallbackStub) RecallDetailedVectorFallback(context.Context, string, string, int) ([]string, string, string, error) {
	return []string{"agent fact"}, "feedback block", "vector_index_incomplete", nil
}

func (recallFallbackStub) RecallSharedVectorFallback(context.Context, string, int) ([]string, string, error) {
	return []string{"shared fact"}, "pending_vector_index", nil
}

func (recallFallbackStub) RecallAllVectorFallback(context.Context, string, string, int) ([]string, string, error) {
	return []string{"merged fact"}, "vector_index_unavailable", nil
}

// Recall, recall --shared and recall --all without options return the
// token apart from the result, whose Retrieval stays empty so stdout does
// not change; the token becomes one stderr line.
func TestPlainRecallCarriesVectorFallbackToStderr(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		settings recallSettings
		fact     string
		feedback string
		token    string
	}{
		{"recall", recallSettings{legacy: true}, "agent fact", "feedback block", "vector_index_incomplete"},
		{"recall --shared", recallSettings{legacy: true, shared: true}, "shared fact", "", "pending_vector_index"},
		{"recall --all", recallSettings{legacy: true, all: true}, "merged fact", "", "vector_index_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, token, err := cliRecall(ctx, recallFallbackStub{}, "a", "q", 3, tc.settings)
			if err != nil || token != tc.token || result.Retrieval != nil ||
				len(result.Facts) != 1 || result.Facts[0] != tc.fact || result.Feedback != tc.feedback {
				t.Fatalf("result %+v token %q err %v", result, token, err)
			}
			var stderr bytes.Buffer
			warnRecallVectorFallback(&stderr, token)
			if got := stderr.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "("+tc.token+")") || !strings.Contains(got, "graymatter doctor --embeddings") {
				t.Fatalf("stderr line: %q", got)
			}
		})
	}
	var stderr bytes.Buffer
	warnRecallVectorFallback(&stderr, "")
	if stderr.Len() != 0 {
		t.Fatalf("clean recall wrote to stderr: %q", stderr.String())
	}
}
