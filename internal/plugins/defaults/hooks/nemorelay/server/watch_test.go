package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	launchconfig "github.com/lotekrelay/icebath/v2/internal/launch/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/bridge"
	nemorelayconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/runtimes"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	nemorelayv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/nemorelay/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/nemorelay/v1/nemorelayv1connect"
	statusv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/status/v1"
)

// relayed hosts a NemoRelayService over a settings folder of the test's own, with runtimes that have no package manager and no process
// host, and returns its in-process client, its settings and its runtimes.
func relayed(t *testing.T) (nemorelayv1connect.NemoRelayServiceClient, *config.Config, *runtimes.Runtimes) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	for _, name := range []string{"ICEBATH_NEMO_RELAY_PLUGINS_TOML", "ICEBATH_SAFE_MODE"} {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
	cfg := config.New(dir)
	nemorelayconfig.Register(cfg)
	launchconfig.Register(cfg)
	srv := server.New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	rt := runtimes.New(cfg, &packages.Registry{}, &terminal.Registry{})
	t.Cleanup(func() { rt.Close(context.Background()) })
	srv.Register(&service{config: cfg, runtimes: rt})
	return nemorelayv1connect.NewNemoRelayServiceClient(client.InProcess(srv.Services, client.NewIdentity("default"))), cfg, rt
}

