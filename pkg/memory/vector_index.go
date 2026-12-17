package memory

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"time"

	bolt "go.etcd.io/bbolt"
)

// unavailableVectorStore preserves canonical reads while the native index
// cannot be built. Failed deliveries keep their bbolt intents for the next
// open.
type unavailableVectorStore struct {
	cause error
}

func (v unavailableVectorStore) AddDocument(context.Context, string, string, string, []float32, map[string]string) error {
	return v.cause
}

func (v unavailableVectorStore) Query(context.Context, string, []float32, int) ([]VectorResult, error) {
	return nil, v.cause
}

func (v unavailableVectorStore) EnsureCollection(string) error { return v.cause }
func (unavailableVectorStore) Close() error                    { return nil }

// OpenProgress reports a long step of Open to StoreConfig.OnOpenProgress.
// It is a struct so later fields do not change the callback's signature.
type OpenProgress struct {
	// Phase identifies the current operation. Callers must allow new phases.
	// A failed writable open reports "failed" before releasing the database.
	Phase string
	// Done and Total count the step in progress. During "migrating", Total is
	// what this open has to migrate.
	Done, Total int
	// Visited tracks queue entries processed locally when only a subset
	// of them contribute to the conversion total.
	Visited int
	// Resumed is set when the migration finds facts already migrated: it
	// continues an earlier one that was cut, failed, or met rows written by an
	// older binary.
	Resumed bool
	// Provider names the embedding provider during re-embedding.
	Provider string
	// Previous is the last recorded family before a provider switch.
	Previous string
	// Unavailable means a durable conversion cannot currently resume.
	Unavailable bool
	// Blocked indicates that local work remains after a conversion pass
	// that committed no vectors. The provider itself may be healthy.
	Blocked bool
	// Deadline bounds the current provider call. Zero means no call is active.
	Deadline time.Time
	// Scanning distinguishes preliminary work from a fixed conversion total.
	Scanning bool
	// Adopted is true once the provider change is durable.
	Adopted bool
	// JSONFallback signals a build that must decode unmigrated fact rows.
	JSONFallback bool
	// Err is the original error on a final "failed" notification.
	Err error
}

// ErrOpenAborted wraps the error OnOpenProgress returned to stop Open.
var ErrOpenAborted = errors.New("open aborted by progress callback")

// nativeMigrationBatch bounds one migration transaction: up to this many
// facts of one namespace.
// Tests lower it; production never writes it.
var nativeMigrationBatch = 6000

// diskFree measures the free space for the migration. Tests replace it;
// production never writes it.
var diskFree = diskFreeBytes

// nativeMigrationWriteHook, when set by a test, runs before each migrated row
// is written and can fail the batch, as a full disk would.
var nativeMigrationWriteHook func() error

// nativeMigrationReport records what the first writable open did to bring
// the binary vectors up to date.
type nativeMigrationReport struct {
	// Missing is how many fact rows lacked a current mark before migrating.
	Missing int
	// Migrated is how many of them got a mark (and a vector when eligible).
	Migrated int
	// Skipped names why the migration did not run or stopped: "disk_space",
	// "disk_space_unknown" or "error". Empty when it ran to completion.
	Skipped   string
	NeedBytes uint64
	FreeBytes uint64
	Err       error
}

// nativeBuildStats counts, per namespace, how the build treated each row.
type nativeBuildStats struct {
	Facts            int
	Added            int
	Fallbacks        int
	Undecodable      int
	IdentityMismatch int
	Ineligible       int
	Unembedded       int
}

type openProgressFunc func(OpenProgress) error

func (f openProgressFunc) report(p OpenProgress) error {
	if f == nil {
		return nil
	}
	if err := f(p); err != nil {
		return fmt.Errorf("%w: %w", ErrOpenAborted, err)
	}
	return nil
}

type migrationPlan struct {
	report       nativeMigrationReport
	missing      map[string]int
	marked, dims int
	live         bool
}

