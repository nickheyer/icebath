package tips_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/tips"
	"github.com/lotekrelay/icebath/v2/internal/kernel"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/surface"
)

// TestEveryTipIsAboutACommandAChatAppIsOffered composes the whole server and verifies that every command a tip names is registered
// and offered to a chat app once the settings that turn chat commands on are on, so the catalog holds no tip a chat could never hear.
func TestEveryTipIsAboutACommandAChatAppIsOffered(t *testing.T) {
	root := t.TempDir()
	for name, folder := range map[string]string{"HOME": "home", "USERPROFILE": "home", "XDG_CONFIG_HOME": "home/config",
		"XDG_CACHE_HOME": "home/cache", "XDG_DATA_HOME": "home/data", "XDG_STATE_HOME": "home/state", "AppData": "home/appdata",
		"LocalAppData": "home/localappdata", profile.HomeEnv: "icebath", config.ManagedDirEnv: "managed"} {
		t.Setenv(name, filepath.Join(root, filepath.FromSlash(folder)))
	}
	t.Setenv(config.ManagedSystemEnv, "")
	ctx, end := context.WithCancel(t.Context())
	defer end()
	cfg := config.New(filepath.Join(root, "icebath"))
	made := kernel.Compose(ctx, end, cfg)
	t.Cleanup(func() { _ = made.Stop() })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use(profile.Default); err != nil {
		t.Fatal(err)
	}
	registry := made.Registries.Slash
	for _, command := range registry.Commands(cfg) {
		if command.ChatGate != "" {
			if err := cfg.Set(command.ChatGate, true); err != nil {
				t.Fatalf("turning on %s for /%s: %v", command.ChatGate, command.Name, err)
			}
		}
	}
	offered := registry.Offered(cfg, surface.Client{Surface: "telegram"}, "")
	for _, tip := range tips.All() {
		for _, name := range tip.Commands {
			if slash.Find(offered, name) < 0 {
				t.Errorf("%s names /%s, which is not offered to a chat app", tip.Key, name)
			}
		}
	}
	if got, want := len(tips.For(registry, cfg, "telegram")), len(tips.All()); got != want {
		t.Errorf("For(telegram) gives %d tips, want all %d", got, want)
	}
}
