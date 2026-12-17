package main

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"

	graymatter "github.com/angelnicolasc/graymatter"
	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/configwarnings"
	"github.com/angelnicolasc/graymatter/cmd/graymatter/internal/daemon"
	"github.com/angelnicolasc/graymatter/pkg/memory"
)

type daemonProjectKey struct{}

func withDaemonProject(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, daemonProjectKey{}, id)
}

func daemonProject(ctx context.Context) string {
	id, _ := ctx.Value(daemonProjectKey{}).(string)
	return id
}

type commandNotices struct {
	mu   sync.Mutex
	seen map[string]bool
}

// Keep simultaneous differences on one line, including a reconnect that
// repeats some, but not all, of a previous connection's warnings.
func (n *commandNotices) line(groups ...[]string) string {
	n.mu.Lock()
	defer n.mu.Unlock()
	var fresh []string
	for _, group := range groups {
		for _, warning := range group {
			if warning == "" || n.seen[warning] {
				continue
			}
			if n.seen == nil {
				n.seen = make(map[string]bool)
			}
			n.seen[warning] = true
			fresh = append(fresh, warning)
		}
	}
	return strings.Join(fresh, " ")
}

func (n *commandNotices) write(groups ...[]string) {
	if line := n.line(groups...); line != "" {
		fmt.Fprintln(os.Stderr, "graymatter:", line)
	}
}

type connectionConfig struct {
	report  daemon.ConfigReport
	notices *commandNotices
	quiet   bool
}

func checkedStore(ctx context.Context, client *daemon.Client, notices *commandNotices, quiet, readOnly bool) (cliStore, error) {
	report, err := daemon.CheckConfig(ctx, client, client.DataDir(), readOnly)
	if err == nil && report.Conflict != nil {
		err = report.Conflict
	}
	if err != nil {
		_ = client.Close()
		return nil, err
	}
	warnOlderDaemon(client)
	// An extraction difference applies only to operations that use the
	// extractor. Group the notices there, or report just the general ones
	// on close if this connection never needs extraction.
	if !quiet && len(report.Extraction) == 0 {
		notices.write(report.Warnings)
	}
	return daemonStore{Client: client, config: &connectionConfig{report, notices, quiet}}, nil
}

func (d daemonStore) Close() error {
	if d.config != nil && !d.config.quiet && len(d.config.report.Extraction) != 0 {
		d.config.notices.write(d.config.report.Warnings)
	}
	return d.Client.Close()
}

func (d daemonStore) DaemonConfigWarnings() []string {
	if d.config == nil {
		return nil
	}
	return slices.Clone(d.config.report.Warnings)
}

func (r *reconnectingStore) DaemonConfigWarnings() []string {
	return configwarnings.FromStore(r.snapshot())
}

func (d daemonStore) extraction(ctx context.Context) {
	if d.config == nil || len(d.config.report.Extraction) == 0 {
		return
	}
	warnings := d.config.report.Extraction
	if !reportExtractionWarnings(ctx, warnings) && !d.config.quiet {
		d.config.notices.write(d.config.report.Warnings, warnings)
	}
}

func (d daemonStore) Remember(ctx context.Context, agentID, text string) error {
	d.extraction(ctx)
	return d.Client.Remember(ctx, agentID, text)
}

func (d daemonStore) PutReturningFact(ctx context.Context, agentID, text string) (memory.Fact, error) {
	d.extraction(ctx)
	return d.Client.PutReturningFact(ctx, agentID, text)
}

func (d daemonStore) PutWithOptionalIdentity(ctx context.Context, agentID, text string, opts memory.WriteOptions) (memory.Fact, error) {
	d.extraction(ctx)
	return d.Client.PutWithOptionalIdentity(ctx, agentID, text, opts)
}

func (d daemonStore) PutWithOptionsReturningFact(ctx context.Context, agentID, text string, opts memory.WriteOptions) (memory.Fact, error) {
	d.extraction(ctx)
	return d.Client.PutWithOptionsReturningFact(ctx, agentID, text, opts)
}

func (d daemonStore) ReviseWithOptions(ctx context.Context, agentID, target, text string, opts memory.WriteOptions) (memory.Fact, error) {
	d.extraction(ctx)
	return d.Client.ReviseWithOptions(ctx, agentID, target, text, opts)
}

func (d daemonStore) ReviseFactsWithOptions(ctx context.Context, agentID, text string, opts memory.WriteOptions, victims ...memory.Fact) (memory.Fact, error) {
	d.extraction(ctx)
	return d.Client.ReviseFactsWithOptions(ctx, agentID, text, opts, victims...)
}

func (d daemonStore) Consolidate(ctx context.Context, agentID string) error {
	d.extraction(ctx)
	return d.Client.Consolidate(ctx, agentID)
}

func (d daemonStore) RecallExplain(ctx context.Context, agentID, query string, topK int) ([]memory.RecallReceipt, error) {
	d.extraction(ctx)
	return d.Client.RecallExplain(ctx, agentID, query, topK)
}

func (d daemonStore) RecallExplainWithOptions(ctx context.Context, agentID, query string, topK int, opts memory.RecallOptions) (memory.RecallExplainResult, error) {
	d.extraction(ctx)
	return d.Client.RecallExplainWithOptions(ctx, agentID, query, topK, opts)
}

func checkDiagnosticConfig(ctx context.Context, client *daemon.Client) error {
	report, err := daemon.CheckConfig(ctx, client, client.DataDir(), true)
	if err != nil {
		return err
	}
	if report.Conflict != nil {
		return report.Conflict
	}
	new(commandNotices).write(report.Warnings)
	return nil
}

// Keep the existing report layout for older daemons and offline stores.
func checkDaemonConfig(dir string) *checkResult {
	if err := daemon.ValidateEmbedding(graymatter.DefaultConfig()); err != nil {
		return &checkResult{Name: "daemon-config", Status: "fail", Detail: err.Error()}
	}
	if doctorDBLeaf(dir) != nil {
		return nil
	}
	client, err := daemon.ConnectNoSpawn(dir)
	if err != nil {
		return nil
	}
	defer client.Close()
	return connectedDaemonConfig(context.Background(), client)
}

func daemonConfigResult(report daemon.ConfigReport) *checkResult {
	if report.Detail == "" {
		return nil
	}
	c := &checkResult{Name: "daemon-config", Status: "ok", Detail: report.Detail}
	if report.Conflict != nil {
		c.Status, c.Hint = "fail", report.Conflict.Error()
	} else if report.Unverified || len(report.Warnings) > 0 || len(report.Extraction) > 0 {
		c.Status = "warn"
	}
	return c
}
