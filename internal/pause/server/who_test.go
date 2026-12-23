package server

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
)

// TestAStopFromThisComputerIsRecordedAsTheUsers verifies that a stop names a client with a local ticket as the user.
func TestAStopFromThisComputerIsRecordedAsTheUsers(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	if got := who(context.Background()); got != "an icebath client on another computer" {
		t.Errorf("who(a password client) = %q, want an icebath client on another computer", got)
	}
	// The check runs on the test server's request goroutine, so it reports with Errorf, never Fatal.
	servertest.Ticketed(t, cfg)("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		if got := who(ctx); got != "you in your icebath client" {
			t.Errorf("who(a local program with a ticket from the control channel) = %q, want you in your icebath client", got)
		}
	})
}
