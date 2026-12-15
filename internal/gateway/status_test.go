package gateway

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	accessconfig "github.com/nickheyer/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

type provisioningConnection struct {
	Connection
	ready, closed chan struct{}
	onIdentity    func()
}

func (c *provisioningConnection) Ready() <-chan struct{} { return c.ready }

func (c *provisioningConnection) Identity() Person {
	if c.onIdentity != nil {
		c.onIdentity()
	}
	return Person{}
}

func (c *provisioningConnection) Close() error {
	close(c.closed)
	return nil
}

func TestLossWhileConnectingCannotPublishAFailedAdapter(t *testing.T) {
	for _, phase := range []string{"during dial", "during claim"} {
		t.Run(phase, func(t *testing.T) {
			g, original, _, conn, cfg := routed(t)
			platform := original.Platform
			pending := &provisioningConnection{Connection: conn, ready: make(chan struct{}), closed: make(chan struct{})}
			platform.Connect = func(_ context.Context, l *Link) (Connection, error) {
				lost := func() { l.Lost(Stop(errors.New("provisioning failed"))) }
				if phase == "during dial" {
					lost()
				} else {
					pending.onIdentity = lost
				}
				close(pending.ready)
				return pending, nil
			}
			link := g.link(cfg, platform, "")
			g.connect(link)
			select {
			case <-pending.closed:
			case <-time.After(time.Second):
				t.Fatal("failed adapter was not closed")
			}
			if link.state != Failed || !link.parked() || link.conn != nil || link.tries != 1 {
				t.Fatalf("state=%s, parked=%v, conn=%v, tries=%d", link.state, link.parked(), link.conn, link.tries)
			}
		})
	}
}

// Verify platform status reporting, enable/disable listing, and profile-specific hints.
func TestHowTheChatAppsStand(t *testing.T) {
	g, link, _, _, cfg := routed(t)
	link.Tell("Enter the code 1234 on your phone.")
	statuses := g.Statuses("default")
	if len(statuses) != 1 {
		t.Fatalf("status count = %d, want 1", len(statuses))
	}
	if s := statuses[0]; s.Platform.Name != "testapp" || !s.Wanted || s.State != Connected || s.Note != "Enter the code 1234 on your phone." || s.Profile != "default" {
		t.Errorf("status = %+v", s)
	}
	link.Tell("")
	if s := g.Statuses("default")[0]; s.Note != "" {
		t.Errorf("cleared note = %q, want empty", s.Note)
	}
	// Disabled apps appear as unwanted with their display title.
	type listed struct {
		title string
		set   bool
	}
	apps := func() (out []listed) {
		g.Apps(cfg, func(title string, set bool) { out = append(out, listed{title, set}) })
		return out
	}
	if got := apps(); len(got) != 1 || got[0] != (listed{"Test App", true}) {
		t.Errorf("Apps = %+v", got)
	}
	if err := cfg.Set(gatewayconfig.Enabled("testapp"), false); err != nil {
		t.Fatal(err)
	}
	if got := apps(); len(got) != 1 || got[0] != (listed{"Test App", false}) {
		t.Errorf("Apps after disable = %+v", got)
	}
	if s := g.Statuses("default")[0]; s.Wanted {
		t.Errorf("disabled app status = %+v", s)
	}
	// Hints fall back to Hint unless HintOf overrides them per profile.
	plain := Platform{Hint: "Write plainly."}
	if plain.Told(cfg) != "Write plainly." {
		t.Errorf("plain hint = %q", plain.Told(cfg))
	}
	own := Platform{Hint: "never shown", HintOf: func(values *config.Config) string { return "Write as " + values.Profile() + "." }}
	if own.Told(cfg) != "Write as default." {
		t.Errorf("profile hint = %q", own.Told(cfg))
	}
	if options := g.Options(cfg)(); len(options) != 1 || options[0].Value != "testapp" || options[0].Title != "Test App" {
		t.Errorf("Options = %+v", options)
	}
}

func TestWantedDefaultsOffAndAutoConnectsWithCredentials(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, dir+"/managed")
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	gatewayconfig.Register(cfg)
	ready := false
	cfg.Register(config.Sections{{
		Key:      gatewayconfig.Platform("tg"),
		Parent:   gatewayconfig.Key,
		Title:    "Telegram",
		Settings: gatewayconfig.Common("tg", "Telegram", gatewayconfig.Has{}),
	}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	p := Platform{Name: "tg", Title: "Telegram", Ready: func(*config.Config) bool { return ready }}
	if Wanted(cfg, p) {
		t.Fatal("unconfigured platform should default to off")
	}
	ready = true
	if !Wanted(cfg, p) {
		t.Fatal("configured platform without explicit disable should auto-connect")
	}
	if err := cfg.Set(gatewayconfig.Enabled("tg"), false); err != nil {
		t.Fatal(err)
	}
	if Wanted(cfg, p) {
		t.Fatal("explicitly disabled platform should stay off even with credentials")
	}
}

func TestOpenPolicyRefusesConnectionUntilConfirmed(t *testing.T) {
	g, _, _, conn, cfg := routed(t)
	dialed := 0
	platform := Platform{
		Name:   "openapp",
		Title:  "Open App",
		Access: access.Shape{Groups: true, Mentions: true},
		Connect: func(context.Context, *Link) (Connection, error) {
			dialed++
			return conn, nil
		},
	}
	section := gatewayconfig.Platform(platform.Name)
	cfg.Register(config.Sections{{Key: section, Parent: gatewayconfig.Key, Title: platform.Title,
		Settings: slices.Concat(gatewayconfig.Common(platform.Name, platform.Title, gatewayconfig.Has{}),
			access.Settings(section, platform.Access))}})
	g.Register(platform)
	if err := cfg.Set(gatewayconfig.Enabled(platform.Name), true); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(accessconfig.Of(section, accessconfig.DirectPolicy), accessconfig.Open); err != nil {
		t.Fatal(err)
	}
	statusOf := func() Status {
		for _, s := range g.Statuses("default") {
			if s.Platform.Name == platform.Name {
				return s
			}
		}
		t.Fatalf("missing status for %s", platform.Name)
		return Status{}
	}
	before := fingerprint(cfg, platform)
	link := g.link(cfg, platform, before)
	g.mu.Lock()
	g.links[linkKey{"default", platform.Name}] = link
	g.mu.Unlock()
	g.connect(link)
	if dialed != 0 {
		t.Fatalf("Connect ran %d times despite unconfirmed open policy", dialed)
	}
	if s := statusOf(); s.State != Failed || !strings.Contains(s.Problem, "Allow everyone") || !link.parked() {
		t.Fatalf("status after open policy refusal = %+v, parked=%v", s, link.parked())
	}
	if err := g.Reconnect("default", platform.Name); err == nil || !strings.Contains(err.Error(), "Allow everyone") {
		t.Fatalf("Reconnect without confirmation returned %v", err)
	}
	// Turning on shared allow_all_users changes the connection fingerprint and lets the platform connect.
	if err := cfg.Set(accessconfig.AllowAll, true); err != nil {
		t.Fatal(err)
	}
	after := fingerprint(cfg, platform)
	if after == before {
		t.Fatal("fingerprint did not change when allow_all_users changed")
	}
	next := g.link(cfg, platform, after)
	g.mu.Lock()
	g.links[linkKey{"default", platform.Name}] = next
	g.mu.Unlock()
	g.connect(next)
	if dialed != 1 || statusOf().State != Connected {
		t.Fatalf("Connect after confirmation: dialed=%d status=%+v", dialed, statusOf())
	}
}
