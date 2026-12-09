package memory

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestMigrationChecksActualLengthsBeforeEachBatch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reason string
	}{
		{"insufficient", "disk_space"},
		{"unreadable", "disk_space_unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			provider := &topicEmbedder{declared: 1536, length: 3072}
			s := openTopicStore(t, dir, provider, false)
			seedNativeFacts(t, s, "history", 4)
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			dropNativeVectorBuckets(t, dir)

			size, probe := nativeMigrationBatch, diskFree
			t.Cleanup(func() { nativeMigrationBatch, diskFree = size, probe })
			nativeMigrationBatch = 2
			checks := 0
			var batchNeed uint64
			diskFree = func(dataDir string) (uint64, error) {
				checks++
				// Four declared 1,536-dimensional vectors and a batch
				// of two actual 3,072-dimensional vectors need the same space.
				batchNeed = 2*3072*6 + 16<<20
				if runtime.GOOS == "windows" {
					info, err := os.Stat(filepath.Join(dataDir, "gray.db"))
					if err != nil {
						return 0, err
					}
					size := uint64(info.Size())
					batchNeed = boltMmapSize(size+2*3072*6) - size + 16<<20
				}
				if checks <= 2 {
					return batchNeed, nil
				}
				if tc.reason == "disk_space_unknown" {
					return 0, errors.New("volume unavailable")
				}
				return batchNeed - 1, nil
			}
			s = openTopicStore(t, dir, provider, false)
			t.Cleanup(func() {
				if s != nil {
					_ = s.Close()
				}
			})
			report := s.nativeMigration
			if checks != 3 || report.Missing != 4 || report.Migrated != 2 || report.Skipped != tc.reason {
				t.Fatalf("%d checks, migration: %+v", checks, report)
			}
			if tc.reason == "disk_space" && (report.NeedBytes != batchNeed || report.FreeBytes != batchNeed-1) {
				t.Fatalf("wrong batch size: %+v", report)
			}
			st := s.nativeBuild["history"]
			if st == nil || st.Fallbacks != 2 || st.Added != 4 {
				t.Fatalf("expected two committed rows and two JSON fallbacks: %+v", st)
			}
			diskFree = probe
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s = nil
			resumed := openTopicStore(t, dir, provider, false)
			defer resumed.Close()
			if m := resumed.nativeMigration; m.Missing != 2 || m.Migrated != 2 || m.Skipped != "" {
				t.Fatalf("resumed migration: %+v", m)
			}
		})
	}
}
