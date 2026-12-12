// Package procidentity identifies a particular lifetime of an OS process.
package procidentity

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
)

type Info struct {
	Started int64
	Live    bool
}

func bootStartToken(bootID string, start uint64) int64 {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d", bootID, start)))
	return int64(binary.BigEndian.Uint64(sum[:8]) >> 1)
}
