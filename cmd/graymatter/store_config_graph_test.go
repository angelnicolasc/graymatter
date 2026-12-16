package main

import (
	"strings"
	"testing"

	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/configwarnings"
	"github.com/angelnicolasc/graymatter/pkg/memory"
	"github.com/angelnicolasc/graymatter/pkg/memory/rpc"
)

func TestDaemonExtractionWarningsFollowGraphOperations(t *testing.T) {
	const key, fingerprint = "synthetic-local-value", "3141592653589793"
	dir := configServer(t, func() []rpc.ConfigEntry {
		return []rpc.ConfigEntry{
			{Name: "kg.auto", Class: "setting", Value: "true", Source: "store"},
			{Name: "kg.llm_extract", Class: "setting", Value: "true", Source: "env"},
			{Name: "key.anthropic", Class: "secret", Value: fingerprint, Source: "env"},
		}
	})
	t.Setenv("ANTHROPIC_API_KEY", key)
	t.Setenv("GRAYMATTER_KG_LLM_EXTRACT", "")
	t.Setenv("GRAYMATTER_KG", "")
	handle, err := openMCPStoreContext(t.Context(), dir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close()
	store := handle.(*reconnectingStore)
	if got := store.DaemonConfigWarnings(); len(got) != 0 {
		t.Fatal("extraction warnings appeared before an operation")
	}
	var notes configwarnings.Collector
	ctx := withExtractionWarnings(t.Context(), notes.Add)
	minimum := "verified"
	_, err = store.RecallWithOptions(ctx, "example", "shipping", 3, memory.RecallOptions{MinConfidence: &minimum})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PutShared(ctx, "Review shipping procedures."); err != nil {
		t.Fatal(err)
	}
	if got := notes.List(); len(got) != 0 {
		t.Fatal("operations that omit extraction produced a warning")
	}
	for _, operation := range []string{"batch", "receipts", "native", "lexical"} {
		t.Run(operation, func(t *testing.T) {
			var notes configwarnings.Collector
			ctx := withExtractionWarnings(t.Context(), notes.Add)
			var err error
			switch operation {
			case "batch":
				_, err = store.PutManyReturningFacts(ctx, "example", []memory.WriteFact{{Text: "Keep shipping records."}})
			case "receipts":
				_, err = store.PutManyReturningReceipts(ctx, "example", []memory.WriteFact{{Text: "Check shipping dates."}})
			case "native":
				_, _, err = store.RecallForHooksDetailed(ctx, "example", "shipping", 3)
			case "lexical":
				_, _, err = hookPacketRecall(ctx, store, "example", "shipping", 32, false)
			}
			got := notes.List()
			if err != nil || len(got) != 1 || !strings.Contains(got[0], "Anthropic") ||
				strings.Contains(got[0], key) || strings.Contains(got[0], fingerprint) {
				t.Fatalf("expected one redacted extraction warning, count=%d err=%v", len(got), err)
			}
		})
	}
}
