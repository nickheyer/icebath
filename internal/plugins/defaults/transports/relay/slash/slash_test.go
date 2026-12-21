package slash

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	relayconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/relay/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// TestTurningTheRelayOnIsKeptToTheUser verifies that /relay on, which serves the profile's model accounts to the programs holding its
// keys, is refused to a sender who may not lower a protection (tools.GuardOf) before anything is written, and that /relay off stays open
// to that sender.
func TestTurningTheRelayOnIsKeptToTheUser(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	relayconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	profile := cfg.In("default")
	c := commands{}
	const shared = "This session is shared with everyone in this chat, so protections cannot be turned off here."
	guarded := tools.WithGuard(context.Background(), shared)
	if said, err := c.run(guarded, &slash.Call{Argument: "on", Platform: "telegram", Config: profile}); err == nil ||
		!strings.Contains(err.Error(), shared) {
		t.Errorf("/relay on from a guarded sender = %q, %v, want it refused", said, err)
	}
	if profile.GetBool(relayconfig.Enabled) {
		t.Fatal("a refused /relay on turned the relay on")
	}
	if said, err := c.run(guarded, &slash.Call{Argument: "off", Platform: "telegram", Config: profile}); err != nil {
		t.Errorf("/relay off from a guarded sender = %q, %v, want it allowed", said, err)
	}
	if said, err := c.run(context.Background(), &slash.Call{Argument: "on", Platform: "telegram", Config: profile}); err != nil ||
		!profile.GetBool(relayconfig.Enabled) {
		t.Errorf("/relay on from a sender alone with the bot = %q, %v, want the relay turned on", said, err)
	}
}
