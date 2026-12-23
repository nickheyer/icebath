package slash

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	relayconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/relay/config"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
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
		profile.GetBool(relayconfig.Enabled) || !strings.Contains(said, "Run /relay on confirm") || !strings.Contains(said, relayconfig.Notice) {
		t.Errorf("/relay on from a sender alone with the bot = %q, %v, want the provider terms to confirm first", said, err)
	}
	if said, err := c.run(context.Background(), &slash.Call{Argument: "on confirm", Platform: "telegram", Config: profile}); err != nil ||
		!profile.GetBool(relayconfig.Enabled) {
		t.Errorf("/relay on confirm from a sender alone with the bot = %q, %v, want the relay turned on", said, err)
	}
}

// TestRelayKeysAreKeptToTheUser verifies that the verbs issuing a relay key or widening what a client may do are refused in a restricted
// chat and to a sender who may not lower a protection, that a key is shown only to a client on this computer, and that a bad limit is a
// usage error, all before the relay is touched.
func TestRelayKeysAreKeptToTheUser(t *testing.T) {
	c := commands{}
	ctx := context.Background()
	for _, argument := range []string{"add app-a", "renew app-a", "limit app-a 5", "allow app-a vendor-a", "on confirm", "off"} {
		if _, err := c.run(ctx, &slash.Call{Argument: argument, Platform: "chatapp-a", Commands: []string{relayconfig.Name}}); err == nil ||
			!strings.Contains(err.Error(), "not allowed in this chat") {
			t.Errorf("/relay %s in a restricted chat = %v, want it refused", argument, err)
		}
	}
	const why = "icebath cannot verify that you started this client."
	for _, argument := range []string{"add app-a", "renew app-a", "limit app-a 5", "allow app-a"} {
		if _, err := c.run(tools.WithGuard(ctx, why), &slash.Call{Argument: argument, Platform: "tui"}); err == nil ||
			!strings.Contains(err.Error(), why) {
			t.Errorf("/relay %s from a guarded sender = %v, want the guard", argument, err)
		}
	}
	for _, argument := range []string{"add app-a", "renew app-a"} {
		if _, err := c.run(ctx, &slash.Call{Argument: argument, Platform: "chatapp-a"}); err == nil ||
			err.Error() != "Relay keys are shown only to a client on this computer." {
			t.Errorf("/relay %s from another computer = %v, want it refused", argument, err)
		}
	}
	for _, argument := range []string{"limit app-a many", "limit app-a -1", "add app-a limit lots"} {
		if said, err := c.run(ctx, &slash.Call{Argument: argument, Platform: "tui"}); err != nil || !strings.Contains(said, "whole number") {
			t.Errorf("/relay %s = %q, %v, want the usage", argument, said, err)
		}
	}
}

// TestAddingReadsProvidersAndALimit verifies the words /relay add takes after the name.
func TestAddingReadsProvidersAndALimit(t *testing.T) {
	for _, c := range []struct {
		words     []string
		providers []string
		limit     int
	}{
		{nil, nil, 0},
		{[]string{"vendor-a", "vendor-b"}, []string{"vendor-a", "vendor-b"}, 0},
		{[]string{"limit", "30"}, []string{}, 30},
		{[]string{"vendor-a", "LIMIT", "0"}, []string{"vendor-a"}, 0},
	} {
		providers, limit, err := adding(c.words, slash.Given{})
		if err != nil || len(providers) != len(c.providers) || limit != c.limit {
			t.Errorf("adding(%q) = %q, %d, %v, want %q, %d", c.words, providers, limit, err, c.providers, c.limit)
		}
	}
	if limitSaid(0) != "any number of requests" || limitSaid(1) != "1 request a minute" || providersSaid(nil) != "every provider the relay offers" {
		t.Errorf("limitSaid and providersSaid = %q, %q, %q", limitSaid(0), limitSaid(1), providersSaid(nil))
	}
}
