package main

import (
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/daemon"
)

// olderDaemonMessage tells the user that the daemon serving this command
// predates the in-memory vector index: it still reads vectors/, so a store
// restored from gray.db alone loses semantic search there (issue #152).
const olderDaemonMessage = "graymatter: the running daemon is from an older version that still serves recall from vectors/. " +
	"Run `graymatter daemon stop`; the next command starts this version."

var (
	olderDaemonOnce   sync.Once
	olderDaemonWriter io.Writer = os.Stderr
)

// olderDaemonReporter is implemented by a daemon connection.
type olderDaemonReporter interface{ OlderDaemon() bool }

var _ olderDaemonReporter = (*daemon.Client)(nil)

// warnOlderDaemon prints olderDaemonMessage once per process when the daemon
// on c did not advertise the in-memory vector index. The command goes on.
func warnOlderDaemon(c olderDaemonReporter) {
	if c == nil || !c.OlderDaemon() {
		return
	}
	olderDaemonOnce.Do(func() {
		fmt.Fprintln(olderDaemonWriter, olderDaemonMessage)
	})
}
