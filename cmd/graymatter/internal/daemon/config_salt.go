package daemon

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
)

type configSalt [32]byte

func readConfigSalt(dir string) (configSalt, error) {
	var salt configSalt
	name := filepath.Join(dir, "config.salt")
	info, err := os.Lstat(name)
	if err != nil {
		return salt, err
	}
	if !info.Mode().IsRegular() || info.Size() != int64(len(salt)) ||
		(runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return salt, errors.New("invalid configuration salt")
	}
	f, err := os.Open(name)
	if err != nil {
		return salt, err
	}
	defer f.Close()
	current, err := f.Stat()
	if err != nil || !os.SameFile(info, current) {
		return salt, errors.New("configuration salt changed")
	}
	_, err = io.ReadFull(f, salt[:])
	return salt, err
}

// Link publishes the complete file without replacing another process's
// winner. Readers never observe a partially written salt.
func ensureConfigSalt(dir string) (configSalt, error) {
	salt, err := readConfigSalt(dir)
	if !errors.Is(err, os.ErrNotExist) {
		return salt, err
	}
	if _, err := rand.Read(salt[:]); err != nil {
		return configSalt{}, err
	}
	f, err := os.CreateTemp(dir, ".config-salt-*")
	if err != nil {
		return configSalt{}, err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(salt[:]); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err != nil {
		return configSalt{}, err
	} else if closeErr != nil {
		return configSalt{}, closeErr
	}
	if err := os.Link(f.Name(), filepath.Join(dir, "config.salt")); err != nil && !errors.Is(err, os.ErrExist) {
		return configSalt{}, err
	}
	return readConfigSalt(dir)
}

func (salt configSalt) fingerprint(value string) string {
	if value == "" {
		return ""
	}
	mac := hmac.New(sha256.New, salt[:])
	mac.Write([]byte(value))
	return hex.EncodeToString(mac.Sum(nil)[:8])
}
