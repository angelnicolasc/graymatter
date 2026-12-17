package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/daemon"
	"github.com/angelnicolasc/graymatter/pkg/memory"
)

// doctor --embeddings audits the vector channel as the store itself observed
// it: how many eligible live facts carry a vector, how many writes degraded to
// keyword-only because the embedder failed, what the last failure said, how
// much of the retry backlog remains, and how the in-memory vector index of
// the running daemon covers the store. With a daemon running it asks the
// daemon, so it never contends for the store's lock, and the index rule
// describes the daemon's process. Without one it opens gray.db read-only
// without building an index: that report depends only on the store's bytes
// and is byte-identical across runs, the same contract as --health. That is
// when you most need to know whether memory was quietly losing its vectors.

type embeddingsFinding struct {
	Rule   string `json:"rule"`
	Status string `json:"status"` // ok | info | warn | fail
	Detail string `json:"detail"`
	Hint   string `json:"hint,omitempty"`
}

type embeddingsReport struct {
	// Source is "daemon" when a running daemon answered, "store" when
	// doctor read gray.db itself.
	Source                string                    `json:"source"`
	Provider              string                    `json:"provider,omitempty"`
	ProviderFamily        string                    `json:"provider_family,omitempty"`
	FamilyOrigin          string                    `json:"family_origin,omitempty"`
	GuardState            string                    `json:"guard_state,omitempty"`
	RegisteredModel       string                    `json:"registered_model,omitempty"`
	ActiveModel           string                    `json:"active_model,omitempty"`
	EmbedDims             int                       `json:"embed_dims"`
	LiveFacts             int                       `json:"live_facts"` // live, non-blank content facts
	FactsWithVec          int                       `json:"facts_with_vector"`
	UnembeddedFacts       int                       `json:"unembedded_facts,omitempty"`
	UnembeddedByNamespace map[string]int            `json:"unembedded_by_namespace,omitempty"`
	KeywordWrites         int                       `json:"keyword_writes,omitempty"`
	DegradedFacts         int                       `json:"degraded_facts"`
	LastDegradErr         string                    `json:"last_degrade_error,omitempty"`
	PendingVectors        int                       `json:"pending_vectors"`
	VectorSearchDegraded  bool                      `json:"vector_search_degraded,omitempty"`
	VectorIndex           *memory.VectorIndexHealth `json:"vector_index,omitempty"`
	// LegacyEntries names the vectors, vectors.quarantine-* and
	// vectors.trash-* entries left in the data directory. Their content is
	// not read.
	LegacyEntries []string            `json:"legacy_vector_entries,omitempty"`
	Findings      []embeddingsFinding `json:"findings"`
	Verdict       string              `json:"verdict"`
	// coverageKnown is false when an older daemon did not report coverage.
	coverageKnown bool
}

// embeddingsHealthReader is a running daemon asked for its health.
type embeddingsHealthReader interface {
	InspectHealthCoverage(context.Context) (memory.InspectionHealth, error)
	Close() error
}

var embeddingsConnectNoSpawn = func(dir string) (embeddingsHealthReader, error) {
	return daemon.ConnectNoSpawn(dir)
}

// openEmbeddingsDiagnosticStore opens gray.db read-only with a backend that
// builds no index: the report must not pay for one.
var openEmbeddingsDiagnosticStore = func(dir string) (*memory.Store, error) {
	return memory.Open(memory.StoreConfig{DataDir: dir, ReadOnly: true, VectorBackend: doctorReadOnlyVectors{}})
}

func runDoctorEmbeddings(cmd *cobra.Command) error {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	rep, err := readEmbeddingsReport(ctx, dataDir)
	var opening *daemon.OpenDeferredError
	if errors.As(err, &opening) {
		return printOpening(cmd, opening)
	}
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if jsonOut {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(rep)
	}
	renderEmbeddings(out, rep)
	return nil
}

