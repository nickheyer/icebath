package server

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/surface"
)

// declaring is a window tracker that knows what each window declared about its client.
type declaring interface {
	Caller(window, named string) surface.Client
}

// caller returns what the calling window declared about its client, for a command sent on the surface named. A caller with no window,
// such as a chat platform, gives the surface alone.
func (a *Agent) caller(ctx context.Context, named string) surface.Client {
	if windows, ok := a.windows().(declaring); ok {
		return windows.Caller(server.WindowID(ctx), named)
	}
	return surface.Client{Surface: named}
}
