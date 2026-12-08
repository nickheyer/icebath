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
	gatewayv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/gateway/v1"
)

// A host of the test's own: the apps it says there are, how each stands, and what it was asked to connect again
type fake struct {
	statuses  []gateway.Status
	connected []string
	refuse    error
	kept      int
}

func (f *fake) Keep() { f.kept++ }

func (f *fake) Statuses(string) []gateway.Status { return f.statuses }

func (f *fake) PlacesOf(context.Context, string, gateway.Platform) []gateway.Place { return nil }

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

func TestTheChatAppsAreServed(t *testing.T) {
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
		{Platform: app("smoke"), Problem: "said before it lost its token", Note: "an old note"},
		{Platform: app("flag"), Problem: "said before it was turned off"},
	}}
	s := &service{config: cfg, gateway: host}
	ctx := context.Background()
	listed, err := s.List(ctx, &gatewayv1.ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	apps := listed.GetApps()
	if len(apps) != 7 {
		t.Fatalf("%d chat apps are listed", len(apps))
	}
	// An app with no connection yet is one this icebath is about to connect, or one another icebath connects
	want := []gatewayv1.State{gatewayv1.State_STATE_CONNECTED, gatewayv1.State_STATE_CONNECTING, gatewayv1.State_STATE_FAILED,
		gatewayv1.State_STATE_ELSEWHERE, gatewayv1.State_STATE_CONNECTING, gatewayv1.State_STATE_INCOMPLETE, gatewayv1.State_STATE_OFF}
	for i, state := range want {
		if apps[i].GetState() != state || apps[i].GetName() != names[i] || apps[i].GetSection() != "gateway."+names[i] {
			t.Errorf("%s is listed as %v in %s, want %v", names[i], apps[i].GetState(), apps[i].GetSection(), state)
		}
	}
	if pigeon := apps[0]; pigeon.GetTitle() != "The pigeon" || pigeon.GetAbout() != "Messages by pigeon" || pigeon.GetAccount() != "Coo" ||
		!pigeon.GetSince().AsTime().Equal(since) || pigeon.GetNext() != nil {
		t.Errorf("the connected app is listed as %v", pigeon)
	}
	if lantern := apps[1]; lantern.GetNote() != "Enter the code 1234 on your phone." || lantern.GetSince() != nil {
		t.Errorf("the app that waits on the user is listed as %v", lantern)
	}
	if drum := apps[2]; drum.GetProblem() != "The token was refused." || !drum.GetNext().AsTime().Equal(next) {
		t.Errorf("the app that failed is listed as %v", drum)
	}
	// What a connection that is gone last said says nothing of an app that lacks something or is turned off
	for _, quiet := range apps[5:] {
		if quiet.GetProblem() != "" || quiet.GetNote() != "" {
			t.Errorf("%s still says %q and %q", quiet.GetName(), quiet.GetProblem(), quiet.GetNote())
		}
	}

	// An app is connected again by its name, and what the host refuses is told as the host words it
	if _, err := s.Reconnect(ctx, &gatewayv1.ReconnectRequest{App: "drum"}); err != nil || len(host.connected) != 1 || host.connected[0] != "default/drum" {
		t.Fatalf("connecting again gave %v and asked for %v", err, host.connected)
	}
	host.refuse = errors.New("Another icebath on this computer is running the chat apps for default.")
	if _, err := s.Reconnect(ctx, &gatewayv1.ReconnectRequest{App: "drum"}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("a refused connection gave %v", err)
	}
	// Turning an app on or off keeps what was set up for it, and an app nobody knows can't be turned
	if _, err := s.Turn(ctx, &gatewayv1.TurnRequest{App: "Flag", On: true}); err != nil || !cfg.GetBool(gatewayconfig.Enabled("flag")) {
		t.Errorf("turning an app on gave %v, on %v", err, cfg.GetBool(gatewayconfig.Enabled("flag")))
	}
	if _, err := s.Turn(ctx, &gatewayv1.TurnRequest{App: "pigeon"}); err != nil || cfg.GetBool(gatewayconfig.Enabled("pigeon")) {
		t.Errorf("turning an app off gave %v, on %v", err, cfg.GetBool(gatewayconfig.Enabled("pigeon")))
	}
	if _, err := s.Turn(ctx, &gatewayv1.TurnRequest{App: "semaphore", On: true}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("turning an app nobody knows gave %v", err)
	}
	if host.kept != 2 {
		t.Errorf("the connections were brought in line %d times after two apps were turned", host.kept)
	}
	if _, err := s.List(ctx, &gatewayv1.ListRequest{Profile: "nobody"}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("the chat apps of a profile that is not there gave %v", err)
	}
}
