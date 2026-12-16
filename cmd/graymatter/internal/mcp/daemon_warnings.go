package mcp

import (
	"context"
	"slices"
	"strings"
	"sync"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// A shared HTTP server can have many independent sessions. Keep an in-flight
// request's ledger even if the session closes before the handler returns.
type sessionWarnings struct {
	sessions sync.Map // session ID -> *warningLedger
}

func (w *sessionWarnings) forSession(ctx context.Context) *warningLedger {
	var id string
	if session := server.ClientSessionFromContext(ctx); session != nil {
		id = session.SessionID()
	}
	ledger, ok := w.sessions.Load(id)
	if !ok {
		ledger, _ = w.sessions.LoadOrStore(id, &warningLedger{})
	}
	return ledger.(*warningLedger)
}

func (w *sessionWarnings) forget(_ context.Context, session server.ClientSession) {
	w.sessions.Delete(session.SessionID())
}

type warningLedger struct {
	mu   sync.Mutex
	seen map[string]bool
}

// Only public diagnostic text belongs here. Never retain key material or
// fingerprints in a session to tell two warnings apart.
func (l *warningLedger) take(ctx context.Context, warnings []string) string {
	if len(warnings) == 0 {
		return ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if ctx.Err() != nil {
		return ""
	}
	if l.seen == nil {
		l.seen = make(map[string]bool)
	}
	var fresh []string
	for _, warning := range warnings {
		if warning != "" && !l.seen[warning] {
			l.seen[warning] = true
			fresh = append(fresh, warning)
		}
	}
	return strings.Join(fresh, "\n")
}

func (l *warningLedger) appendTo(ctx context.Context, result *mcp.CallToolResult, warnings []string) *mcp.CallToolResult {
	note := l.take(ctx, warnings)
	if note == "" {
		return result
	}
	out := *result
	out.Content = append(slices.Clip(result.Content), mcp.NewTextContent(note))
	return &out
}
