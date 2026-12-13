package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/angelnicolasc/graymatter/pkg/memory"
)

type fakeEmbeddingsDaemon struct {
	health memory.InspectionHealth
	closed bool
}

func (d *fakeEmbeddingsDaemon) InspectHealthCoverage(context.Context) (memory.InspectionHealth, error) {
	return d.health, nil
}

func (d *fakeEmbeddingsDaemon) Close() error { d.closed = true; return nil }

func withEmbeddingsDaemon(t *testing.T, d *fakeEmbeddingsDaemon) {
	t.Helper()
	prev := embeddingsConnectNoSpawn
	embeddingsConnectNoSpawn = func(string) (embeddingsHealthReader, error) {
		if d == nil {
			return nil, errors.New("no daemon")
		}
		return d, nil
	}
	t.Cleanup(func() { embeddingsConnectNoSpawn = prev })
}

func runEmbeddingsDoctorJSON(t *testing.T, dir string) embeddingsReport {
	t.Helper()
	oldDataDir, oldJSON := dataDir, jsonOut
	dataDir, jsonOut = dir, true
	t.Cleanup(func() { dataDir, jsonOut = oldDataDir, oldJSON })
	cmd := doctorCmd()
	cmd.SetArgs([]string{"--embeddings"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	var rep embeddingsReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("%v: %s", err, out.String())
	}
	return rep
}

// With a daemon running, doctor --embeddings reads its health and never
// opens gray.db, so it cannot contend for the lock.
func TestDoctorEmbeddingsDisabledIndex(t *testing.T) {
	f := ruleVectorIndexCoverage(embeddingsReport{Source: "daemon", VectorIndex: &memory.VectorIndexHealth{State: "disabled"}})
	if f.Status != "info" || !strings.Contains(f.Detail, "keyword") || f.Hint != "" {
		t.Fatalf("keyword-only daemon: %+v", f)
	}
}

func TestDoctorEmbeddingsReadsTheDaemon(t *testing.T) {
	complete := memory.InspectionHealth{
		Embedding: memory.EmbeddingHealth{EmbedDims: 4, VectorIndex: &memory.VectorIndexHealth{State: "built", Namespaces: []memory.VectorNamespaceHealth{
			{Namespace: "a", Groups: map[int]int{4: 2}},
		}}},
		Coverage: &memory.EmbeddingCoverage{EligibleFacts: 2, FactsWithVector: 2},
	}
	incomplete := memory.InspectionHealth{
		Embedding: memory.EmbeddingHealth{EmbedDims: 4, VectorSearchDegraded: true, VectorIndex: &memory.VectorIndexHealth{State: "built",
			Namespaces: []memory.VectorNamespaceHealth{{Namespace: "a", Groups: map[int]int{4: 1, 6: 1}, Incomplete: true}},
			Migration:  &memory.VectorMigrationHealth{Remaining: 2, Skipped: "disk_space", NeedBytes: 64 << 20, FreeBytes: 1 << 20},
		}},
		Coverage: &memory.EmbeddingCoverage{EligibleFacts: 2, FactsWithVector: 2},
	}
	for _, tc := range []struct {
		name    string
		health  memory.InspectionHealth
		status  string
		details []string
	}{
		{"older daemon", memory.InspectionHealth{}, "info", []string{"did not report its vector index"}},
		{"complete", complete, "ok", []string{"2 vector(s) in 1 namespace(s)"}},
		{"incomplete", incomplete, "warn", []string{"(a)", "64.0 MiB", "1.0 MiB"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, "vectors"), 0o755); err != nil {
				t.Fatal(err)
			}
			d := &fakeEmbeddingsDaemon{health: tc.health}
			withEmbeddingsDaemon(t, d)
			rep := runEmbeddingsDoctorJSON(t, dir)
			checkLegacyBackupAdvice(t, finding2(t, rep, "legacy-vector-index"))
			f := finding2(t, rep, "vector-index-coverage")
			if rep.Source != "daemon" || f.Status != tc.status || !d.closed {
				t.Fatalf("report %+v finding %+v closed %v", rep, f, d.closed)
			}
			for _, want := range tc.details {
				if !strings.Contains(f.Detail, want) {
					t.Fatalf("detail %q lacks %q", f.Detail, want)
				}
			}
			if _, err := os.Lstat(filepath.Join(dir, "gray.db")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("doctor touched gray.db with a daemon running: %v", err)
			}
		})
	}
}

// Without a daemon, doctor reads the store without building an
// index and reports the coverage the next open will have, and it names the
// vectors entries left behind without reading them.
func TestDoctorEmbeddingsWithoutDaemon(t *testing.T) {
	dir := t.TempDir()
	withEmbeddingsDaemon(t, nil)
	store, err := memory.Open(memory.StoreConfig{DataDir: dir, Embedder: staticCLIEmbedder{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(context.Background(), "a", "embedded content"); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "vectors"), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "vectors.trash-1-0", "inner"), 0o755); err != nil {
		t.Fatal(err)
	}

	rep := runEmbeddingsDoctorJSON(t, dir)
	index := finding2(t, rep, "vector-index-coverage")
	if rep.Source != "store" || rep.VectorIndex != nil || index.Status != "info" || !strings.Contains(index.Detail, "1 fact(s) with a vector") {
		t.Fatalf("store report %+v index %+v", rep, index)
	}
	legacy := finding2(t, rep, "legacy-vector-index")
	checkLegacyBackupAdvice(t, legacy)
	if legacy.Status != "info" || !strings.Contains(legacy.Detail, "vectors, vectors.trash-1-0") || strings.Contains(legacy.Detail, "inner") {
		t.Fatalf("legacy entries %+v", legacy)
	}
	if again := runEmbeddingsDoctorJSON(t, dir); !sameReport(t, rep, again) {
		t.Fatal("store report is not deterministic")
	}
}

func checkLegacyBackupAdvice(t *testing.T, f embeddingsFinding) {
	t.Helper()
	if f.Status != "info" || strings.Contains(f.Detail, "no longer read") ||
		!strings.Contains(f.Hint, "cold copy") || !strings.Contains(f.Hint, "including vectors/") ||
		!strings.Contains(f.Hint, "0.21.0") || strings.Contains(f.Hint, "delete") || strings.Contains(f.Hint, "vectors*") {
		t.Fatalf("unsafe advice for a possible pre-upgrade store: %+v", f)
	}
}

func sameReport(t *testing.T, a, b embeddingsReport) bool {
	t.Helper()
	x, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	y, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	return string(x) == string(y)
}
