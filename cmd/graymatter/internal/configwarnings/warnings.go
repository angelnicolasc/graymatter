// Package configwarnings collects public daemon diagnostics for one operation.
package configwarnings

import (
	"context"
	"slices"
	"sync"
)

// FromStore returns connection-wide warnings without requiring an in-process
// store to implement daemon diagnostics.
func FromStore(store any) []string {
	if source, ok := store.(interface{ DaemonConfigWarnings() []string }); ok {
		return source.DaemonConfigWarnings()
	}
	return nil
}

type extractionKey struct{}

// WithExtraction binds warnings to the request that actually uses extraction.
// A different session sharing the same connection must not inherit them.
func WithExtraction(ctx context.Context, report func([]string)) context.Context {
	return context.WithValue(ctx, extractionKey{}, report)
}

// ReportExtraction reports whether this operation has a warning receiver.
func ReportExtraction(ctx context.Context, warnings []string) bool {
	report, _ := ctx.Value(extractionKey{}).(func([]string))
	if report == nil {
		return false
	}
	report(warnings)
	return true
}

// Collector preserves the order of distinct warnings across batched writes.
type Collector struct {
	mu       sync.Mutex
	warnings []string
}

func (c *Collector) Add(warnings []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, warning := range warnings {
		if warning != "" && !slices.Contains(c.warnings, warning) {
			c.warnings = append(c.warnings, warning)
		}
	}
}

func (c *Collector) List() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.warnings)
}
