package mcp

import (
	"context"
	"time"
)

// InitializeStoreTimeout leaves time for transport setup within a ten-second
// MCP client startup timeout. Both the open and the empty-store check share it.
const InitializeStoreTimeout = 8 * time.Second

type startupInspection struct {
	done   chan struct{}
	result startupDescription
}

type startupDescription struct {
	text     string
	warnings []string
}

// An already open store can lose its daemon while checking a namespace. The
// checkpoint and list methods may then block on reconnection. Share at most
// one inspection across initialize requests and let the handshake time out.
func (s *Server) inspectForInitialize(ctx context.Context, inspect func() startupDescription) (startupDescription, bool) {
	if ctx.Err() != nil {
		return startupDescription{}, false
	}
	s.inspectionMu.Lock()
	p := s.inspection
	if p == nil {
		p = &startupInspection{done: make(chan struct{})}
		s.inspection = p
		go func() {
			p.result = inspect()
			s.inspectionMu.Lock()
			s.inspection = nil
			close(p.done)
			s.inspectionMu.Unlock()
		}()
	}
	s.inspectionMu.Unlock()
	select {
	case <-ctx.Done():
		return startupDescription{}, false
	case <-p.done:
		return p.result, ctx.Err() == nil
	}
}

// WaitForInspection drains any in-flight store read before closing its backend.
func (s *Server) WaitForInspection() {
	s.inspectionMu.Lock()
	p := s.inspection
	s.inspectionMu.Unlock()
	if p != nil {
		<-p.done
	}
}
