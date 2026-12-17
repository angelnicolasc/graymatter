package daemon

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/angelnicolasc/graymatter/pkg/embedding"
	"github.com/angelnicolasc/graymatter/pkg/memory"
	bolt "go.etcd.io/bbolt"
)

func TestResumeBlockedConversion(t *testing.T) {
	for _, scenario := range []string{"history", "persistence", "no pause", "progress", "removed"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				v := make([]float32, 1024)
				if r.URL.Path == "/api/embeddings" {
					v[0] = 1
					_ = json.NewEncoder(w).Encode(map[string]any{"embedding": v})
					return
				}
				calls.Add(1)
				v[1] = 1
				_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"embedding": v}}})
			}))
			defer srv.Close()
			cfg := memory.StoreConfig{DataDir: dir, StrictWrite: true, Embedder: embedding.AutoDetect(embedding.Config{
				Mode: embedding.ModeOllama, OllamaURL: srv.URL, OllamaModel: "sample",
			})}
			s, err := memory.Open(cfg)
			if err != nil {
				t.Fatal(err)
			}
			for _, text := range []string{"Coastal shipping.", "Air shipping.", "Ground shipping."} {
				if err := s.Put(t.Context(), "sample", text); err != nil {
					_ = s.Close()
					t.Fatal(err)
				}
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}

			// Pause at a real commit boundary. The next initial recall can
			// resume this destination, but a passive open cannot.
			committed := 2
			if scenario == "progress" {
				committed = 1
			}
			var failures []string
			open := func(resume, interrupt bool) error {
				prior, err := ReadOpenProgress(dir)
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
				intent := OpenIntent{ResumePaused: resume}
				if err := intent.Check(prior); err != nil {
					return err
				}
				owner := NewOpenOwner(dir, nil)
				owner.policy = intent.pausePolicy(prior)
				cfg.Embedder = embedding.AutoDetect(embedding.Config{
					Mode: embedding.ModeVoyage, VoyageAPIKey: "sample", VoyageBaseURL: srv.URL,
				})
				cfg.OnOpenProgress = func(p memory.OpenProgress) error {
					if p.Err != nil {
						return owner.Fail(p.Err)
					}
					if err := owner.Progress(p); err != nil {
						return err
					}
					if interrupt && p.Adopted && !p.Scanning && p.Done == committed && p.Deadline.IsZero() {
						return ErrOpenPaused
					}
					return nil
				}
				cfg.OnVectorIndexError = func(_, _ string, err error) {
					failures = append(failures, err.Error())
				}
				store, err := memory.Open(cfg)
				if err != nil {
					return err
				}
				return errors.Join(owner.Ready(), store.Close())
			}
			if err := open(true, true); !errors.Is(err, ErrOpenPaused) {
				t.Fatal("did not pause after the requested conversion")
			}
			prior, err := ReadOpenProgress(dir)
			if err != nil || prior.Phase != "paused" || prior.Done != committed || prior.Total != 3 ||
				providerFamily(prior.Provider) != "voyage" || prior.Previous != "ollama" || calls.Load() != int32(committed+1) {
				t.Fatal("incorrect initial conversion state")
			}
			if scenario == "no pause" {
				if err := os.Remove(filepath.Join(dir, openProgressFile)); err != nil {
					t.Fatal(err)
				}
			}
			var id []byte
			inspect := func(stage string, count int) {
				t.Helper()
				db, err := bolt.Open(filepath.Join(dir, "gray.db"), 0o600, &bolt.Options{Timeout: time.Second})
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				err = db.Update(func(tx *bolt.Tx) error {
					meta := tx.Bucket([]byte("meta"))
					ns := []byte("sample")
					pending := tx.Bucket([]byte("pending_vector")).Bucket(ns)
					if string(meta.Get([]byte("embed_family"))) != "voyage" || (meta.Get([]byte("embed_converting")) != nil) != (count > 0) {
						return errors.New("wrong conversion state")
					}
					if count == 0 {
						if pending != nil && pending.Stats().KeyN != 0 || meta.Get([]byte("embed_previous")) != nil {
							return errors.New("completed conversion left pending work")
						}
						return nil
					}
					if pending == nil || pending.Stats().KeyN != count || string(meta.Get([]byte("embed_previous"))) != "ollama" {
						return errors.New("lost conversion history")
					}
					if stage == "break" {
						key, _ := pending.Cursor().First()
						id = append([]byte(nil), key...)
					}
					if pending.Get(id) == nil {
						return errors.New("blocked fact disappeared")
					}
					switch scenario {
					case "removed":
						return tx.Bucket([]byte("facts")).Bucket(ns).Delete(id)
					case "persistence":
						sources := tx.Bucket([]byte("vector_families")).Bucket(ns)
						if stage == "repair" {
							return sources.DeleteBucket(id)
						}
						if err := sources.Delete(id); err != nil {
							return err
						}
						_, err := sources.CreateBucket(id)
						return err
					default:
						bucket := func(name string) (*bolt.Bucket, error) {
							root, err := tx.CreateBucketIfNotExists([]byte(name))
							if err != nil {
								return nil, err
							}
							return root.CreateBucketIfNotExists(ns)
						}
						heads, err := bucket("lineage_heads_v1")
						if err != nil {
							return err
						}
						records, err := bucket("lineage_records_v1")
						if err != nil {
							return err
						}
						key := []byte("sample-record")
						if stage == "repair" {
							return errors.Join(heads.Delete(id), records.Delete(key))
						}
						return errors.Join(heads.Put(id, key), records.Put(key, []byte("{")))
					}
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			inspect("break", 3-committed)
			before := calls.Load()
			err = open(true, false)
			wantPause := scenario == "history" || scenario == "persistence"
			var deferred *OpenDeferredError
			if wantPause && !errors.As(err, &deferred) {
				t.Fatal("blocked conversion lost the pause without a committed vector")
			}
			if !wantPause && err != nil {
				t.Fatalf("unexpected opening error: %v", err)
			}
			wantCalls := int32(0)
			if scenario == "persistence" || scenario == "progress" {
				wantCalls = 1
			}
			if calls.Load()-before != wantCalls {
				t.Fatal("unexpected provider work during resume")
			}
			state, err := ReadOpenProgress(dir)
			if wantPause {
				if err != nil || state.Phase != "paused" || state.Done != prior.Done || state.Total != prior.Total ||
					state.Provider != prior.Provider || state.Previous != prior.Previous || state.Reason != "pending_vector" {
					t.Fatal("local failure changed the pause or blamed the provider")
				}
				if err := open(false, false); !errors.As(err, &deferred) || calls.Load()-before != wantCalls {
					t.Fatal("passive open resumed blocked work")
				}
			} else if !errors.Is(err, os.ErrNotExist) && (err != nil || state.Phase != "ready") {
				t.Fatal("unexpected pause after opening")
			}
			if scenario != "removed" {
				want := "cannot read a pending fact"
				if scenario == "persistence" {
					want = "persist re-embedded fact"
				}
				if len(failures) != 1 || !strings.Contains(failures[0], want) {
					t.Fatal("expected one local drain error")
				}
				inspect("repair", 1)
				before = calls.Load()
				if err := open(true, false); err != nil || calls.Load()-before != 1 {
					t.Fatal("recovery did not convert exactly the remaining fact")
				}
			}
			inspect("done", 0)
		})
	}
}
