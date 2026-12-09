package memory

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/angelnicolasc/graymatter/pkg/embedding"
)

func listVectorEntries(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if e.Name() == legacyVectorsDir || strings.HasPrefix(e.Name(), "vectors.") {
			out = append(out, e.Name())
		}
	}
	return out
}

// plantLegacyVectors writes what 0.21.0 could leave: vectors/ with a
// collection holding a canary, a zero-byte gob and stray metadata, and a
// quarantine directory.
func plantLegacyVectors(t *testing.T, dir string) {
	t.Helper()
	files := map[string]string{
		"vectors/abc123/00000001.gob":                        "legacy index fixture",
		"vectors/abc123/00000002.gob":                        "",
		"vectors/abc123/00000000.gob":                        "truncated metadata",
		"vectors.quarantine-20261201T000000Z/x/00000001.gob": "orphan vector",
	}
	for rel, body := range files {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func waitNoVectorEntries(t *testing.T, dir string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		left := listVectorEntries(t, dir)
		if len(left) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("old vector index still present: %v", left)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A writable open retires the old index and deletes it in the background;
// recall works as if it had never been there.
func TestWritableOpenRetiresLegacyVectors(t *testing.T) {
	dir := t.TempDir()
	s := openTopicStore(t, dir, &topicEmbedder{}, false)
	witness := seedTopicNamespace(t, s, "plain", false)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	plantLegacyVectors(t, dir)

	s = openTopicStore(t, dir, &topicEmbedder{}, false)
	defer s.Close()
	for _, name := range listVectorEntries(t, dir) {
		if !strings.HasPrefix(name, legacyVectorTrashPrefix) {
			t.Fatalf("%s was not renamed inside Open", name)
		}
	}
	requireWitnessVectorRank(t, s, "plain", witness)
	waitNoVectorEntries(t, dir)
}

func TestWritableOpenRetiresVectorsWithoutSemanticProvider(t *testing.T) {
	for _, tc := range []struct {
		name     string
		provider embedding.Provider
	}{{"absent", nil}, {"keyword", embedding.NewKeyword()}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			plantLegacyVectors(t, dir)
			s, err := Open(StoreConfig{DataDir: dir, Embedder: tc.provider})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			for _, name := range listVectorEntries(t, dir) {
				if !strings.HasPrefix(name, legacyVectorTrashPrefix) {
					t.Fatalf("%s was not retired before Open returned", name)
				}
			}
			waitNoVectorEntries(t, dir)
		})
	}
}

// The walker has already listed a child when its name is replaced. A link
// at that point may be removed as a leaf, but cannot redirect the descent.
func TestVectorTrashChildChangedAfterListing(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	trash := filepath.Join(dir, legacyVectorTrashPrefix+"test")
	child := filepath.Join(trash, "child")
	if err := os.MkdirAll(child, 0o700); err != nil {
		t.Fatal(err)
	}
	canary := filepath.Join(outside, "witness")
	if err := os.WriteFile(canary, []byte("preserved"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	changed := false
	p := vectorTrashPurge{
		ctx: context.Background(),
		afterList: func(parent *os.File, name string) {
			if parent.Name() != trash || name != "child" {
				return
			}
			if err := os.Remove(child); err != nil {
				t.Fatal(err)
			}
			makeDirLink(t, outside, child)
			changed = true
		},
	}
	if err := p.children(root, true); err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("child was not listed")
	}
	if got, err := os.ReadFile(canary); err != nil || string(got) != "preserved" {
		t.Fatalf("unexpected witness content %q, err %v", got, err)
	}
	if _, err := os.Lstat(trash); !os.IsNotExist(err) {
		t.Fatalf("trash still present: %v", err)
	}
}

// An opened parent can be renamed on Unix. Its children must still be
// addressed through that open directory. Windows pins its name until close.
func TestVectorTrashKeepsOpenedParent(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	trash := filepath.Join(dir, legacyVectorTrashPrefix+"test")
	child := filepath.Join(trash, "child")
	if err := os.MkdirAll(child, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, folder := range []string{child, outside} {
		if err := os.WriteFile(filepath.Join(folder, "witness"), []byte("preserved"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	observed := false
	moved := filepath.Join(trash, "moved")
	p := vectorTrashPurge{
		ctx: context.Background(),
		afterList: func(parent *os.File, name string) {
			if parent.Name() != child || name != "witness" {
				return
			}
			observed = true
			err := os.Rename(child, moved)
			if runtime.GOOS == "windows" {
				if err == nil {
					t.Fatal("renamed directory while its purge handle was open")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			makeDirLink(t, outside, child)
		},
	}
	if err := p.children(root, true); err != nil {
		t.Fatal(err)
	}
	if !observed {
		t.Fatal("opened parent was not enumerated")
	}
	if got, err := os.ReadFile(filepath.Join(outside, "witness")); err != nil || string(got) != "preserved" {
		t.Fatalf("unexpected witness content %q, err %v", got, err)
	}
	if runtime.GOOS != "windows" {
		if _, err := os.Lstat(filepath.Join(moved, "witness")); !os.IsNotExist(err) {
			t.Fatalf("original directory was not used for removal: %v", err)
		}
		if info, ok := legacyVectorDirEntry(child); info == nil || ok {
			t.Fatal("replacement was not left for a later pass")
		}
	}
}

// A canceled deletion leaves the rest for the next writable open.
func TestVectorTrashDeletionResumesAfterCancel(t *testing.T) {
	dir := t.TempDir()
	plantLegacyVectors(t, dir)
	retireLegacyVectors(dir)
	if left := listVectorEntries(t, dir); len(left) != 2 {
		t.Fatalf("after retire: %v", left)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	purgeVectorTrash(ctx, dir)
	if left := listVectorEntries(t, dir); len(left) != 2 {
		t.Fatalf("a canceled deletion removed entries: %v", left)
	}
	s := openNativeTestStore(t, dir, 4, nil)
	defer s.Close()
	waitNoVectorEntries(t, dir)
}

// A read-only open leaves the old index where it is.
func TestReadOnlyOpenLeavesLegacyVectors(t *testing.T) {
	dir := t.TempDir()
	s := openNativeTestStore(t, dir, 4, nil)
	seedNativeFacts(t, s, "ro", 2)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	plantLegacyVectors(t, dir)
	s, err := Open(StoreConfig{DataDir: dir, Embedder: lengthEmbedder{4}, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if left := listVectorEntries(t, dir); len(left) != 2 || left[0] != "vectors" {
		t.Fatalf("read-only open touched the old index: %v", left)
	}
}

// Open leaves a file or symlink named vectors in place.
func TestLegacyVectorsThatIsNotADirectoryStays(t *testing.T) {
	t.Run("file", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "vectors"), []byte("not a dir"), 0o644); err != nil {
			t.Fatal(err)
		}
		s := openNativeTestStore(t, dir, 4, nil)
		seedNativeFacts(t, s, "file", 1)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if info, err := os.Lstat(filepath.Join(dir, "vectors")); err != nil || info.IsDir() {
			t.Fatalf("vectors file moved: %v %v", info, err)
		}
	})
	t.Run("link", func(t *testing.T) {
		dir, outside := t.TempDir(), t.TempDir()
		canary := filepath.Join(outside, "keep.txt")
		if err := os.WriteFile(canary, []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		makeDirLink(t, outside, filepath.Join(dir, "vectors"))
		s := openNativeTestStore(t, dir, 4, nil)
		seedNativeFacts(t, s, "link", 1)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if _, ok := legacyVectorDirEntry(filepath.Join(dir, "vectors")); ok {
			t.Fatal("vectors link was replaced by a directory")
		}
		if left := listVectorEntries(t, dir); len(left) != 1 || left[0] != "vectors" {
			t.Fatalf("vectors link moved: %v", left)
		}
		if _, err := os.Stat(canary); err != nil {
			t.Fatalf("link target damaged: %v", err)
		}
	})
}

// The deletion never follows a link, at the top of a trash entry or
// inside it.
func TestVectorTrashDeletionNeverFollowsLinks(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	canary := filepath.Join(outside, "keep.txt")
	if err := os.WriteFile(canary, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	makeDirLink(t, outside, filepath.Join(dir, legacyVectorTrashPrefix+"link"))
	inner := filepath.Join(dir, legacyVectorTrashPrefix+"dir")
	if err := os.MkdirAll(inner, 0o755); err != nil {
		t.Fatal(err)
	}
	makeDirLink(t, outside, filepath.Join(inner, "escape"))
	purgeVectorTrash(context.Background(), dir)
	if _, err := os.Stat(canary); err != nil {
		t.Fatalf("deletion followed a link: %v", err)
	}
	if _, err := os.Lstat(inner); !os.IsNotExist(err) {
		t.Fatalf("plain trash directory left behind: %v", err)
	}
	if info, ok := legacyVectorDirEntry(filepath.Join(dir, legacyVectorTrashPrefix+"link")); info == nil || ok {
		t.Fatalf("a trash entry that is a link was not left in place: %v", info)
	}
}

// A data directory reached through a linked ancestor is retired too.
func TestLegacyVectorsRetiredThroughLinkedAncestor(t *testing.T) {
	target := t.TempDir()
	link := filepath.Join(t.TempDir(), "linked")
	makeDirLink(t, target, link)
	dir := filepath.Join(link, "store")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	plantLegacyVectors(t, dir)
	s := openNativeTestStore(t, dir, 4, nil)
	defer s.Close()
	waitNoVectorEntries(t, dir)
}

// If a link replaces vectors between checks, Open leaves it in place,
// and the link's target is never deleted.
func TestLegacyVectorsReplacedBetweenChecksStays(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	canary := filepath.Join(outside, "keep.txt")
	if err := os.WriteFile(canary, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "vectors"), 0o755); err != nil {
		t.Fatal(err)
	}
	legacyRetireBetweenChecks = func(path string) {
		if err := os.Remove(path); err != nil {
			t.Error(err)
			return
		}
		makeDirLink(t, outside, path)
	}
	defer func() { legacyRetireBetweenChecks = nil }()
	retireLegacyVectors(dir)
	purgeVectorTrash(context.Background(), dir)
	if left := listVectorEntries(t, dir); len(left) != 1 || left[0] != "vectors" {
		t.Fatalf("replaced entry was retired: %v", left)
	}
	if _, err := os.Stat(canary); err != nil {
		t.Fatalf("link target damaged: %v", err)
	}
}
