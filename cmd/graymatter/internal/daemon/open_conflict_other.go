//go:build !windows

package daemon

func progressRemovalConflict(error) bool { return false }
