package slash

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// TestInstallHeldLikeEveryExtensionInstall verifies that /chatapps install, which installs and turns on an extension, refuses a
// caller that may not lower a protection and a chat sender whose command runs in a local session, as /extensions install and
// ChatAppsService.Install refuse them, before anything is installed.
func TestInstallHeldLikeEveryExtensionInstall(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	// No chat app setup is given, so a call that gets as far as installing fails the test.
	c := commands{}
	answer := func(ctx context.Context, platform string) (said string, err error) {
		defer func() {
			if recovered := recover(); recovered != nil {
				err = fmt.Errorf("went on to install: %v", recovered)
			}
		}()
		return c.answer(ctx, &slash.Call{Platform: platform, Config: cfg, Argument: "install telegram"})
	}
	const unproven = "icebath cannot verify that you started this client."
	cases := []struct {
		name string
		ctx  context.Context
		want string
	}{
		{"an unverified client", tools.WithGuard(context.Background(), unproven), unproven},
		{"a chat sender's command in a local session", tools.WithAuthor(context.Background(), tools.Author{ID: "u1", Name: "Ann"}),
			"not from a chat app"},
	}
	for _, tc := range cases {
		said, err := answer(tc.ctx, "tui")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("/chatapps install from %s = %q, %v, want it refused with %q", tc.name, said, err, tc.want)
		}
	}
}
