package main

import (
	"fmt"
	"sort"
	"strings"
)

func (rep *embeddingsReport) addProviderFindings() {
	if rep.GuardState != "" || rep.Provider != "" {
		rep.addFindings(ruleEmbeddingProvider(*rep))
	}
	if rep.RegisteredModel != "" || rep.ActiveModel != "" {
		rep.addFindings(ruleEmbeddingModel(*rep))
	}
	if rep.UnembeddedFacts > 0 {
		rep.addFindings(ruleUnembeddedFacts(*rep))
	}
	// This is a lifetime counter. A fact can be retired or acquire a vector
	// later, so the count cannot identify today's missing embeddings.
	if rep.KeywordWrites > 0 {
		rep.addFindings(embeddingsFinding{
			Rule:   "keyword-writes",
			Status: "info",
			Detail: fmt.Sprintf("%d lifetime write(s) used keyword search while automatic selection had no provider", rep.KeywordWrites),
		})
	}
}

func ruleEmbeddingProvider(rep embeddingsReport) embeddingsFinding {
	f := embeddingsFinding{Rule: "embedding-provider", Status: "info"}
	const selectProvider = "check the store's original provider and select it explicitly with GRAYMATTER_EMBEDDING"
	switch rep.GuardState {
	case "adopted":
		f.Status = "ok"
		f.Detail = fmt.Sprintf("adopted %q. This check does not probe the provider", rep.Provider)
	case "keyword":
		f.Detail = "keyword search is active"
	case "offline":
		f.Detail = "reading stored metadata only. The active provider is unknown"
	case "unknown_family":
		f.Status = "warn"
		f.Detail = "no provider adopted because the stored vectors have no known provider family"
		f.Hint = selectProvider
	case "dimension_mismatch":
		f.Status = "warn"
		f.Detail = fmt.Sprintf("no provider adopted because its dimension differs from the stored dimension (%d)", rep.EmbedDims)
		f.Hint = selectProvider
	case "not_configured":
		f.Status = "warn"
		f.Detail = "no provider adopted because the store's provider is not configured"
		f.Hint = "configure the store's provider or select a provider explicitly with GRAYMATTER_EMBEDDING"
	case "unreachable":
		f.Status = "warn"
		f.Detail = "no provider adopted because the store's provider did not respond"
		f.Hint = "check that the provider is running and verify your GRAYMATTER_EMBEDDING setting"
	default:
		// An older daemon can identify its provider without describing
		// how it selected one.
		f.Detail = fmt.Sprintf("reported provider %q", rep.Provider)
	}
	if rep.ProviderFamily != "" {
		f.Detail += fmt.Sprintf(". Provider family %q", rep.ProviderFamily)
	}
	switch rep.FamilyOrigin {
	case "historical":
		f.Detail += fmt.Sprintf(" (inferred from embed_dims = %d)", rep.EmbedDims)
	case "fallback":
		f.Detail += " (fallback selected at startup)"
		f.Status = worseStatus(f.Status, "info")
		if f.Hint != "" {
			f.Hint += ". "
		}
		f.Hint += "To switch to Ollama, set GRAYMATTER_EMBEDDING=ollama explicitly"
	case "explicit":
		f.Detail += " (explicit selection)"
	case "default":
		f.Detail += " (automatic selection)"
	case "store":
		f.Detail += " (store record)"
	}
	return f
}

func ruleEmbeddingModel(rep embeddingsReport) embeddingsFinding {
	f := embeddingsFinding{Rule: "embedding-model", Status: "ok"}
	switch {
	case rep.RegisteredModel == "":
		f.Detail = fmt.Sprintf("active model %q", rep.ActiveModel)
	case rep.ActiveModel == "" || rep.RegisteredModel == rep.ActiveModel:
		f.Detail = fmt.Sprintf("registered model %q", rep.RegisteredModel)
	default:
		f.Status = "warn"
		f.Detail = fmt.Sprintf("registered model %q differs from the active model %q (vector_model_mismatch)", rep.RegisteredModel, rep.ActiveModel)
		f.Hint = "use the registered model to keep query and stored vectors comparable"
	}
	return f
}

func ruleUnembeddedFacts(rep embeddingsReport) embeddingsFinding {
	f := embeddingsFinding{
		Rule:   "unembedded-facts",
		Status: "info",
		Detail: fmt.Sprintf("%d eligible live fact(s) have no embedding", rep.UnembeddedFacts),
	}
	if rep.GuardState == "adopted" {
		f.Status = "warn"
		f.Hint = "vector_index_unembedded means these facts can still match by keyword"
	}
	if len(rep.UnembeddedByNamespace) > 0 {
		names := make([]string, 0, len(rep.UnembeddedByNamespace))
		for ns := range rep.UnembeddedByNamespace {
			names = append(names, ns)
		}
		sort.Strings(names)
		parts := make([]string, len(names))
		for i, ns := range names {
			parts[i] = fmt.Sprintf("%q (%d)", ns, rep.UnembeddedByNamespace[ns])
		}
		f.Detail += " in " + strings.Join(parts, ", ")
	}
	return f
}
