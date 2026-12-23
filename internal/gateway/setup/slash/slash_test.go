package slash

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayserver "github.com/lotekrelay/icebath/v2/internal/gateway/server"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// TestInstallHeldLikeEveryExtensionInstall verifies that /chatapps install, which installs and turns on an extension, refuses a
// caller that may not lower a protection, a chat app, a chat sender whose command runs in a local session and a connection whose ticket
// does not carry CanLower, as /extensions install and ChatAppsService.Install refuse them, before anything is installed.
func TestInstallHeldLikeEveryExtensionInstall(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	// No chat app setup is given, so a call that gets as far as installing fails the test. The rule is the command's, so the command
	// is run as the registry gives it.
	registry := slash.New()
	Register(registry, nil, nil)
	command, _, ok := registry.Command(cfg, "/chatapps")
	if !ok {
		t.Fatal("/chatapps is not registered")
	}
	answer := func(ctx context.Context, platform string) (said string, err error) {
		defer func() {
			if recovered := recover(); recovered != nil {
				err = fmt.Errorf("went on to install: %v", recovered)
			}
		}()
		return command.Run(ctx, &slash.Call{Platform: platform, Config: cfg, Argument: "install telegram"})
	}
	const unproven = "icebath cannot verify that you started this client."
	cases := []struct {
		name string
		ctx  context.Context
		want string
	}{
		{"an unverified client", tools.WithGuard(context.Background(), unproven), unproven},
		{"a chat sender's command in a local session", tools.WithAuthor(context.Background(), tools.Author{ID: "u1", Name: "Ann"}),
			"so it runs only from an icebath client."},
	}
	for _, tc := range cases {
		said, err := answer(tc.ctx, "tui")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("/chatapps install from %s = %q, %v, want it refused with %q", tc.name, said, err, tc.want)
		}
	}
	if said, err := answer(context.Background(), "telegram"); err == nil ||
		!strings.Contains(err.Error(), "so it runs only from an icebath client.") {
		t.Errorf("/chatapps install from a chat app = %q, %v, want it refused", said, err)
	}
	// A connection whose ticket does not carry CanLower installs nothing, as ChatAppsService.Install refuses it.
	servertest.Ticketed(t, cfg)("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		said, err := answer(ctx, "tui")
		if err == nil || !strings.Contains(err.Error(), "does not carry the grant "+server.CanLower) {
			t.Errorf("/chatapps install through a ticket without CanLower = %q, %v, want it refused", said, err)
		}
	})
}

// TestChatSendersCannotTurnOnTurnOffOrFixChatApps verifies that /chatapps on, off and fix, which let people in a chat app message the
// agent, stop it replying there, or write a setting and install a program, are refused to a chat sender, to a chat sender's command
// that runs in a local session and to a client icebath cannot verify, before the chat app verbs are reached, as Turn and Fix are held
// to callers that may lower a protection.
func TestChatSendersCannotTurnOnTurnOffOrFixChatApps(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	// The verbs have no gateway, so a call that gets past the sender's check fails the test.
	c := commands{verbs: &gatewayserver.Verbs{}}
	answer := func(ctx context.Context, platform, argument string) (said string, err error) {
		defer func() {
			if recovered := recover(); recovered != nil {
				err = fmt.Errorf("went on to act: %v", recovered)
			}
		}()
		return c.answer(ctx, &slash.Call{Platform: platform, Config: cfg, Argument: argument})
	}
	const unproven = "icebath cannot verify that you started this client."
	cases := []struct {
		name, platform string
		ctx            context.Context
		want           string
	}{
		{"a chat sender", "telegram", context.Background(), "not from a chat app"},
		{"a chat sender's command in a local session", "tui", tools.WithAuthor(context.Background(), tools.Author{ID: "u1", Name: "Ann"}),
			"not from a chat app"},
		{"an unverified client", "tui", tools.WithGuard(context.Background(), unproven), unproven},
	}
	for _, tc := range cases {
		for _, argument := range []string{"on telegram", "off telegram confirm", "fix telegram", "fix telegram confirm"} {
			said, err := answer(tc.ctx, tc.platform, argument)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("/chatapps %s from %s = %q, %v, want it refused with %q", argument, tc.name, said, err, tc.want)
			}
		}
	}
}