// migrateNativeVectors gives every fact row a current mark, and every
// eligible fact its binary vector, in batches of up to nativeMigrationBatch
// facts of one namespace per transaction. Committed batches stay; the next
// writable open resumes from the marks. A failure does not fail Open: the
// build falls back to the JSON of unmarked rows. Only an abort from the
// progress callback is returned as an error.
func migrateNativeVectors(dataDir string, db *bolt.DB, progress openProgressFunc) (nativeMigrationReport, error) {
	plan, err := scanMigration(db, progress, false)
	if err != nil {
		return plan.report, err
	}
	return plan.apply(dataDir, db, progress)
}

// A writable automatic open needs the store identity before the first
// update. Reuse the migration scan, stopping the extra classification as
// soon as a vector or an ambiguous row rules out an unbound selection.
func scanMigration(db *bolt.DB, progress openProgressFunc, checkHistory bool) (migrationPlan, error) {
	plan := migrationPlan{missing: make(map[string]int)}
	scanned := 0
	if err := db.View(func(tx *bolt.Tx) error {
		if meta := tx.Bucket(bucketMeta); meta != nil {
			plan.dims = parseStoredDims(meta.Get([]byte("embed_dims")))
		}
		return forEachFactRow(tx, func(ns, id, raw []byte, vec, mark *bolt.Bucket) error {
			scanned++
			if scanned%1000 == 0 {
				if err := progress.report(OpenProgress{Phase: "building", Scanning: true, Done: scanned}); err != nil {
					return err
				}
			}
			var m []byte
			if mark != nil {
				m = mark.Get(id)
			}
			current := factRowMarkMatches(m, raw)
			if checkHistory && !plan.live {
				switch storedVectorStatus(current, m, vec, raw, string(ns), id) {
				case 0, markUndecodable, markIdentityMismatch:
					plan.live = true
				}
			}
			if current {
				plan.marked++
				return nil
			}
			plan.missing[string(ns)]++
			plan.report.Missing++
			return nil
		})
	}); err != nil {
		if checkHistory || errors.Is(err, ErrOpenAborted) {
			return plan, err
		}
		plan.report.Skipped, plan.report.Err = "error", err
	}
	return plan, nil
}

func (plan migrationPlan) apply(dataDir string, db *bolt.DB, progress openProgressFunc) (nativeMigrationReport, error) {
	rep := plan.report
	dims := plan.dims
	if rep.Skipped != "" || rep.Missing == 0 {
		return rep, nil
	}
	if dims <= 0 {
		dims = 1536
	}
	if !rep.checkSpace(dataDir, uint64(rep.Missing)*uint64(dims)) {
		return rep, nil
	}
	resumed := plan.marked > 0
	if err := progress.report(OpenProgress{Phase: "migrating", Total: rep.Missing, Resumed: resumed}); err != nil {
		return rep, err
	}
	for ns := range plan.missing {
		var after []byte
		for {
			done := false
			n := 0
			err := db.Update(func(tx *bolt.Tx) error {
				facts := tx.Bucket(bucketFacts)
				if facts == nil {
					done = true
					return nil
				}
				rows := facts.Bucket([]byte(ns))
				if rows == nil {
					done = true
					return nil
				}
				vec, mark, err := nativeVectorBuckets(tx, []byte(ns), true)
				if err != nil {
					return err
				}
				c := rows.Cursor()
				var k, raw []byte
				if after == nil {
					k, raw = c.First()
				} else {
					k, raw = c.Seek(after)
					if k != nil && string(k) == string(after) {
						k, raw = c.Next()
					}
				}
				// Decode once. Keep the keys and encoded values in this
				// transaction until the whole batch has passed the space check.
				var batch []migrationRow
				var dimensions uint64
				for ; k != nil; k, raw = c.Next() {
					if raw == nil || factRowMarkMatches(mark.Get(k), raw) {
						continue
					}
					if len(batch) == nativeMigrationBatch {
						break
					}
					f, err := unmarshalFact(raw)
					row := migrationRow{id: k, mark: factRowMark(raw, rowStatus(f, err, ns, k))}
					if err == nil && indexEligible(f, ns, k) {
						row.vector = encodeVector(f.Embedding)
						dimensions += uint64(len(f.Embedding))
					}
					batch = append(batch, row)
				}
				done = k == nil
				n = len(batch)
				if n == 0 {
					return nil
				}
				if !rep.checkSpace(dataDir, dimensions) {
					return errMigrationSpace
				}
				for _, row := range batch {
					if err := row.write(vec, mark); err != nil {
						return err
					}
				}
				after = append(after[:0], batch[n-1].id...)
				return nil
			})
			if err == errMigrationSpace {
				return rep, nil
			}
			if err != nil {
				rep.Skipped, rep.Err = "error", err
				log.Printf("graymatter: vector migration stopped after %d facts: %v", rep.Migrated, err)
				return rep, nil
			}
			rep.Migrated += n
			if n > 0 {
				if err := progress.report(OpenProgress{Phase: "migrating", Done: rep.Migrated, Total: rep.Missing, Resumed: resumed}); err != nil {
					return rep, err
				}
			}
			if done {
				break
			}
		}
	}
	return rep, nil
}

