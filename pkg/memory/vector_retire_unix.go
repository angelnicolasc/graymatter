//go:build unix

package memory

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"

	"golang.org/x/sys/unix"
)

func (p *vectorTrashPurge) remove(parent *os.File, name string, top bool) error {
	defer runtime.KeepAlive(parent)
	pfd := int(parent.Fd())
	var entry unix.Stat_t
	if err := unix.Fstatat(pfd, name, &entry, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if entry.Mode&unix.S_IFMT != unix.S_IFDIR {
		if top {
			return errors.New("not a plain directory")
		}
		if err := p.ctx.Err(); err != nil {
			return err
		}
		// A replacement directory cannot be unlinked with zero flags.
		return unix.Unlinkat(pfd, name, 0)
	}
	fd, err := unix.Openat(pfd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	dir := os.NewFile(uintptr(fd), filepath.Join(parent.Name(), name))
	defer dir.Close()
	var pinned unix.Stat_t
	if err := unix.Fstat(fd, &pinned); err != nil {
		return err
	}
	if pinned.Dev != entry.Dev || pinned.Ino != entry.Ino {
		return errors.New("directory changed before opening")
	}
	if err := p.children(dir, false); err != nil {
		return err
	}
	if err := unix.Fstatat(pfd, name, &entry, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if pinned.Dev != entry.Dev || pinned.Ino != entry.Ino {
		return errors.New("directory changed before removal")
	}
	if err := p.ctx.Err(); err != nil {
		return err
	}
	// AT_REMOVEDIR never follows a link substituted after the identity check.
	return unix.Unlinkat(pfd, name, unix.AT_REMOVEDIR)
}
