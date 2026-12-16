package memory

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/angelnicolasc/graymatter/pkg/embedding"
	bolt "go.etcd.io/bbolt"
)

const switchNamespace = "shipping"
const switchCheck = "Check embedding availability."
const switchQuery = "shipping witness"

func switchID(i int) string   { return fmt.Sprintf("%02d", i) }
func switchText(i int) string { return "shipping record " + switchID(i) }

func switchDimension(family string) int {
	switch family {
	case "ollama":
		return 768
	case "voyage":
		return 1024
	case "openai":
		return 1536
	}
	return 0
}

// Each family has a distinct axis. Within a family only the requested
// witness has cosine similarity one. Ollama returns 1,024 components.
func switchVector(family string, id int) []float32 {
	if family == "" {
		return nil
	}
	v := make([]float32, max(1024, switchDimension(family)))
	axis := map[string]int{"ollama": 0, "voyage": 1, "openai": 2, "legacy": 3}[family]
	v[axis], v[8+id] = 1, 1
	return v
}

type switchService struct {
	url       string
	mu        sync.Mutex
	calls     []string
	intercept func(http.ResponseWriter, string) bool
}

func newSwitchService(t *testing.T) *switchService {
	t.Helper()
	p := new(switchService)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model, Prompt string
			Input         []string
		}
		if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&body) != nil {
			t.Error("unexpected request to the embedding service")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		family, text := "ollama", body.Prompt
		if len(body.Input) == 1 {
			family, text = "voyage", body.Input[0]
			if strings.HasPrefix(body.Model, "text-embedding-") {
				family = "openai"
			}
		}
		p.mu.Lock()
		p.calls = append(p.calls, family+"/"+text)
		intercept := p.intercept
		p.mu.Unlock()
		if intercept != nil && intercept(w, text) {
			return
		}
		index, _ := strconv.Atoi(strings.TrimPrefix(text, "shipping record "))
		if text == switchQuery {
			index = 1
		}
		vector := switchVector(family, index)
		if family == "ollama" {
			_ = json.NewEncoder(w).Encode(map[string]any{"embedding": vector})
		} else {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"embedding": vector}}})
		}
	}))
	t.Cleanup(server.Close)
	p.url = server.URL
	return p
}

func (p *switchService) handle(fn func(http.ResponseWriter, string) bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.intercept = fn
}

func (p *switchService) config(dir string, mode embedding.Mode) StoreConfig {
	cfg := embedding.Config{Mode: mode, OllamaURL: p.url, OllamaModel: "mxbai-embed-large",
		OpenAIBaseURL: p.url, OpenAIAPIKey: "example", VoyageBaseURL: p.url, VoyageAPIKey: "example"}
	if mode == embedding.ModeAuto {
		return StoreConfig{DataDir: dir, Embedder: embedding.NewAutomaticWithProbe(cfg, func(context.Context, string) bool { return true })}
	}
	return StoreConfig{DataDir: dir, Embedder: embedding.AutoDetect(cfg)}
}

func (p *switchService) expect(t *testing.T, family string, texts ...string) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	var want []string
	for _, text := range texts {
		want = append(want, family+"/"+text)
	}
	if !slices.Equal(p.calls, want) {
		t.Fatalf("requests %v, want %v", p.calls, want)
	}
	p.calls = nil
}

func switchFacts(family string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = family
	}
	return out
}

func mixedSwitchFacts() []string {
	var rows []string
	for _, family := range []string{"ollama", "voyage", "legacy", ""} {
		rows = append(rows, switchFacts(family, 4)...)
	}
	return rows
}

