package memory

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Up to 0.21.0 the native index lived under vectors/, and a failed recovery
// left vectors.quarantine-* next to it. The index is now rebuilt from gray.db,
// so the store no longer reads those directories. A writable open renames
// them to vectors.trash-* in the same directory. A background pass deletes
// them after Open returns.
const (
	legacyVectorsDir        = "vectors"
	legacyQuarantinePrefix  = "vectors.quarantine-"
	legacyVectorTrashPrefix = "vectors.trash-"
)

// legacyVectorDirEntry reports whether the entry itself, not what it points
// to, is a plain directory. A symlink fails, and so does a Windows junction:
// Go 1.23 and later report it as ModeIrregular without ModeDir. A directory
// with another kind of reparse point keeps ModeDir and passes.
func legacyVectorDirEntry(path string) (os.FileInfo, bool) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, false
	}
	return info, info.IsDir() && info.Mode()&os.ModeSymlink == 0
}

// legacyRetireBetweenChecks, when a test sets it, runs between the two checks
// of an entry. Production never sets it.
var legacyRetireBetweenChecks func(path string)

// retireLegacyVectors renames vectors/ and every vectors.quarantine-* in
// dataDir to vectors.trash-*. A failure is logged and never fails Open: the
// directories are derived data that nothing reads.
func retireLegacyVectors(dataDir string) {
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		log.Printf("graymatter: cannot list %s to retire the old vector index: %v", dataDir, err)
		return
	}
	stamp := time.Now().UTC().Format("20060102T150405.000000000")
	for i, e := range entries {
		name := e.Name()
		if name != legacyVectorsDir && !strings.HasPrefix(name, legacyQuarantinePrefix) {
			continue
		}
		path := filepath.Join(dataDir, name)
		first, ok := legacyVectorDirEntry(path)
		if !ok {
			if first != nil {
				log.Printf("graymatter: left %s in place: it is not a plain directory", path)
			}
			continue
		}
		if legacyRetireBetweenChecks != nil {
			legacyRetireBetweenChecks(path)
		}
		// Check the entry again right before the rename. On Windows SameFile
		// opens the path when it compares, so there the repeated mode check
		// and a deletion that never follows a link are what protect.
		second, ok := legacyVectorDirEntry(path)
		if !ok || !os.SameFile(first, second) {
			log.Printf("graymatter: left %s in place: it changed while being retired", path)
			continue
		}
		trash := filepath.Join(dataDir, fmt.Sprintf("%s%s-%d", legacyVectorTrashPrefix, stamp, i))
		if err := os.Rename(path, trash); err != nil {
			log.Printf("graymatter: could not retire %s: %v", path, err)
		}
	}
}

// purgeVectorTrash opens the effective data directory once, including when a
// user reaches it through a linked ancestor. All subsequent lookups are
// relative to open directories.
func purgeVectorTrash(ctx context.Context, dataDir string) {
	if ctx.Err() != nil {
		return
	}
	root, err := os.Open(dataDir)
	if err != nil {
		log.Printf("graymatter: cannot open %s to delete the old vector index: %v", dataDir, err)
		return
	}
	defer root.Close()
	p := vectorTrashPurge{ctx: ctx}
	if err := p.children(root, true); err != nil && ctx.Err() == nil {
		log.Printf("graymatter: cannot list %s to delete the old vector index: %v", dataDir, err)
	}
}

type vectorTrashPurge struct {
	ctx context.Context
	// afterList lets tests change a single directory entry at a known point.
	afterList func(parent *os.File, name string)
}

func (p *vectorTrashPurge) children(parent *os.File, root bool) error {
	for {
		if err := p.ctx.Err(); err != nil {
			return err
		}
		names, readErr := parent.Readdirnames(128)
		for _, name := range names {
			if err := p.ctx.Err(); err != nil {
				return err
			}
			if root && !strings.HasPrefix(name, legacyVectorTrashPrefix) {
				continue
			}
			if p.afterList != nil {
				p.afterList(parent, name)
			}
			err := p.remove(parent, name, root)
			if err == nil || errors.Is(err, os.ErrNotExist) {
				continue
			}
			if !root || p.ctx.Err() != nil {
				return err
			}
			log.Printf("graymatter: left %s in place: %v", filepath.Join(parent.Name(), name), err)
		}
		if readErr == io.EOF {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}