// readEmbeddingsReport asks a running daemon, or reads the store directly
// when none runs.
func readEmbeddingsReport(ctx context.Context, dir string) (embeddingsReport, error) {
	if dc, err := embeddingsConnectNoSpawn(dir); err == nil {
		defer func() { _ = dc.Close() }()
		// Coverage is diagnostic traffic. A conflict must remain visible
		// without hiding the health of the daemon that owns the store.
		var config *checkResult
		if client, ok := dc.(*daemon.Client); ok {
			config = connectedDaemonConfig(ctx, client)
		}
		h, err := dc.InspectHealthCoverage(ctx)
		if err != nil {
			return embeddingsReport{}, fmt.Errorf("read embedding health from the daemon: %w", err)
		}
		rep := embeddingsReportFromHealth(h, "daemon", legacyVectorEntries(dir))
		if config != nil {
			rep.addFindings(embeddingsFinding{
				Rule: config.Name, Status: config.Status, Detail: config.Detail, Hint: config.Hint,
			})
		}
		return rep, nil
	}
	if progress := openingDiagnostic(dir); progress != nil {
		return embeddingsReport{}, progress
	}
	store, err := openEmbeddingsDiagnosticStore(dir)
	if err != nil {
		return embeddingsReport{}, fmt.Errorf("open store read-only: %w", err)
	}
	defer func() { _ = store.Close() }()
	h, err := store.InspectHealthCoverage(ctx)
	if err != nil {
		return embeddingsReport{}, fmt.Errorf("read embedding health: %w", err)
	}
	return embeddingsReportFromHealth(h, "store", legacyVectorEntries(dir)), nil
}

