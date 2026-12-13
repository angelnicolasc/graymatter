//go:build !windows

package memory

import (
	"os"
	"testing"
)

// makeDirLink creates a symlink to a directory.
func makeDirLink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink %s -> %s: %v", link, target, err)
	}
}
