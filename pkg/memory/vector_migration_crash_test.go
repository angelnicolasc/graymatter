package memory

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func TestNativeMigrationSurvivesProcessKill(t *testing.T) {
	const (
		childMode = "GRAYMATTER_TEST_MIGRATION_KILL_POINT"
		batchSize = 4
		namespace = "migration-crash"
		boundary  = "migration reached kill point"
	)
	if mode := os.Getenv(childMode); mode != "" {
		// The parent keeps the pipe open until it kills this process. Blocking
		// here holds the exact transaction boundary independently of scheduling.
		stop := func() error {
			if _, err := fmt.Fprintln(os.Stdout, boundary); err != nil {
				return err
			}
			var b [1]byte
			_, err := io.ReadFull(os.Stdin, b[:])
			return fmt.Errorf("parent released the crash barrier: %v", err)
		}
		nativeMigrationBatch = batchSize
		writes := 0
		if mode == "inside" {
			nativeMigrationWriteHook = func() error {
				writes++
				// Two rows of the second transaction have been written.
				if writes == batchSize+3 {
					return stop()
				}
				return nil
			}
		}
		s := openNativeTestStore(t, ".", 4, func(p OpenProgress) error {
			if mode == "between" && p.Phase == "migrating" && p.Done == batchSize {
				return stop()
			}
			return nil
		})
		_ = s.Close()
		t.Fatal("migration completed before the parent killed the child")
	}

	for _, mode := range []string{"between", "inside"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			s := openNativeTestStore(t, dir, 4, nil)
			facts := seedNativeFacts(t, s, namespace, 10)
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			dropNativeVectorBuckets(t, dir)

			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestNativeMigrationSurvivesProcessKill$")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), childMode+"="+mode)
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			in, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			defer in.Close()
			var diagnostics bytes.Buffer
			cmd.Stderr = &diagnostics
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			line, readErr := bufio.NewReader(out).ReadString('\n')
			killErr := cmd.Process.Kill()
			exitErr := cmd.Wait()
			var exit *exec.ExitError
			if readErr != nil || strings.TrimSpace(line) != boundary || killErr != nil || !errors.As(exitErr, &exit) || ctx.Err() != nil {
				t.Fatalf("kill at %s: output=%q, read=%v, kill=%v, exit=%v, stderr=%s", mode, line, readErr, killErr, exitErr, &diagnostics)
			}

			// Migration visits fact IDs in bbolt's byte order. Inspect the raw
			// file before opening GrayMatter, which would repair it on open.
			slices.SortFunc(facts, func(a, b Fact) int { return strings.Compare(a.ID, b.ID) })
			checkMigrationCrashSnapshot(t, dir, namespace, facts, batchSize)
			var first OpenProgress
			s = openNativeTestStore(t, dir, 4, func(p OpenProgress) error {
				if p.Phase == "migrating" && first.Phase == "" {
					first = p
				}
				return nil
			})
			defer s.Close()
			left := len(facts) - batchSize
			if !first.Resumed || first.Done != 0 || first.Total != left || s.nativeMigration.Migrated != left {
				t.Fatalf("resume: first=%+v migration=%+v", first, s.nativeMigration)
			}
			stats, ids := s.nativeBuild[namespace], indexedIDs(t, s, namespace, 4)
			if stats == nil || stats.Fallbacks != 0 || len(ids) != len(facts) {
				t.Fatalf("index after crash: stats=%+v, IDs=%v", stats, ids)
			}
			for _, f := range facts {
				if !ids[f.ID] {
					t.Fatalf("resumed index missing %s", f.ID)
				}
			}
		})
	}
}

func checkMigrationCrashSnapshot(t *testing.T, dir, ns string, facts []Fact, committed int) {
	t.Helper()
	db, err := bolt.Open(filepath.Join(dir, "gray.db"), 0600, &bolt.Options{ReadOnly: true, Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.View(func(tx *bolt.Tx) error {
		var checkErrors []error
		for err := range tx.Check() {
			checkErrors = append(checkErrors, err)
		}
		if err := errors.Join(checkErrors...); err != nil {
			return err
		}
		root := tx.Bucket(bucketFacts)
		if root == nil {
			return errors.New("canonical fact bucket is missing")
		}
		rows := root.Bucket([]byte(ns))
		vectors, marks, err := nativeVectorBuckets(tx, []byte(ns), false)
		if err != nil {
			return err
		}
		if rows == nil || rows.Stats().KeyN != len(facts) || vectors == nil || marks == nil ||
			vectors.Stats().KeyN != committed || marks.Stats().KeyN != committed {
			return fmt.Errorf("expected %d canonical facts and %d committed vector/mark pairs", len(facts), committed)
		}
		for i, f := range facts {
			id := []byte(f.ID)
			vector, mark, row := vectors.Get(id), marks.Get(id), rows.Get(id)
			if row == nil {
				return fmt.Errorf("canonical fact %s is missing", id)
			}
			if i < committed {
				if !factRowMarkMatches(mark, row) || !bytes.Equal(vector, encodeVector(f.Embedding)) {
					return fmt.Errorf("committed vector/mark differs for fact %s", id)
				}
			} else if vector != nil || mark != nil {
				return fmt.Errorf("uncommitted vector or mark present for fact %s", id)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestNativeMigrationDeferralThreshold(t *testing.T) {
	const limit = 10_000
	const namespace = "large-migration"
	dir := t.TempDir()
	db := openTestBolt(t, dir)
	if err := db.Update(func(tx *bolt.Tx) error {
		meta, err := tx.CreateBucket(bucketMeta)
		if err != nil {
			return err
		}
		if err := meta.Put([]byte("embed_dims"), []byte("1")); err != nil {
			return err
		}
		facts, err := tx.CreateBucket(bucketFacts)
		if err != nil {
			return err
		}
		rows, err := facts.CreateBucket([]byte(namespace))
		if err != nil {
			return err
		}
		for n := 0; n <= limit; n++ {
			f := Fact{AgentID: namespace, ID: strconv.Itoa(n), Embedding: []float32{1}}
			raw, err := f.marshal()
			if err != nil {
				return err
			}
			if err := rows.Put([]byte(f.ID), raw); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	writes := 0
	oldHook := nativeMigrationWriteHook
	nativeMigrationWriteHook = func() error { writes++; return nil }
	t.Cleanup(func() { nativeMigrationWriteHook = oldHook })
	deferred := errors.New("defer large migration")
	progress := func(p OpenProgress) error {
		if p.Phase == "migrating" && p.Total > limit {
			return deferred
		}
		return nil
	}
	report, err := migrateNativeVectors(dir, db, progress)
	if !errors.Is(err, ErrOpenAborted) || !errors.Is(err, deferred) || report.Missing != limit+1 || writes != 0 {
		t.Fatalf("over limit: report=%+v writes=%d err=%v", report, writes, err)
	}
	if err := db.Update(func(tx *bolt.Tx) error {
		if tx.Bucket(bucketVectorBin) != nil || tx.Bucket(bucketVectorMark) != nil {
			return errors.New("deferred migration created vector or mark buckets")
		}
		return tx.Bucket(bucketFacts).Bucket([]byte(namespace)).Delete([]byte(strconv.Itoa(limit)))
	}); err != nil {
		t.Fatal(err)
	}
	report, err = migrateNativeVectors(dir, db, progress)
	if err != nil || report.Migrated != limit || writes != limit {
		t.Fatalf("at limit: report=%+v writes=%d err=%v", report, writes, err)
	}
}
