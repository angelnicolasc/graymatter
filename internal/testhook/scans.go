// Package testhook shares test instrumentation across the store and daemon.
package testhook

import "sync/atomic"

var scans atomic.Pointer[atomic.Int64]

// CountCanonicalFacts counts scans in the current process. Use it only in
// sequential tests and call stop before the next test starts.
func CountCanonicalFacts() (count func() int64, stop func()) {
	n := new(atomic.Int64)
	scans.Store(n)
	return n.Load, func() { scans.Store(nil) }
}

// CanonicalFactsScan records one call to canonicalFactsTx when enabled.
func CanonicalFactsScan() {
	if n := scans.Load(); n != nil {
		n.Add(1)
	}
}
