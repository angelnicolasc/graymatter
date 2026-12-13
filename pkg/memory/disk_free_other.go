//go:build !linux && !darwin && !freebsd && !windows

package memory

import "errors"

// diskFreeBytes is not measured on this platform, so the vector migration
// does not run and the native index builds from the facts' JSON.
func diskFreeBytes(string) (uint64, error) {
	return 0, errors.New("free disk space is not measured on this platform")
}
