package server

import (
	"context"
	"maps"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/surface"
)

// Caller returns what the window told this server about its client, for a request of that window which names the surface named. A
// window that declared nothing, and a caller with no window, give the surface alone.
func (w *Windows) Caller(window, named string) surface.Client {
	caller := surface.Client{Surface: named}
	if w == nil || window == "" {
		return caller
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if c := w.clients[window]; c != nil {
		if c.labeled {
			caller.Kind = c.label.Kind
		}
		caller.Features = slices.Sorted(maps.Keys(c.features))
	}
	return caller
}

// Caller returns what the calling window told this server about its client, for a request that names the surface named.
func (s *Server) Caller(ctx context.Context, named string) surface.Client {
	if s == nil {
		return surface.Client{Surface: named}
	}
	return s.Windows.Caller(WindowID(ctx), named)
}
