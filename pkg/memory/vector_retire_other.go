//go:build !unix && !windows

package memory

import (
	"errors"
	"os"
)

func (p *vectorTrashPurge) remove(parent *os.File, name string, top bool) error {
	return errors.ErrUnsupported
}
