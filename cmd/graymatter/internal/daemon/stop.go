package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	netrpc "net/rpc"
	"os"
	"path/filepath"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/angelnicolasc/graymatter/pkg/memory/rpc"
)

// Stop requests shutdown and writes progress and compatibility notices to notices.
// A current daemon must exit. An older one must unpublish and release the store.
// The boolean distinguishes a completed shutdown from an already idle store.
func Stop(ctx context.Context, dir string, notices io.Writer) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	c, err := ConnectNoSpawn(dir)
	if err != nil {
		return false, checkInactiveDaemon(dir, err)
	}
	defer c.Close()

	var pid int
	err = c.CallService(HostServiceName, "ProcessID", &struct{}{}, &pid, 5*time.Second)
	if err != nil {
		var remoteErr netrpc.ServerError
		if !errors.As(err, &remoteErr) || string(remoteErr) != "rpc: can't find method "+HostServiceName+".ProcessID" {
			return false, fmt.Errorf("identify daemon before shutdown: %w", err)
		}
		if err := stopOlderDaemon(ctx, c, notices); err != nil {
			return false, err
		}
		const note = "daemon: the older daemon does not report its process ID. The store lock is free. Process exit was not verified."
		if _, err := fmt.Fprintln(notices, note); err != nil {
			return false, fmt.Errorf("store released but could not report the limit of shutdown verification: %w", err)
		}
		return true, nil
	}
	if pid <= 0 {
		return false, errors.New("cannot identify the daemon process; check daemon status before stopping it")
	}
	// Arm the watch before the shutdown request, while the connected
	// daemon can still answer. A reused PID cannot extend this wait.
	process, err := watchProcess(pid)
	if errors.Is(err, errors.ErrUnsupported) {
		if shutErr := c.Shutdown(); shutErr != nil {
			return false, fmt.Errorf("shutdown: %w", shutErr)
		}
		return false, fmt.Errorf("shutdown requested; could not confirm process exit: %w", err)
	}
	if err != nil {
		return false, fmt.Errorf("watch daemon process %d: %w", pid, err)
	}
	defer process.close()
	if err := c.Shutdown(); err != nil {
		return false, fmt.Errorf("shutdown: %w", err)
	}
	if err := waitForStop(ctx, process.exited, notices); err != nil {
		return false, fmt.Errorf("wait for daemon process %d to exit: %w", pid, err)
	}
	if err := checkStoreReleased(c.DataDir()); err != nil {
		return false, fmt.Errorf("daemon exited: %w", err)
	}
	return true, nil
}

func checkInactiveDaemon(dir string, dialErr error) error {
	if err := checkStoreReleased(dir); err != nil {
		return fmt.Errorf("cannot confirm daemon shutdown: %w", err)
	}
	discovery := rpc.DiscoveryFilePath(dir)
	if errors.Is(dialErr, rpc.ErrInvalidDiscovery) {
		return fmt.Errorf("cannot confirm daemon shutdown: %w. You can remove the discovery file %s only after confirming that no GrayMatter process is running", dialErr, discovery)
	}
	if errors.Is(dialErr, net.ErrClosed) {
		if _, err := os.Lstat(discovery); errors.Is(err, os.ErrNotExist) {
			return nil
		}
	}
	// Only a dial failure proves there was no listener. An error from an
	// established connection (including authentication) must remain an error.
	var op *net.OpError
	if errors.As(dialErr, &op) && op.Op == "dial" && (errors.Is(op, errConnectionRefused) || errors.Is(op, os.ErrNotExist)) {
		return nil // A stale PID may now belong to an unrelated process.
	}
	return fmt.Errorf("cannot confirm daemon shutdown: %w", dialErr)
}

// Older daemons may have failed to update the PID file. Request shutdown
// over the live connection, but never wait on or attest to an unverified PID.
func stopOlderDaemon(ctx context.Context, c *Client, notices io.Writer) error {
	if err := c.Shutdown(); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, connectBudget)
	defer cancel()
	err := waitForStop(ctx, func() (bool, error) {
		_, err := os.Lstat(rpc.DiscoveryFilePath(c.DataDir()))
		if err == nil {
			return false, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		err = checkStoreReleased(c.DataDir())
		if errors.Is(err, bolt.ErrTimeout) {
			return false, nil
		}
		return err == nil, err
	}, notices)
	if err != nil {
		return fmt.Errorf("shutdown requested; could not confirm the older daemon released the store: %w", err)
	}
	return nil
}

type processWatch struct {
	exited func() (bool, error)
	close  func() error
}

func waitForStop(ctx context.Context, exited func() (bool, error), notices io.Writer) error {
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	noticeAt := time.Now().Add(2 * time.Second)
	for {
		done, err := exited()
		if done || err != nil {
			return err
		}
		if !noticeAt.IsZero() && !time.Now().Before(noticeAt) {
			fmt.Fprintln(notices, "daemon: waiting for in-flight work to finish (Ctrl-C stops waiting while the daemon keeps shutting down)")
			noticeAt = time.Time{}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// Probe the same exclusive file lock as bbolt, without creating a file or
// opening the database for writes. Closing the descriptor releases the lock.
func checkStoreReleased(dir string) error {
	file, err := os.Open(filepath.Join(dir, "gray.db"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open store to check its lock: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("cannot check store lock: %s is not a regular file", file.Name())
	}
	if err := tryStoreLock(file); err != nil {
		if errors.Is(err, bolt.ErrTimeout) {
			return fmt.Errorf("another process holds the store lock; close its clients before copying the store: %w", err)
		}
		return fmt.Errorf("check store lock: %w", err)
	}
	return nil
}
