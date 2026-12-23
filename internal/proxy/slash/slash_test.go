package slash

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	proxyconfig "github.com/lotekrelay/icebath/v2/internal/proxy/config"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// TestStartingReadsAnUpstreamAndConfirm verifies the words /signin-proxy start takes: an optional upstream, then an optional confirm.
func TestStartingReadsAnUpstreamAndConfirm(t *testing.T) {
	for _, c := range []struct {
		words     []string
		upstream  string
		confirmed bool
		ok        bool
	}{
		{nil, "", false, true},
		{[]string{"confirm"}, "", true, true},
		{[]string{"upstream-a"}, "upstream-a", false, true},
		{[]string{"upstream-a", "CONFIRM"}, "upstream-a", true, true},
		{[]string{"upstream-a", "upstream-b"}, "", false, false},
	} {
		upstream, confirmed, ok := starting(c.words)
		if upstream != c.upstream || confirmed != c.confirmed || ok != c.ok {
			t.Errorf("starting(%q) = %q, %v, %v, want %q, %v, %v", c.words, upstream, confirmed, ok, c.upstream, c.confirmed, c.ok)
		}
	}
}

// TestTheSignInProxyIsChangedOnlyHereAndWithConsent verifies that a chat app or a restricted chat cannot change the sign-in proxy, that
// a sender who may not lower a protection cannot turn it on or retarget it, and that turning it on asks the user to confirm the provider
// terms first, before anything is written.
func TestTheSignInProxyIsChangedOnlyHereAndWithConsent(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	proxyconfig.Register(cfg, func() []config.Option { return nil })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	settings := cfg.In("default")
	// The rule is the command's, so the command is run as the registry gives it.
	registry := slash.New()
	Register(registry, nil, nil)
	command, _, ok := registry.Command(settings, "/"+proxyconfig.Name)
	if !ok {
		t.Fatalf("/%s is not registered", proxyconfig.Name)
	}
	ctx := context.Background()
	for _, call := range []*slash.Call{{Platform: "chatapp-a", Argument: "start confirm", Config: settings},
		{Platform: "tui", Commands: []string{proxyconfig.Name}, Argument: "stop", Config: settings},
		{Platform: "chatapp-a", Argument: "upstream auto", Config: settings}} {
		if _, err := command.Run(ctx, call); err == nil || !strings.Contains(err.Error(), "so it runs only from an icebath client.") {
			t.Errorf("/%s %s from %s = %v, want it refused", proxyconfig.Name, call.Argument, call.Platform, err)
		}
	}
	// Turning the proxy on and retargeting it lower a protection, as SignInProxyService.Start and Choose hold them, so a sender who may
	// not lower one is refused before anything is written.
	const why = "This session answers everyone in this chat, so a protection cannot be turned off for all of them from here."
	for _, argument := range []string{"start upstream-a confirm", "upstream auto"} {
		_, err := command.Run(tools.WithGuard(ctx, why), &slash.Call{Platform: "tui", Argument: argument, Config: settings})
		want := "/" + proxyconfig.Name + " " + strings.Fields(argument)[0] + " shares your provider sign-in with apps on the server's " +
			"computer, so it was not run. " + why
		if err == nil || err.Error() != want {
			t.Errorf("/%s %s from a sender who may not lower a protection = %v, want %q", proxyconfig.Name, argument, err, want)
		}
	}
	if settings.GetBool(proxyconfig.Enabled) {
		t.Errorf("/%s start from a sender who may not lower a protection turned the proxy on", proxyconfig.Name)
	}
	said, err := command.Run(ctx, &slash.Call{Platform: "tui", Argument: "start upstream-a", Config: settings})
	if err != nil || !strings.Contains(said, proxyconfig.Notice) || !strings.Contains(said, "start upstream-a confirm") ||
		settings.GetBool(proxyconfig.Enabled) {
		t.Errorf("/%s start upstream-a = %q, %v, want the terms to confirm and the proxy left off", proxyconfig.Name, said, err)
	}
}
