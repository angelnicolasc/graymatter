package daemon

import (
	"strings"
	"testing"
	"time"

	graymatter "github.com/angelnicolasc/graymatter"
	"github.com/angelnicolasc/graymatter/internal/testhook"
	"github.com/angelnicolasc/graymatter/pkg/memory"
)

func TestDaemonReadyBeforeSubjectScan(t *testing.T) {
	isolateTestDaemonProviders(t)
	t.Setenv("GRAYMATTER_KG", "")
	t.Setenv("GRAYMATTER_CANDIDATE_RETRIEVAL", "1")
	t.Setenv("GRAYMATTER_STEM_KEYWORDS", "1")
	if graymatter.DefaultConfig().DeferSubjectViews {
		t.Fatal("library must preload views by default")
	}
	dir := t.TempDir()
	seed, err := memory.Open(memory.StoreConfig{DataDir: dir, CandidateRetrieval: true, StemKeywords: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := seed.Put(t.Context(), "project", "routing policy"); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}

	count, stop := testhook.CountCanonicalFacts()
	defer stop()
	ready := make(chan int64, 1)
	done := make(chan error, 1)
	go func() {
		done <- Run(RunOptions{DataDir: dir, Logf: func(format string, _ ...any) {
			if strings.HasPrefix(format, "graymatter daemon ready") {
				ready <- count()
			}
		}})
	}()
	select {
	case n := <-ready:
		if n != 0 {
			t.Errorf("scans at readiness = %d, want 0", n)
		}
	case err := <-done:
		t.Fatalf("daemon exited before readiness: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("daemon did not report readiness")
	}
	client := dialTestDaemon(t, dir, connectBudget)
	got, err := client.Recall(t.Context(), "project", "routing", 1)
	if err != nil || len(got) != 1 || got[0] != "routing policy" || count() != 1 {
		t.Errorf("first recall = %v, %v, scans = %d, want one scan", got, err, count())
	}
	if err := client.Shutdown(); err != nil {
		t.Error(err)
	}
	_ = client.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("daemon did not stop")
	}
}
