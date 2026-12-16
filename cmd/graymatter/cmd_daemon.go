package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"time"

	"github.com/spf13/cobra"

	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/daemon"
	"github.com/angelnicolasc/graymatter/pkg/memory/rpc"
)

func daemonCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "daemon",
		Short: "Manage the GrayMatter store daemon",
		Long: `The daemon is the single owner of the bbolt store for a data directory.
Every other graymatter process (TUI, MCP server, CLI commands) connects to
it over a local endpoint, which is what lets them run concurrently — bbolt
itself allows only one writer process.

You normally never run these commands by hand: clients start the daemon on
demand and it exits on its own after sitting idle. They exist for service
managers (systemd/launchd), debugging, and forced restarts.`,
	}
	cmd.AddCommand(daemonRunCmd(), daemonStatusCmd(), daemonStopCmd())
	return cmd
}

func daemonRunCmd() *cobra.Command {
	var (
		idleExit  time.Duration
		kg        bool
		startedBy string
		policy    daemon.PausePolicy
	)

	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run the store daemon in the foreground",
		Long: `Runs the daemon in the foreground until stopped (signal, ` + "`daemon stop`" + `,
or idle-exit). Acquires the store write lock strictly: if another process
holds it, the daemon fails fast instead of degrading to read-only.

Client processes spawn this automatically with --idle-exit ` + daemon.DefaultIdleExit.String() + `.
For service-manager setups, run it yourself with --idle-exit 0.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return daemon.Run(daemon.RunOptions{
				DataDir:     dataDir,
				IdleExit:    idleExit,
				KG:          kg,
				StartedBy:   startedBy,
				PausePolicy: policy,
			})
		},
	}
	cmd.Flags().DurationVar(&idleExit, "idle-exit", daemon.DefaultIdleExit,
		"exit after this long with no clients and no traffic (0 = never)")
	cmd.Flags().BoolVar(&kg, "kg", false,
		"enable knowledge-graph auto-population (entities and co-mention edges during consolidation)")
	cmd.Flags().StringVar(&startedBy, "started-by", "", "project ID that started the daemon")
	cmd.Flags().BoolVar(&policy.Client, "client-start", false, "started by a store client")
	cmd.Flags().StringVar(&policy.Owner, "pause-owner", "", "process that recorded the observed pause")
	cmd.Flags().BoolVar(&policy.ResumePaused, "resume-paused", false, "resume the observed pause")
	cmd.Flags().StringVar(&policy.ExplicitFamily, "resume-family", "", "requested replacement provider family")
	for _, name := range []string{"started-by", "client-start", "pause-owner", "resume-paused", "resume-family"} {
		_ = cmd.Flags().MarkHidden(name)
	}
	return cmd
}

func daemonStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show whether a daemon is serving this data directory",
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := daemon.ConnectNoSpawn(dataDir)
			if err != nil {
				if progress := openingDiagnostic(dataDir); progress != nil {
					return printOpening(cmd, progress)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "daemon: not running (dir %s)\n", dataDir)
				if pid := daemon.ReadPIDFile(dataDir); pid != 0 {
					fmt.Fprintf(cmd.OutOrStdout(), "  stale pid file: %d (daemon likely crashed; safe to ignore)\n", pid)
				}
				return nil
			}
			defer func() { _ = c.Close() }()

			addr, _ := rpc.DiscoveryAddr(c.DataDir())
			fmt.Fprintf(cmd.OutOrStdout(), "daemon: running\n  dir:  %s\n  addr: %s\n", c.DataDir(), addr)
			if pid := daemon.ReadPIDFile(c.DataDir()); pid != 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "  pid:  %d\n", pid)
			}
			if check := connectedDaemonConfig(cmd.Context(), c); check != nil {
				fmt.Fprintf(cmd.OutOrStdout(), "  %s: %s (%s)\n", check.Name, check.Status, check.Detail)
				if check.Hint != "" {
					fmt.Fprintln(cmd.OutOrStdout(), "  "+check.Hint)
				}
			}
			return nil
		},
	}
}

func daemonStopCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "stop",
		Short: "Stop the daemon and wait for it to release the store and exit",
		Long: `Request a graceful shutdown and wait for the daemon process to exit
and the store lock to be released. For an older daemon that cannot identify
its process, stop waits for its discovery file to disappear and the store
lock to become available. A notice reports this level of verification.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			parent := cmd.Context()
			if parent == nil {
				parent = context.Background()
			}
			ctx, cancel := signal.NotifyContext(parent, os.Interrupt)
			defer cancel()
			stopped, opening, err := daemon.StopWithOpening(ctx, dataDir, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			switch opening.Phase {
			case "paused", "failed":
				return printOpening(cmd, &daemon.OpenDeferredError{State: opening})
			}
			if !stopped {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "daemon: not running (dir %s)\n", dataDir)
			} else if !quiet {
				_, err = fmt.Fprintln(cmd.OutOrStdout(), "daemon: stopped")
			}
			return err
		},
	}
}

// Opening diagnostics never start a writer. A ready record can outlive the
// opening on platforms where an active reader delays file removal.
func openingDiagnostic(dir string) *daemon.OpenDeferredError {
	state, err := daemon.ReadOpenProgress(dir)
	if err != nil || state.Phase == "ready" {
		return nil
	}
	return &daemon.OpenDeferredError{State: state}
}

func printOpening(cmd *cobra.Command, opening *daemon.OpenDeferredError) error {
	if jsonOut {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
			Opening daemon.OpenState `json:"opening"`
			Message string           `json:"message"`
		}{opening.State, opening.Error()})
	}
	_, err := fmt.Fprintln(cmd.OutOrStdout(), opening.Error())
	return err
}
