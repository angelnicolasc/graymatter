//go:build linux || darwin || freebsd

package memory

import "golang.org/x/sys/unix"

// diskFreeBytes returns the bytes available to this process on the volume
// that holds dir (statfs f_bavail, which excludes the blocks reserved for the
// superuser).
func diskFreeBytes(dir string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}