// TestWatchSendsOneStandingPerChange verifies that NemoRelayService.Watch sends the standing at once, then exactly one standing for each
// change (a nemo_relay setting, a runtime phase, a dynamic plugin kept out by its ID and let run again), and nothing while nothing changes.
func TestWatchSendsOneStandingPerChange(t *testing.T) {
	relay, cfg, rt := relayed(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	stream, err := relay.Watch(ctx, &nemorelayv1.ProfileRequest{Profile: "default"})
	if err != nil {
		t.Fatalf("Watch error = %v", err)
	}
	defer stream.Close()
	got := make(chan *nemorelayv1.Standing, 8)
	go func() {
		defer close(got)
		for {
			answer, err := stream.Receive()
			if err != nil {
				return
			}
			got <- answer.GetStanding()
		}
	}()
	next := func(after string) *nemorelayv1.Standing {
		t.Helper()
		select {
		case standing, ok := <-got:
			if !ok {
				t.Fatalf("the watch ended before the standing after %s arrived", after)
			}
			return standing
		case <-time.After(10 * time.Second):
			t.Fatalf("no standing arrived after %s", after)
		}
		return nil
	}

	first := next("the watch opened")
	if first.GetOn() || first.GetPhase() != string(runtimes.Stopped) || first.GetHeadline() != "Off" ||
		first.GetMark() != statusv1.Mark_MARK_OFF || first.GetWarning() == "" || first.GetConfirm() == "" {
		t.Fatalf("first standing = %v, want NeMo Relay off with its words", first)
	}

	if err := cfg.In("default").Set(nemorelayconfig.Enabled, true); err != nil {
		t.Fatal(err)
	}
	on := next("turning NeMo Relay on")
	if !on.GetOn() || on.GetHeadline() != "On, starts with the next message" || on.GetMark() != statusv1.Mark_MARK_UNSPECIFIED ||
		on.GetConfirm() == first.GetConfirm() {
		t.Fatalf("standing after turning NeMo Relay on = %v, want it on and stopped until the next message", on)
	}

	rt.Host("default").Stop(ctx, "Stopped by the test.")
	stopped := next("the runtime phase moved")
	if stopped.GetWhy() != "Stopped by the test." || !stopped.GetOn() {
		t.Fatalf("standing after the runtime stopped = %v, want the reason it stopped", stopped)
	}

	kept, err := relay.Keep(ctx, &nemorelayv1.KeepRequest{Profile: "default", Name: "acme-redactor", Off: true})
	if err != nil {
		t.Fatalf("Keep off error = %v", err)
	}
	if kept.GetMessage() == "" || !keeps(kept.GetStanding(), "acme-redactor") {
		t.Fatalf("Keep off = %v, want a message and the dynamic plugin listed as disabled", kept)
	}
	if listed := cfg.In("default").GetStringSlice(nemorelayconfig.Off); !slices.Equal(listed, []string{"acme-redactor"}) {
		t.Fatalf("disabled plugins after Keep off = %v, want the dynamic plugin ID", listed)
	}
	out := next("a dynamic plugin was kept out")
	if !keeps(out, "acme-redactor") {
		t.Fatalf("standing after Keep off = %v, want the dynamic plugin listed as disabled", out)
	}

	if _, err := relay.Keep(ctx, &nemorelayv1.KeepRequest{Profile: "default", Name: "acme-redactor"}); err != nil {
		t.Fatalf("Keep run error = %v", err)
	}
	back := next("the dynamic plugin was let run again")
	if len(back.GetPlugins()) != 0 {
		t.Fatalf("standing after Keep run = %v, want no plugin listed", back)
	}

	select {
	case standing := <-got:
		t.Fatalf("a standing arrived while nothing changed: %v", standing)
	case <-time.After(3 * settle):
	}
}

// keeps reports whether standing lists the plugin named name as disabled for the profile.
func keeps(standing *nemorelayv1.Standing, name string) bool {
	for _, plugin := range standing.GetPlugins() {
		if plugin.GetName() == name {
			return plugin.GetKeptOff() && plugin.GetState() == bridge.HeldKeptOff && plugin.GetSaid() != ""
		}
	}
	return false
}

// TestPluginsMatchTheDisabledListByName verifies that a dynamic plugin counts as disabled when the profile's disabled list names its ID,
// which Plugin.name carries, and not when the list names only the kind it implements.
func TestPluginsMatchTheDisabledListByName(t *testing.T) {
	dynamic := bridge.Held{Name: "acme-redactor", Kind: "redactor", Dynamic: true, State: bridge.HeldLoaded}
	byKind := Plugins([]bridge.Held{dynamic}, []string{"redactor"})
	if len(byKind) != 1 || byKind[0].GetKeptOff() || byKind[0].GetTitle() != "acme-redactor (redactor)" {
		t.Fatalf("Plugins with the kind disabled = %v, want the dynamic plugin running and titled with its kind", byKind)
	}
	dynamic.State = bridge.HeldKeptOff
	byName := Plugins([]bridge.Held{dynamic}, []string{"acme-redactor"})
	if len(byName) != 1 || !byName[0].GetKeptOff() || byName[0].GetName() != "acme-redactor" {
		t.Fatalf("Plugins with the ID disabled = %v, want the dynamic plugin disabled under its ID", byName)
	}
	listed := Plugins(nil, []string{"acme-redactor", "guard"})
	if len(listed) != 2 || !listed[0].GetKeptOff() || !listed[1].GetKeptOff() {
		t.Fatalf("Plugins before a runtime resolved any = %v, want each disabled plugin listed", listed)
	}
}

// TestKeepLetsADynamicPluginRunUnderEveryName verifies that letting a dynamic plugin run takes its other names off the disabled list too,
// so a plugin a person disabled by its manifest reference runs again when a client names it by its ID.
func TestKeepLetsADynamicPluginRunUnderEveryName(t *testing.T) {
	_, cfg, _ := relayed(t)
	profile := cfg.In("default")
	if err := profile.Set(nemorelayconfig.Off, []string{"acme/redactor.toml", "guard"}); err != nil {
		t.Fatal(err)
	}
	if err := runtimes.Keep(profile, "acme-redactor", false, "acme/redactor.toml"); err != nil {
		t.Fatal(err)
	}
	if listed := profile.GetStringSlice(nemorelayconfig.Off); !slices.Equal(listed, []string{"guard"}) {
		t.Fatalf("disabled plugins after letting the dynamic plugin run = %v, want only the other plugin", listed)
	}
	if err := runtimes.Keep(profile, "acme-redactor", true, "acme/redactor.toml"); err != nil {
		t.Fatal(err)
	}
	if listed := profile.GetStringSlice(nemorelayconfig.Off); !slices.Equal(listed, []string{"acme-redactor", "guard"}) {
		t.Fatalf("disabled plugins after keeping the dynamic plugin out = %v, want its ID added", listed)
	}
}