var errMigrationSpace = errors.New("insufficient space for vector migration")

type migrationRow struct {
	id, mark, vector []byte
}

func (row migrationRow) write(vec, mark *bolt.Bucket) error {
	if nativeMigrationWriteHook != nil {
		if err := nativeMigrationWriteHook(); err != nil {
			return err
		}
	}
	if row.vector != nil {
		if err := vec.Put(row.id, row.vector); err != nil {
			return err
		}
	} else if vec.Get(row.id) != nil {
		if err := vec.Delete(row.id); err != nil {
			return err
		}
	}
	return mark.Put(row.id, row.mark)
}

func (rep *nativeMigrationReport) checkSpace(dataDir string, dimensions uint64) bool {
	need, free, err := nativeMigrationSpace(dataDir, dimensions)
	rep.NeedBytes, rep.FreeBytes = need, free
	if err != nil {
		rep.Skipped, rep.Err = "disk_space_unknown", err
		log.Printf("graymatter: vector migration skipped, free space unknown: %v", err)
		return false
	}
	if free < need {
		rep.Skipped = "disk_space"
		log.Printf("graymatter: vector migration skipped: needs %d bytes free, %d available", need, free)
		return false
	}
	return true
}

// forEachFactRow visits every fact row with the namespace's binary vector and
// mark buckets (nil until the namespace has any).
func forEachFactRow(tx *bolt.Tx, visit func(ns, id, raw []byte, vec, mark *bolt.Bucket) error) error {
	facts := tx.Bucket(bucketFacts)
	if facts == nil {
		return nil
	}
	return facts.ForEach(func(ns, v []byte) error {
		if v != nil {
			return nil
		}
		rows := facts.Bucket(ns)
		if rows == nil {
			return nil
		}
		vec, mark, err := nativeVectorBuckets(tx, ns, false)
		if err != nil {
			return err
		}
		return rows.ForEach(func(id, raw []byte) error {
			if raw == nil {
				return nil
			}
			return visit(ns, id, raw, vec, mark)
		})
	})
}

func parseStoredDims(raw []byte) int {
	var dims int
	if _, err := fmt.Sscan(string(raw), &dims); err != nil {
		return 0
	}
	return dims
}

// nativeMigrationSpace returns the bytes the migration needs and the bytes
// free for this process on the data directory's volume. The estimate is 6
// bytes per dimension and fact (measured at 4,220 bytes per fact at 768
// dimensions and 8,293 at 1,536), plus the growth of the bbolt file: bbolt
// grows it to the size it needs plus 16 MiB, and on Windows to its next
// memory-map size, which doubles up to 1 GiB and then grows in 1 GiB steps.
func nativeMigrationSpace(dataDir string, dimensions uint64) (need, free uint64, err error) {
	data := dimensions * 6
	info, err := os.Stat(filepath.Join(dataDir, "gray.db"))
	if err != nil {
		return 0, 0, err
	}
	size := uint64(info.Size())
	growth := uint64(16 << 20)
	if runtime.GOOS == "windows" {
		if mapped := boltMmapSize(size + data); mapped > size+data {
			growth += mapped - (size + data)
		}
	}
	free, err = diskFree(dataDir)
	if err != nil {
		return 0, 0, err
	}
	return data + growth, free, nil
}