// Seed canonical facts with fixed-width keys in reverse insertion order.
// The six extra rows exercise exclusions independently of the eligible set.
func seedSwitchStore(t *testing.T, p *switchService, source string, rows []string) string {
	t.Helper()
	dir := t.TempDir()
	s := openFamilyStore(t, p.config(dir, embedding.ModeKeyword))
	ns := []byte(switchNamespace)
	if err := s.db.Update(func(tx *bolt.Tx) error {
		if err := tx.Bucket(bucketAgents).Put(ns, []byte("1")); err != nil {
			return err
		}
		if source != "" {
			if err := putProvider(tx.Bucket(bucketMeta), source, "explicit", switchDimension(source)); err != nil {
				return err
			}
		}
		facts, err := tx.Bucket(bucketFacts).CreateBucketIfNotExists(ns)
		if err != nil {
			return err
		}
		root, err := tx.CreateBucketIfNotExists(vectorFamilies)
		if err != nil {
			return err
		}
		provenance, err := root.CreateBucketIfNotExists(ns)
		if err != nil {
			return err
		}
		count := len(rows)
		if count == 16 {
			count += 6
		}
		for i := count; i >= 1; i-- {
			family := "legacy"
			if i <= len(rows) {
				family = rows[i-1]
			}
			f := newFact(switchNamespace, switchText(i), switchVector(family, i), time.Unix(int64(i), 0))
			f.ID = switchID(i)
			if i > len(rows) {
				switch i {
				case 17, 18:
					f.SupersededBy = SupersededByAgent
				case 21, 22:
					f.Kind, f.Text, f.Embedding = KindAlias, "alias: parcel = package", nil
				}
			}
			if err := s.writeFactRowTx(tx, facts, switchNamespace, f); err != nil {
				return err
			}
			if i > len(rows) && (i == 19 || i == 20) {
				if err := s.deleteFactRowTx(tx, facts, switchNamespace, f.ID); err != nil {
					return err
				}
			}
			if switchDimension(family) > 0 {
				if err := provenance.Put([]byte(f.ID), vectorIdentity(family, switchDimension(family), encodeVector(f.Embedding))); err != nil {
					return err
				}
			}
		}
		cursor := facts.Cursor()
		key, _ := cursor.First()
		for i := range rows {
			if string(key) != switchID(i+1) {
				return fmt.Errorf("unexpected drain order at %d: %q", i+1, key)
			}
			key, _ = cursor.Next()
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return dir
}

func switchCopy(t *testing.T, s *Store) string {
	t.Helper()
	dir := t.TempDir()
	if err := s.db.View(func(tx *bolt.Tx) error {
		return tx.CopyFile(filepath.Join(dir, "gray.db"), 0600)
	}); err != nil {
		t.Fatal(err)
	}
	return dir
}

// Compare both representations and the binding to the original bytes.
// An unknown vector and a missing vector have no accreditation.
func checkSwitchRows(t *testing.T, s *Store, rows []string) {
	t.Helper()
	ns := []byte(switchNamespace)
	if err := s.db.View(func(tx *bolt.Tx) error {
		facts := tx.Bucket(bucketFacts).Bucket(ns)
		vec, marks, err := nativeVectorBuckets(tx, ns, false)
		if err != nil {
			return err
		}
		if vec == nil || marks == nil {
			return errors.New("native vector buckets missing")
		}
		for i, family := range rows {
			key := []byte(switchID(i + 1))
			raw := facts.Get(key)
			f, err := unmarshalFact(raw)
			expected := switchVector(family, i+1)
			if err != nil || f.ID != string(key) || f.AgentID != switchNamespace || f.Text != switchText(i+1) ||
				!f.Injectable() || !slices.Equal(f.Embedding, expected) {
				return fmt.Errorf("unexpected canonical version of %s", key)
			}
			status := byte(0)
			if family == "" {
				status = markUnembedded
			}
			encoded := encodeVector(expected)
			if !bytes.Equal(encoded, vec.Get(key)) || !bytes.Equal(factRowMark(raw, status), marks.Get(key)) {
				return fmt.Errorf("stale binary vector or row mark for %s", key)
			}
			var source []byte
			if dims := switchDimension(family); dims != 0 {
				hash := sha256.Sum256(encoded)
				source = append([]byte(fmt.Sprintf("%s/%d/", family, dims)), hash[:]...)
			}
			if !bytes.Equal(vectorSource(tx, ns, key), source) {
				return fmt.Errorf("incorrect provenance for %s", key)
			}
		}
		if len(rows) == 16 {
			for i := 17; i <= 22; i++ {
				key := []byte(switchID(i))
				if vec.Get(key) != nil || vectorSource(tx, ns, key) != nil {
					return fmt.Errorf("excluded row %s received a vector", key)
				}
				raw := facts.Get(key)
				if i == 19 || i == 20 {
					if raw != nil || marks.Get(key) != nil {
						return fmt.Errorf("deleted row %s reappeared", key)
					}
					continue
				}
				f, err := unmarshalFact(raw)
				if err != nil || (i <= 18 && !f.IsSuperseded()) || (i >= 21 && !f.IsAlias()) {
					return fmt.Errorf("row %s became eligible", key)
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func switchWork(rows []string, target string) (ids, texts []string) {
	for i, family := range rows {
		if family != target {
			ids = append(ids, switchID(i+1))
			texts = append(texts, switchText(i+1))
		}
	}
	return
}

func (p *switchService) checkState(t *testing.T, s *Store, rows []string, target, previous string) {
	t.Helper()
	checkSwitchRows(t, s, rows)
	ids, _ := switchWork(rows, target)
	state := familyRecord(t, s)
	if state.family != target || state.dims != switchDimension(target) || state.previous != previous || state.converting != (len(ids) != 0) {
		t.Fatalf("unexpected provider state %+v for %s with %d pending", state, target, len(ids))
	}
	pending, err := s.scanPendingVectors(nil, OpenProgress{})
	if err != nil || !slices.Equal(pending[switchNamespace], ids) || s.PendingVectorCount() != len(ids) {
		t.Fatalf("pending %v, want %v, err = %v", pending, ids, err)
	}
	if err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketPendingVector).Bucket([]byte(switchNamespace))
		for _, id := range ids {
			if b == nil || !isConversionIntent(b.Get([]byte(id))) {
				return fmt.Errorf("missing conversion marker for %s", id)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Rank on a separate copy so observing the cut cannot resume any work.
	cfg := p.config(switchCopy(t, s), embedding.ModeAuto)
	cfg.ReadOnly = true
	view := openFamilyStore(t, cfg)
	want := make(map[string]bool)
	for i, family := range rows {
		if family == target {
			want[switchID(i+1)] = true
		}
	}
	ctx := context.Background()
	got, err := view.vectors.Query(ctx, switchNamespace, switchVector(target, 1), 32)
	if err != nil || len(got) != len(want) {
		t.Fatalf("native group %v, want %v, err = %v", got, want, err)
	}
	for _, result := range got {
		if !want[result.ID] {
			t.Fatalf("foreign vector in native group: %s", result.ID)
		}
	}
	if target != "openai" {
		other, err := view.vectors.Query(ctx, switchNamespace, switchVector("openai", 1), 32)
		if err != nil || len(other) != 0 {
			t.Fatalf("source group remained searchable: %v, %v", other, err)
		}
	}
	result, err := view.RecallExplainWithOptions(ctx, switchNamespace, switchQuery, 32, RecallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	signal := ""
	if result.Retrieval != nil {
		signal = result.Retrieval.VectorFallback
	}
	wantSignal := ""
	if len(ids) > 0 {
		wantSignal = vectorIndexPending
	}
	if signal != wantSignal {
		t.Fatalf("partial ranking reported %q, want %q", signal, wantSignal)
	}
	live := make(map[string]bool)
	for i := range rows {
		live[switchID(i+1)] = true
	}
	for _, r := range result.Receipts {
		id := r.Provenance.FactID
		if !live[id] || (r.Ranks.VectorRank > 0) != want[id] || (id == "01" && want[id] && r.Ranks.VectorRank != 1) {
			t.Fatalf("unexpected vector rank %d for %s in %s", r.Ranks.VectorRank, id, target)
		}
		delete(live, id)
	}
	if len(live) != 0 {
		t.Fatalf("eligible facts disappeared from recall: %v", live)
	}
	p.expect(t, target, switchQuery)
	if err := view.Close(); err != nil {
		t.Fatal(err)
	}
}

type switchCut struct {
	name           string
	beforeAdoption bool
	beforeCommit   bool
	id             int
}

func (p *switchService) interrupt(t *testing.T, dir string, mode embedding.Mode, rows []string, target string, cut switchCut) []string {
	t.Helper()
	cfg := p.config(dir, mode)
	_, work := switchWork(rows, target)
	stop := errors.New("stop at transaction boundary")
	crossed := false
	barrier := func(ns, id string) error {
		if cut.id > 0 && ns == switchNamespace && id == switchID(cut.id) {
			crossed = true
			return stop
		}
		return nil
	}
	if cut.beforeCommit {
		cfg.beforeConversionCommit = barrier
	} else {
		cfg.afterConversionCommit = barrier
	}
	cfg.OnOpenProgress = func(e OpenProgress) error {
		if e.Phase != "reembedding" {
			return nil
		}
		if e.Scanning && (e.Done != 0 || e.Total != 0) {
			t.Errorf("the scan reported %d of %d conversions before the total was known", e.Done, e.Total)
		}
		if cut.beforeAdoption && !e.Adopted && e.Scanning && e.Visited == len(rows) {
			return stop
		}
		if e.Adopted && !e.Scanning {
			if e.Total != len(work) {
				t.Errorf("work total changed to %d, want %d", e.Total, len(work))
			}
			if crossed || (!cut.beforeAdoption && cut.id == 0) {
				expected := cut.id
				if cut.beforeCommit {
					expected--
				}
				if e.Done != expected {
					t.Errorf("reported %d conversions, want %d", e.Done, expected)
				}
				return stop
			}
		}
		return nil
	}
	s, err := Open(cfg)
	if s != nil {
		_ = s.Close()
	}
	if !errors.Is(err, ErrOpenAborted) || !errors.Is(err, stop) || crossed != (cut.id > 0) {
		t.Fatalf("missed %s, err = %v", cut.name, err)
	}
	p.expect(t, target, append([]string{switchCheck}, work[:cut.id]...)...)
	result := slices.Clone(rows)
	for i := 0; i < cut.id; i++ {
		if !cut.beforeCommit || i+1 < cut.id {
			result[i] = target
		}
	}
	return result
}

func (p *switchService) complete(t *testing.T, dir string, rows []string, target string, mode embedding.Mode) string {
	t.Helper()
	_, calls := switchWork(rows, target)
	if mode != embedding.ModeAuto {
		calls = append([]string{switchCheck}, calls...)
	}
	s := openFamilyStore(t, p.config(dir, mode))
	p.expect(t, target, calls...)
	done := switchFacts(target, len(rows))
	p.checkState(t, s, done, target, "")
	copyDir := switchCopy(t, s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openFamilyStore(t, p.config(dir, embedding.ModeAuto))
	p.expect(t, target)
	checkSwitchRows(t, reopened, done)
	if reopened.PendingVectorCount() != 0 || familyRecord(t, reopened).converting {
		t.Fatal("reopening scheduled new conversions")
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
	return copyDir
}

func TestProviderSwitchDurableBoundaries(t *testing.T) {
	for attempt := 1; attempt <= 3; attempt++ {
		for _, cut := range []switchCut{
			{name: "before adoption", beforeAdoption: true},
			{name: "after adoption"},
			{name: "before committing the tenth fact", beforeCommit: true, id: 10},
			{name: "after committing the tenth fact", id: 10},
		} {
			t.Run(fmt.Sprintf("%s/run %d", cut.name, attempt), func(t *testing.T) {
				p := newSwitchService(t)
				initial := switchFacts("openai", 20)
				dir := seedSwitchStore(t, p, "openai", initial)
				rows := p.interrupt(t, dir, embedding.ModeOllama, initial, "ollama", cut)
				s := openFamilyStore(t, p.config(dir, embedding.ModeKeyword))
				if cut.beforeAdoption {
					p.checkState(t, s, rows, "openai", "")
				} else {
					p.checkState(t, s, rows, "ollama", "openai")
					p.complete(t, switchCopy(t, s), rows, "ollama", embedding.ModeAuto)
				}
			})
		}
	}
}

func TestProviderSwitchReusesOnlyAccreditedVectors(t *testing.T) {
	for attempt := 1; attempt <= 3; attempt++ {
		for _, source := range []string{"ollama", ""} {
			for _, cut := range []switchCut{
				{name: "after adoption"},
				{name: "after committing the second fact", id: 2},
				{name: "before committing the third fact", beforeCommit: true, id: 3},
			} {
				initial, name := mixedSwitchFacts(), "mixed"
				if source == "" {
					initial, name = switchFacts("legacy", 16), "unknown"
				}
				t.Run(fmt.Sprintf("%s/%s/run %d", name, cut.name, attempt), func(t *testing.T) {
					p := newSwitchService(t)
					dir := seedSwitchStore(t, p, source, initial)
					rows := p.interrupt(t, dir, embedding.ModeVoyage, initial, "voyage", cut)
					s := openFamilyStore(t, p.config(dir, embedding.ModeKeyword))
					p.checkState(t, s, rows, "voyage", source)
					if cut.id == 0 {
						return
					}
					p.complete(t, switchCopy(t, s), rows, "ollama", embedding.ModeOllama)
					completed := p.complete(t, switchCopy(t, s), rows, "voyage", embedding.ModeAuto)
					if source != "" && cut.id == 2 {
						p.complete(t, completed, switchFacts("voyage", 16), "ollama", embedding.ModeOllama)
					}
				})
			}
		}
	}
}

func TestProviderCheckPreservesExistingWork(t *testing.T) {
	for _, tc := range []struct{ name, source, family string }{
		{"family change", "openai", "openai"},
		{"unknown history", "", "legacy"},
		{"new declared dimension", "ollama", "ollama"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newSwitchService(t)
			rows := switchFacts(tc.family, 3)
			s := openFamilyStore(t, p.config(seedSwitchStore(t, p, tc.source, rows), embedding.ModeKeyword))
			if err := s.db.Update(func(tx *bolt.Tx) error {
				if tc.source == "ollama" {
					if err := tx.Bucket(bucketMeta).Put(dimensionKey, []byte("1536")); err != nil {
						return err
					}
				}
				b, err := tx.Bucket(bucketPendingVector).CreateBucketIfNotExists([]byte(switchNamespace))
				if err != nil {
					return err
				}
				return b.Put([]byte("02"), []byte{1})
			}); err != nil {
				t.Fatal(err)
			}
			original := familyRecord(t, s)
			for _, failure := range []string{"disconnect", "missing model", "rejected", "empty"} {
				t.Run(failure, func(t *testing.T) {
					p.handle(func(w http.ResponseWriter, _ string) bool {
						switch failure {
						case "disconnect":
							panic(http.ErrAbortHandler)
						case "missing model":
							w.WriteHeader(http.StatusNotFound)
						case "rejected":
							w.WriteHeader(http.StatusServiceUnavailable)
						case "empty":
							_, _ = fmt.Fprint(w, "{ \"embedding\": [] }")
						}
						return true
					})
					dir := switchCopy(t, s)
					opened, err := Open(p.config(dir, embedding.ModeOllama))
					if opened != nil {
						_ = opened.Close()
					}
					var reason interface{ OpenFailureReason() string }
					if !errors.As(err, &reason) || reason.OpenFailureReason() != "provider_check" {
						t.Fatalf("expected a failed provider check, got %v", err)
					}
					if failure == "missing model" && !strings.Contains(err.Error(), "ollama pull mxbai-embed-large") {
						t.Fatalf("missing model diagnostic: %v", err)
					}
					p.expect(t, "ollama", switchCheck)
					view := openFamilyStore(t, p.config(dir, embedding.ModeKeyword))
					if familyRecord(t, view) != original || view.PendingVectorCount() != 1 {
						t.Fatal("a failed check changed the provider or pending count")
					}
					if err := view.db.View(func(tx *bolt.Tx) error {
						b := tx.Bucket(bucketPendingVector).Bucket([]byte(switchNamespace))
						if b == nil || !bytes.Equal(b.Get([]byte("02")), []byte{1}) {
							return errors.New("original intent changed")
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					checkSwitchRows(t, view, rows)
				})
			}
		})
	}
}

func TestProviderFailureStillClearsStaleIntents(t *testing.T) {
	p := newSwitchService(t)
	rows := mixedSwitchFacts()
	dir := seedSwitchStore(t, p, "ollama", rows)
	queue := func(s *Store) {
		t.Helper()
		if err := s.db.Update(func(tx *bolt.Tx) error {
			b, err := tx.Bucket(bucketPendingVector).CreateBucketIfNotExists([]byte(switchNamespace))
			if err != nil {
				return err
			}
			for _, id := range []string{"05", "17", "19", "21"} {
				if err := b.Put([]byte(id), []byte{1}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	s := openFamilyStore(t, p.config(dir, embedding.ModeKeyword))
	queue(s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	p.handle(func(w http.ResponseWriter, text string) bool {
		if text != switchText(1) {
			return false
		}
		w.WriteHeader(http.StatusTooManyRequests)
		return true
	})
	s = openFamilyStore(t, p.config(dir, embedding.ModeVoyage))
	p.expect(t, "voyage", switchCheck, switchText(1))
	p.checkState(t, s, rows, "voyage", "ollama")
	ctx := context.Background()
	if err := s.vectors.(RemovableVectorStore).RemoveDocument(ctx, switchNamespace, "05"); err != nil {
		t.Fatal(err)
	}
	queue(s)
	s.reconcileVectors()
	p.expect(t, "voyage", switchText(1))
	p.checkState(t, s, rows, "voyage", "ollama")
	hits, err := s.vectors.Query(ctx, switchNamespace, switchVector("voyage", 5), 1)
	if err != nil || len(hits) != 1 || hits[0].ID != "05" {
		t.Fatal("reconciliation skipped local delivery after a provider failure")
	}
}

func TestLocalConversionFailureDoesNotStopLaterRequests(t *testing.T) {
	p := newSwitchService(t)
	rows := switchFacts("ollama", 4)
	cfg := p.config(seedSwitchStore(t, p, "ollama", rows), embedding.ModeVoyage)
	var rejected []string
	cfg.OnVectorIndexError = func(_, id string, err error) {
		if !errors.Is(err, ErrFactChanged) {
			t.Errorf("unexpected error for %s: %v", id, err)
		}
		rejected = append(rejected, id)
	}
	cfg.beforeConversionCommit = func(_, id string) error {
		if id == "01" || id == "03" {
			return ErrFactChanged
		}
		return nil
	}
	s := openFamilyStore(t, cfg)
	p.expect(t, "voyage", switchCheck, switchText(1), switchText(2), switchText(3), switchText(4))
	if !slices.Equal(rejected, []string{"01", "03"}) {
		t.Fatalf("local errors %v", rejected)
	}
	rows[1], rows[3] = "voyage", "voyage"
	p.checkState(t, s, rows, "voyage", "ollama")
	// A fresh provider has no cached responses from the aborted writes.
	resumed := openFamilyStore(t, p.config(switchCopy(t, s), embedding.ModeAuto))
	p.expect(t, "voyage", switchText(1), switchText(3))
	p.checkState(t, resumed, switchFacts("voyage", 4), "voyage", "")
}

// A failed first attempt leaves the store open with the switch durable.
// The next reconciliation can race with normal writes to that store.
func openInterruptedSwitch(t *testing.T, p *switchService, n int) *Store {
	t.Helper()
	dir := seedSwitchStore(t, p, "openai", switchFacts("openai", n))
	p.handle(func(w http.ResponseWriter, text string) bool {
		if text != switchText(1) {
			return false
		}
		_, _ = fmt.Fprint(w, "{\"embedding\":[]}")
		return true
	})
	s := openFamilyStore(t, p.config(dir, embedding.ModeOllama))
	p.expect(t, "ollama", switchCheck, switchText(1))
	p.handle(nil)
	if s.PendingVectorCount() != n {
		t.Fatal("provider failure lost pending work")
	}
	return s
}

func TestSwitchRejectsStaleRepliesAndPreservesAccess(t *testing.T) {
	p := newSwitchService(t)
	s := openInterruptedSwitch(t, p, 8)
	const changedText = "updated shipping instructions"
	const replacement = "replacement shipping instructions"
	var rejected []string
	s.cfg.OnVectorIndexError = func(_, id string, err error) {
		if !errors.Is(err, ErrFactChanged) {
			t.Errorf("unexpected error for %s: %v", id, err)
		}
		rejected = append(rejected, id)
	}
	// The request reached the service, but its response is not available
	// to the writer until the competing transaction has committed.
	p.handle(func(_ http.ResponseWriter, text string) bool {
		if text == replacement {
			return false
		}
		id := strings.TrimPrefix(text, "shipping record ")
		current, ok := s.loadFact(switchNamespace, id)
		if !ok {
			t.Errorf("missing source %s", id)
			return false
		}
		var err error
		switch id {
		case "01":
			_, err = s.patchFact(switchNamespace, id, func(f *Fact) error { f.Text = changedText; return nil })
		case "02":
			err = s.db.Update(func(tx *bolt.Tx) error {
				return s.touchFactTx(tx, tx.Bucket(bucketFacts), switchNamespace, id, time.Unix(200, 0), false)
			})
		case "03":
			err = s.retireFact(switchNamespace, current, SupersededByAgent, false)
		case "04":
			err = s.Delete(switchNamespace, id)
		case "05":
			_, err = s.patchFact(switchNamespace, id, func(f *Fact) error {
				f.Kind = KindAlias
				f.Text = "alias: parcel = package"
				f.Embedding = nil
				return nil
			})
		case "06":
			_, err = s.Revise(context.Background(), switchNamespace, replacement, current)
		case "07":
			_, err = s.patchFact(switchNamespace, id, func(f *Fact) error { f.Embedding = switchVector("legacy", 7); return nil })
		}
		if err != nil {
			t.Errorf("concurrent change to %s failed: %v", id, err)
		}
		return false
	})
	s.reconcileVectors()
	p.handle(nil)
	p.expect(t, "ollama", switchText(1), switchText(2), switchText(3), switchText(4),
		switchText(5), switchText(6), replacement, switchText(7), switchText(8))
	if !slices.Equal(rejected, []string{"01", "03", "04", "05", "06", "07"}) {
		t.Fatalf("rejected replies %v", rejected)
	}
	get := func(id string) Fact {
		t.Helper()
		f, ok := s.loadFact(switchNamespace, id)
		if !ok {
			t.Fatalf("missing %s", id)
		}
		return f
	}
	if f := get("01"); f.Text != changedText || !slices.Equal(f.Embedding, switchVector("openai", 1)) {
		t.Fatal("late reply overwrote edited text")
	}
	if f := get("02"); f.AccessCount != 1 || !f.AccessedAt.Equal(time.Unix(200, 0)) || !slices.Equal(f.Embedding, switchVector("ollama", 2)) {
		t.Fatal("conversion lost the intervening access")
	}
	if _, ok := s.loadFact(switchNamespace, "04"); ok || !get("03").IsSuperseded() || !get("05").IsAlias() {
		t.Fatal("late reply restored an ineligible row")
	}
	if old := get("06"); !old.IsSuperseded() || get(old.SupersededBy).Text != replacement {
		t.Fatal("late reply removed a revision")
	}
	if !slices.Equal(get("07").Embedding, switchVector("legacy", 7)) || !slices.Equal(get("08").Embedding, switchVector("ollama", 8)) {
		t.Fatal("a stale vector was accepted or a later conversion was skipped")
	}
	if err := s.db.View(func(tx *bolt.Tx) error {
		for _, id := range []string{"03", "04", "05", "06", "07"} {
			if vectorSource(tx, []byte(switchNamespace), []byte(id)) != nil {
				return fmt.Errorf("stale accreditation for %s", id)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s.reconcileVectors()
	p.expect(t, "ollama", changedText, switchText(7))
	if s.PendingVectorCount() != 0 || familyRecord(t, s).converting {
		t.Fatal("a later pass failed to finish local and remote work")
	}
}

type rejectFirstDelivery struct {
	*chromemVectorStore
	failed bool
}

func (v *rejectFirstDelivery) AddDocument(ctx context.Context, ns, id, text string, vector []float32, metadata map[string]string) error {
	if id == "01" && !v.failed {
		v.failed = true
		return errors.New("index delivery interrupted")
	}
	return v.chromemVectorStore.AddDocument(ctx, ns, id, text, vector, metadata)
}

func TestIndexRepairDoesNotRepeatCommittedConversions(t *testing.T) {
	p := newSwitchService(t)
	s := openInterruptedSwitch(t, p, 3)
	backend := &rejectFirstDelivery{chromemVectorStore: s.vectors.(*chromemVectorStore)}
	s.vectors = backend
	s.reconcileVectors()
	p.expect(t, "ollama", switchText(1), switchText(2), switchText(3))
	if !backend.failed || s.PendingVectorCount() != 1 {
		t.Fatal("missing local repair intent")
	}
	checkSwitchRows(t, s, switchFacts("ollama", 3))
	if err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketPendingVector).Bucket([]byte(switchNamespace))
		if b == nil || !bytes.Equal(b.Get([]byte("01")), []byte{1}) {
			return errors.New("delivery retry was classified as a conversion")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s.vectors = backend.chromemVectorStore
	s.reconcileVectors()
	p.expect(t, "ollama")
	hits, err := s.vectors.Query(context.Background(), switchNamespace, switchVector("ollama", 1), 3)
	if err != nil || len(hits) != 3 || hits[0].ID != "01" || s.PendingVectorCount() != 0 || familyRecord(t, s).converting {
		t.Fatalf("the index did not recover all confirmed vectors: %v, %v", hits, err)
	}
}

func TestUnconfirmedDestinationDoesNotBecomePrevious(t *testing.T) {
	for _, source := range []string{"openai", ""} {
		t.Run(source+"-to-ollama-to-voyage", func(t *testing.T) {
			p := newSwitchService(t)
			rows := switchFacts("openai", 3)
			if source == "" {
				rows = switchFacts("legacy", 3)
			}
			dir := seedSwitchStore(t, p, source, rows)
			cut := switchCut{name: "after adoption"}
			rows = p.interrupt(t, dir, embedding.ModeOllama, rows, "ollama", cut)
			rows = p.interrupt(t, dir, embedding.ModeVoyage, rows, "voyage", cut)
			s := openFamilyStore(t, p.config(dir, embedding.ModeKeyword))
			p.checkState(t, s, rows, "voyage", source)
		})
	}
}