// legacyVectorEntries lists, by name only, what is left of the vector index
// of 0.21.0 and earlier.
func legacyVectorEntries(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		if name == "vectors" || strings.HasPrefix(name, "vectors.quarantine-") || strings.HasPrefix(name, "vectors.trash-") {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// buildEmbeddingsReport runs every rule over an open store in fixed order.
func buildEmbeddingsReport(store *memory.Store) embeddingsReport {
	h, err := store.InspectHealthCoverage(context.Background())
	if err != nil {
		h = memory.InspectionHealth{}
	}
	return embeddingsReportFromHealth(h, "store", nil)
}

// embeddingsReportFromHealth runs every rule over one health reading in
// fixed order.
func embeddingsReportFromHealth(h memory.InspectionHealth, source string, legacy []string) embeddingsReport {
	rep := embeddingsReport{Source: source, Verdict: "ok", LegacyEntries: legacy}
	e := h.Embedding
	rep.Provider = h.Provider
	rep.ProviderFamily = e.ProviderFamily
	rep.FamilyOrigin = e.FamilyOrigin
	rep.GuardState = e.GuardState
	rep.RegisteredModel = e.RegisteredModel
	rep.ActiveModel = e.ActiveModel
	rep.KeywordWrites = e.KeywordWrites
	rep.EmbedDims = e.EmbedDims
	rep.DegradedFacts = e.DegradedFacts
	rep.LastDegradErr = e.LastDegradError
	rep.PendingVectors = e.PendingVectors
	rep.VectorSearchDegraded = e.VectorSearchDegraded
	rep.VectorIndex = e.VectorIndex
	if h.Coverage != nil {
		rep.coverageKnown = true
		rep.FactsWithVec = h.Coverage.FactsWithVector
		rep.LiveFacts = h.Coverage.EligibleFacts
		rep.UnembeddedFacts = rep.LiveFacts - rep.FactsWithVec
		rep.UnembeddedByNamespace = h.Coverage.UnembeddedByNamespace
		if rep.FamilyOrigin == "historical" && rep.FactsWithVec == 0 && rep.GuardState != "adopted" {
			// A stale declared dimension cannot identify a provider for an
			// empty store, even when the dimension is familiar.
			rep.ProviderFamily, rep.FamilyOrigin = "", ""
		}
	}

	cover := ruleVectorCoverage(rep)
	degr := ruleEmbedDegradation(rep)
	pend := rulePendingVectors(rep)
	index := ruleVectorIndexCoverage(rep)
	legacyFinding := ruleLegacyVectorEntries(rep)
	rep.addFindings(cover, degr, pend, index, legacyFinding)
	rep.addProviderFindings()
	return rep
}

func (rep *embeddingsReport) addFindings(findings ...embeddingsFinding) {
	rep.Findings = append(rep.Findings, findings...)
	for _, f := range findings {
		if severity(f.Status) > severity(rep.Verdict) {
			rep.Verdict = f.Status
		}
	}
}

// ruleVectorIndexCoverage describes the in-memory index of the process that
// answered: the daemon's, or none when doctor read the store itself.
func ruleVectorIndexCoverage(rep embeddingsReport) embeddingsFinding {
	f := embeddingsFinding{Rule: "vector-index-coverage", Status: "ok"}
	vi := rep.VectorIndex
	if vi == nil {
		f.Status = "info"
		if rep.Source == "daemon" {
			f.Detail = "the daemon did not report its vector index"
			f.Hint = "an older daemon is running: run `graymatter daemon stop`; the next command starts this version"
			return f
		}
		f.Detail = fmt.Sprintf("no daemon is running. This read-only check found %d fact(s) with a vector without building an index", rep.FactsWithVec)
		return f
	}
	if vi.State == "disabled" {
		f.Status = "info"
		f.Detail = "the daemon is using keyword search without an embedding provider"
		return f
	}
	if vi.State != "built" {
		f.Status = "warn"
		f.Detail = "the in-memory vector index could not be built, so recall uses keyword and recency ranking"
		if vi.Error != "" {
			f.Detail += ": " + vi.Error
		}
		f.Hint = "run `graymatter daemon stop` and retry; if the error repeats, gray.db cannot be read as expected"
		return f
	}
	indexed := 0
	var incomplete []string
	unreadable := 0
	for _, ns := range vi.Namespaces {
		for _, n := range ns.Groups {
			indexed += n
		}
		if ns.Incomplete {
			incomplete = append(incomplete, ns.Namespace)
		}
		unreadable += ns.Undecodable + ns.IdentityMismatch
	}
	var details, hints []string
	details = append(details, fmt.Sprintf("index built in memory: %d vector(s) in %d namespace(s)", indexed, len(vi.Namespaces)))
	if len(incomplete) > 0 {
		f.Status = "warn"
		details = append(details, fmt.Sprintf("%d namespace(s) hold vectors a query cannot all compare (%s)", len(incomplete), strings.Join(incomplete, ", ")))
		hints = append(hints, "check the provider family and vector dimensions before selecting a provider with GRAYMATTER_EMBEDDING")
	}
	if unreadable > 0 {
		f.Status = "warn"
		details = append(details, fmt.Sprintf("%d fact row(s) could not be read under their own identity and are outside recall", unreadable))
	}
	if m := vi.Migration; m != nil {
		switch m.Skipped {
		case "disk_space":
			f.Status = "warn"
			details = append(details, fmt.Sprintf("moving %d vector(s) into gray.db was skipped: it needs %s free and %s is free", m.Remaining, humanBytes(m.NeedBytes), humanBytes(m.FreeBytes)))
			hints = append(hints, "free disk space; the next writable open moves them, and until then the index is built from the fact rows")
		case "disk_space_unknown":
			f.Status = "warn"
			details = append(details, fmt.Sprintf("moving %d vector(s) into gray.db was skipped: free disk space could not be measured", m.Remaining))
			hints = append(hints, "the next writable open retries; until then the index is built from the fact rows")
		case "error":
			f.Status = "warn"
			detail := fmt.Sprintf("moving vectors into gray.db stopped with %d left", m.Remaining)
			if m.Error != "" {
				detail += ": " + m.Error
			}
			details = append(details, detail)
			hints = append(hints, "the next writable open resumes it; until then the index is built from the fact rows")
		default:
			if m.Remaining > 0 {
				f.Status = worseStatus(f.Status, "info")
				details = append(details, fmt.Sprintf("%d vector(s) still to move into gray.db", m.Remaining))
			}
		}
	}
	f.Detail = strings.Join(details, "; ")
	f.Hint = strings.Join(hints, "; ")
	return f
}

// ruleLegacyVectorEntries names what is left of the old on-disk index.
func ruleLegacyVectorEntries(rep embeddingsReport) embeddingsFinding {
	f := embeddingsFinding{Rule: "legacy-vector-index", Status: "ok", Detail: "no vector index of 0.21.0 or earlier left in the data directory"}
	if len(rep.LegacyEntries) == 0 {
		return f
	}
	f.Status = "info"
	f.Detail = "entries with legacy vector index names: " + strings.Join(rep.LegacyEntries, ", ")
	f.Hint = "before upgrading to 0.22.0, keep a cold copy of the entire data directory, including vectors/, so you can go back to 0.21.0 or earlier"
	return f
}

func worseStatus(a, b string) string {
	if severity(b) > severity(a) {
		return b
	}
	return a
}

func humanBytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func ruleVectorCoverage(rep embeddingsReport) embeddingsFinding {
	f := embeddingsFinding{Rule: "vector-coverage"}
	switch {
	case !rep.coverageKnown:
		f.Status = "info"
		f.Detail = "the daemon did not report how many facts carry a vector"
		f.Hint = "an older daemon is running: run `graymatter daemon stop`; the next command starts this version"
	case rep.LiveFacts == 0:
		f.Status = "info"
		f.Detail = "no eligible live facts stored yet"
	case rep.FactsWithVec == rep.LiveFacts:
		f.Status = "ok"
		f.Detail = fmt.Sprintf("every eligible live fact carries a vector (%d/%d, dims %d)", rep.FactsWithVec, rep.LiveFacts, rep.EmbedDims)
	case rep.FactsWithVec > 0:
		f.Status = "info"
		f.Detail = fmt.Sprintf("mixed store: %d of %d eligible live facts carry a vector", rep.FactsWithVec, rep.LiveFacts)
		f.Hint = "facts without an embedding remain available to keyword search"
	default:
		f.Status = "info"
		if rep.DegradedFacts == 0 {
			f.Detail = fmt.Sprintf("keyword-only memory: %d eligible live facts, none indexed, no recorded failures", rep.LiveFacts)
			f.Hint = "keyword search is supported. To use vectors, select a provider with GRAYMATTER_EMBEDDING"
		} else {
			f.Status = "warn"
			f.Detail = fmt.Sprintf("%d eligible live facts, none indexed, %d write(s) degraded", rep.LiveFacts, rep.DegradedFacts)
		}
	}
	return f
}

func ruleEmbedDegradation(rep embeddingsReport) embeddingsFinding {
	f := embeddingsFinding{Rule: "embed-degradation"}
	if rep.DegradedFacts == 0 {
		f.Status = "ok"
		f.Detail = "no embedder failures recorded"
		return f
	}
	f.Status = "warn"
	f.Detail = fmt.Sprintf("%d fact(s) were written keyword-only because the embedder failed", rep.DegradedFacts)
	if rep.LastDegradErr != "" {
		f.Detail += "; last error: " + rep.LastDegradErr
	}
	f.Hint = "check the provider selected by GRAYMATTER_EMBEDDING and verify that the embedding model is available"
	return f
}

func rulePendingVectors(rep embeddingsReport) embeddingsFinding {
	f := embeddingsFinding{Rule: "pending-vectors"}
	if rep.PendingVectors == 0 {
		if rep.VectorSearchDegraded {
			f.Status = "warn"
			f.Detail = "vector search is degraded with an empty retry queue"
			f.Hint = "check the provider, coverage, and vector index findings"
			return f
		}
		f.Status = "ok"
		f.Detail = "vector retry queue empty"
		return f
	}
	f.Status = "warn"
	f.Detail = fmt.Sprintf("%d pending vector write(s). Affected namespaces use keyword and recency ranking", rep.PendingVectors)
	f.Hint = "a queue that never drains means the embedding backend keeps failing - check your embedding configuration"
	return f
}

func renderEmbeddings(out interface{ Write([]byte) (int, error) }, rep embeddingsReport) {
	fmt.Fprintf(out, "Embedding channel audit\n\n")
	fmt.Fprintf(out, "  dims %d   eligible live facts %d   with vector %d   degraded %d   pending %d\n\n",
		rep.EmbedDims, rep.LiveFacts, rep.FactsWithVec, rep.DegradedFacts, rep.PendingVectors)
	for _, f := range rep.Findings {
		fmt.Fprintf(out, "  [%s] %-17s %s\n", f.Status, f.Rule, f.Detail)
		if f.Hint != "" {
			fmt.Fprintf(out, "        hint: %s\n", f.Hint)
		}
	}
	fmt.Fprintf(out, "\n  verdict: %s\n", rep.Verdict)
}