// boltMmapSize mirrors bbolt v1.3.11's DB.mmapSize (db.go:536-569).
func boltMmapSize(size uint64) uint64 {
	for i := uint(15); i <= 30; i++ {
		if size <= 1<<i {
			return 1 << i
		}
	}
	const step = 1 << 30
	if rem := size % step; rem > 0 {
		size += step - rem
	}
	return size
}

// buildNativeIndex loads every eligible vector into idx. A row whose mark
// matches is read from the binary bucket; any other row is decoded from JSON,
// which also decides eligibility. Binary entries without a fact are ignored.
func buildNativeIndex(db *bolt.DB, idx *chromemVectorStore, progress openProgressFunc) (map[string]*nativeBuildStats, error) {
	stats := map[string]*nativeBuildStats{}
	ctx := context.Background()
	total := 0
	if err := db.View(func(tx *bolt.Tx) error {
		facts := tx.Bucket(bucketFacts)
		if facts == nil {
			return nil
		}
		return facts.ForEach(func(ns, v []byte) error {
			if v == nil {
				if rows := facts.Bucket(ns); rows != nil {
					total += rows.Stats().KeyN
				}
			}
			return nil
		})
	}); err != nil {
		return nil, err
	}
	if err := progress.report(OpenProgress{Phase: "building", Total: total}); err != nil {
		return nil, err
	}
	done := 0
	err := db.View(func(tx *bolt.Tx) error {
		return forEachFactRow(tx, func(nsb, id, raw []byte, vecBucket, mark *bolt.Bucket) error {
			ns := string(nsb)
			st := stats[ns]
			if st == nil {
				st = &nativeBuildStats{}
				stats[ns] = st
				if err := idx.EnsureCollection(ns); err != nil {
					return err
				}
			}
			st.Facts++
			done++
			if done%1000 == 0 {
				if err := progress.report(OpenProgress{Phase: "building", Done: done, Total: total}); err != nil {
					return err
				}
			}
			var m []byte
			if mark != nil {
				m = mark.Get(id)
			}
			if factRowMarkMatches(m, raw) {
				var enc []byte
				if vecBucket != nil {
					enc = vecBucket.Get(id)
				}
				switch markedVectorStatus(factRowMarkStatus(m), enc, raw, ns, id) {
				case markUndecodable:
					st.Undecodable++
					return nil
				case markIdentityMismatch:
					st.IdentityMismatch++
					return nil
				case markUnembedded:
					st.Unembedded++
					fallthrough
				case markExcluded:
					st.Ineligible++
					return nil
				}
				if enc == nil {
					// A legacy mark can outlive its binary copy. The canonical
					// row still establishes whether the store has live vectors.
					f, err := unmarshalFact(raw)
					if err != nil || !indexEligible(f, ns, id) {
						st.Undecodable++
						return nil
					}
					st.Fallbacks++
					enc = encodeVector(f.Embedding)
				}
				vector, ok := decodeVector(enc)
				if !ok {
					st.Undecodable++
					return nil
				}
				st.Added++
				if !idx.route.accepts(tx, nsb, id, enc) {
					idx.excluded.add(ns, string(id))
					return nil
				}
				return idx.AddDocument(ctx, ns, string(id), "", vector, nil)
			}
			st.Fallbacks++
			f, err := unmarshalFact(raw)
			if err != nil {
				st.Undecodable++
				return nil
			}
			if f.ID != string(id) || f.AgentID != ns {
				st.IdentityMismatch++
				return nil
			}
			if f.IsSuperseded() || f.IsAlias() || len(f.Embedding) == 0 {
				if needsEmbedding(f) {
					st.Unembedded++
				}
				st.Ineligible++
				return nil
			}
			st.Added++
			if !idx.route.accepts(tx, nsb, id, encodeVector(f.Embedding)) {
				idx.excluded.add(ns, f.ID)
				return nil
			}
			return idx.AddDocument(ctx, ns, f.ID, "", f.Embedding, nil)
		})
	})
	return stats, err
}
