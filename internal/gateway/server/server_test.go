package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	gatewayv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/gateway/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/gateway/v1/gatewayv1connect"
)

// fake stubs the gateway host interface for testing.
type fake struct {
	statuses  []gateway.Status
	connected []string
	refuse    error
	kept      int
}

func (f *fake) Keep() { f.kept++ }

func (f *fake) Statuses(string) []gateway.Status { return f.statuses }

func (f *fake) PlacesOf(context.Context, string, gateway.Platform) []gateway.Place { return nil }
func (f *fake) Places(context.Context, string) []gateway.Place                     { return nil }

func (f *fake) ServesSessionsOnly() bool { return false }

func (f *fake) Reconnect(profile, platform string) error {
	f.connected = append(f.connected, profile+"/"+platform)
	return f.refuse
}

func (f *fake) Platform(_ *config.Config, name string) (gateway.Platform, bool) {
	for _, status := range f.statuses {
		if strings.EqualFold(status.Platform.Name, name) {
			return status.Platform, true
		}
	}
	return gateway.Platform{}, false
}

func TestGatewayService(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: gatewayconfig.Key, Title: "Chat apps"}})
	names := []string{"pigeon", "lantern", "drum", "horn", "bell", "smoke", "flag"}
	for _, name := range names {
		cfg.Register(config.Sections{{Key: gatewayconfig.Platform(name), Parent: gatewayconfig.Key, Title: name,
			Settings: gatewayconfig.Common(name, name, gatewayconfig.Has{})}})
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if err := cfg.Set(gatewayconfig.Enabled("smoke"), true); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(gatewayconfig.Enabled("flag"), false); err != nil {
		t.Fatal(err)
	}
	app := func(name string) gateway.Platform {
		return gateway.Platform{Name: name, Title: "The " + name, About: "Messages by " + name}
	}
	since, next := time.Unix(1700000000, 0), time.Unix(1700000060, 0)
	host := &fake{statuses: []gateway.Status{
		{Platform: app("pigeon"), Wanted: true, State: gateway.Connected, Since: since, Identity: gateway.Person{ID: "p1", Name: "Coo"}},
		{Platform: app("lantern"), Wanted: true, State: gateway.Connecting, Note: "Enter the code 1234 on your phone."},
		{Platform: app("drum"), Wanted: true, State: gateway.Failed, Problem: "The token was refused.", Since: since, Next: next},
		{Platform: app("horn"), Wanted: true},
		{Platform: app("bell"), Wanted: true, Here: true},
		{Platform: app("smoke"), Problem: "stale token error", Note: "an old note"},
		{Platform: app("flag"), Problem: "stale disabled error"},
	}}
	s := &service{config: cfg, gateway: host}
	ctx := context.Background()
	listed, err := s.List(ctx, &gatewayv1.ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	apps := listed.GetApps()
	if len(apps) != 7 {
		t.Fatalf("listed %d chat apps, want 7", len(apps))
	}
	// Unconnected apps are Connecting if managed locally, or Elsewhere otherwise.
	want := []gatewayv1.State{gatewayv1.State_STATE_CONNECTED, gatewayv1.State_STATE_CONNECTING, gatewayv1.State_STATE_FAILED,
		gatewayv1.State_STATE_ELSEWHERE, gatewayv1.State_STATE_CONNECTING, gatewayv1.State_STATE_INCOMPLETE, gatewayv1.State_STATE_OFF}
	for i, state := range want {
		if apps[i].GetState() != state || apps[i].GetName() != names[i] || apps[i].GetSection() != "gateway."+names[i] {
			t.Errorf("%s state = %v in %s, want %v", names[i], apps[i].GetState(), apps[i].GetSection(), state)
		}
	}
	if pigeon := apps[0]; pigeon.GetTitle() != "The pigeon" || pigeon.GetAbout() != "Messages by pigeon" || pigeon.GetAccount() != "Coo" ||
		!pigeon.GetSince().AsTime().Equal(since) || pigeon.GetNext() != nil {
		t.Errorf("connected app = %v", pigeon)
	}
	if lantern := apps[1]; lantern.GetNote() != "Enter the code 1234 on your phone." || lantern.GetSince() != nil {
		t.Errorf("action-needed app = %v", lantern)
	}
	if drum := apps[2]; drum.GetProblem() != "The token was refused." || !drum.GetNext().AsTime().Equal(next) {
		t.Errorf("failed app = %v", drum)
	}
	// Disabled and unconfigured apps suppress stale problem and note fields.
	for _, quiet := range apps[5:] {
		if quiet.GetProblem() != "" || quiet.GetNote() != "" {
			t.Errorf("%s unexpectedly retained problem=%q note=%q", quiet.GetName(), quiet.GetProblem(), quiet.GetNote())
		}
	}

	// Reconnect by app name and map host errors to FailedPrecondition.
	if _, err := s.Reconnect(ctx, &gatewayv1.ReconnectRequest{App: "drum"}); err != nil || len(host.connected) != 1 || host.connected[0] != "default/drum" {
		t.Fatalf("reconnect err=%v, connected=%v", err, host.connected)
	}
	host.refuse = errors.New("Another icebath instance on this machine is managing chat apps for default.")
	if _, err := s.Reconnect(ctx, &gatewayv1.ReconnectRequest{App: "drum"}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("refused reconnect err = %v", err)
	}
	// Toggle apps on/off, verify unknown apps return NotFound, and confirm Keep() calls.
	if _, err := s.Turn(ctx, &gatewayv1.TurnRequest{App: "Flag", On: true}); err != nil || !cfg.GetBool(gatewayconfig.Enabled("flag")) {
		t.Errorf("enable app err=%v, enabled=%v", err, cfg.GetBool(gatewayconfig.Enabled("flag")))
	}
	if _, err := s.Turn(ctx, &gatewayv1.TurnRequest{App: "pigeon"}); err != nil || cfg.GetBool(gatewayconfig.Enabled("pigeon")) {
		t.Errorf("disable app err=%v, enabled=%v", err, cfg.GetBool(gatewayconfig.Enabled("pigeon")))
	}
	if _, err := s.Turn(ctx, &gatewayv1.TurnRequest{App: "semaphore", On: true}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("unknown app err = %v", err)
	}
	if host.kept != 2 {
		t.Errorf("Keep() calls = %d, want 2", host.kept)
	}
	if _, err := s.List(ctx, &gatewayv1.ListRequest{Profile: "nobody"}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("missing profile err = %v", err)
	}
}

func TestTurnRefusesUnreadyPlatform(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: gatewayconfig.Key, Title: "Chat apps"}})
	cfg.Register(config.Sections{{Key: gatewayconfig.Platform("kite"), Parent: gatewayconfig.Key, Title: "Kite",
		Settings: gatewayconfig.Common("kite", "Kite", gatewayconfig.Has{})}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if err := cfg.Set(gatewayconfig.Enabled("kite"), false); err != nil {
		t.Fatal(err)
	}

	platform := gateway.Platform{Name: "kite", Title: "Kite", Ready: func(*config.Config) bool { return false }}
	host := &fake{statuses: []gateway.Status{{Platform: platform}}}
	s := &service{config: cfg, gateway: host}
	ctx := context.Background()

	_, err := s.Turn(ctx, &gatewayv1.TurnRequest{App: "kite", On: true})
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("Turn(on) err = %v, want CodeFailedPrecondition", err)
	}
	if !strings.Contains(err.Error(), "missing required settings") {
		t.Errorf("Turn(on) err = %q, want missing required settings message", err.Error())
	}
	if cfg.GetBool(gatewayconfig.Enabled("kite")) {
		t.Error("Turn(on) changed Enabled despite Ready returning false")
	}
	if host.kept != 0 {
		t.Errorf("Keep() calls after refused Turn(on) = %d, want 0", host.kept)
	}

	// Turning an unready platform off still succeeds.
	if err := cfg.Set(gatewayconfig.Enabled("kite"), true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Turn(ctx, &gatewayv1.TurnRequest{App: "kite", On: false}); err != nil {
		t.Fatalf("Turn(off) err = %v, want nil", err)
	}
	if cfg.GetBool(gatewayconfig.Enabled("kite")) {
		t.Error("Turn(off) did not disable platform")
	}
	if host.kept != 1 {
		t.Errorf("Keep() calls after Turn(off) = %d, want 1", host.kept)
	}
}

// TestTurnNeedsTheStandingToLowerAProtection verifies that turning a chat app on or off, which writes its enabled setting, is held to
// callers that may lower a protection, as a ConfigService write of that setting is, so an agent process never calls it and a client
// icebath cannot verify waits for the user's word.
func TestTurnNeedsTheStandingToLowerAProtection(t *testing.T) {
	var guarded server.Guarded = &service{}
	guards := guarded.Guards()
	if guards[gatewayv1connect.GatewayServiceTurnProcedure] != server.CanLower {
		t.Fatalf("Guards()[%s] = %q, want %q", gatewayv1connect.GatewayServiceTurnProcedure, guards[gatewayv1connect.GatewayServiceTurnProcedure],
			server.CanLower)
	}
}
