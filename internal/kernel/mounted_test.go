package kernel

import (
	"context"
	"slices"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
)

// mountedMethods composes the server the icebath program runs, on a settings folder of the test's own, and returns the spec of every
// RPC its Connect server mounts, in the order the services registered them. Every test that walks the composed server's RPCs reads
// them here.
func mountedMethods(t *testing.T) []connect.Spec {
	t.Helper()
	return slices.Collect(composedServer(t).Services().Specs())
}

// composedServer composes the server the icebath program runs, on a settings folder of the test's own, and returns it.
func composedServer(t *testing.T) *server.Server {
	t.Helper()
	dir := isolateKernelEnv(t)
	ctx, end := context.WithCancel(t.Context())
	cfg := config.New(dir)
	prog := Compose(ctx, end, cfg)
	t.Cleanup(func() { within(t, "Stop()", func() { _ = prog.Stop() }) })
	t.Cleanup(end)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use(profile.Default); err != nil {
		t.Fatal(err)
	}
	return prog.Server
}
