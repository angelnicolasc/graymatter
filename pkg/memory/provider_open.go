package memory

import (
	"errors"
	"os"

	bolt "go.etcd.io/bbolt"
)

// ErrStoreCreated means another opener initialized the store during
// automatic selection. Retry Open to select against the stored identity.
var ErrStoreCreated = errors.New("store created concurrently, retry opening it")

// bbolt normally requests creation before locking. Try the existing file
// first and reserve creation for a validated choice. bbolt retains this
// opener for backups, which must keep their original flags and modes.
func createOnlyAfterProviderSelection(prepare func() error) func(string, int, os.FileMode) (*os.File, error) {
	return func(name string, flags int, mode os.FileMode) (*os.File, error) {
		// Only bbolt's initial call may choose a provider. No callback
		// remains by the time readers can make concurrent copies.
		selectProvider := prepare
		if selectProvider != nil {
			prepare = nil
			flags &^= os.O_CREATE
		}
		creating := false
		for {
			file, err := os.OpenFile(name, flags, mode)
			switch {
			case creating && errors.Is(err, os.ErrExist):
				return nil, ErrStoreCreated
			case !creating && selectProvider != nil && errors.Is(err, os.ErrNotExist):
				if err := selectProvider(); err != nil {
					return nil, err
				}
				flags |= os.O_CREATE | os.O_EXCL
				creating = true
			default:
				return file, err
			}
		}
	}
}

func verifyNewStore(db *bolt.DB) error {
	return db.View(func(tx *bolt.Tx) error {
		if k, _ := tx.Cursor().First(); k != nil {
			return ErrStoreCreated
		}
		return nil
	})
}
