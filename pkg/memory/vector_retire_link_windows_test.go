//go:build windows

package memory

import (
	"os/exec"
	"testing"
)

// makeDirLink creates a directory junction, the link Windows users get without
// extra privileges.
func makeDirLink(t *testing.T, target, link string) {
	t.Helper()
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J %s %s: %v: %s", link, target, err, out)
	}
}
