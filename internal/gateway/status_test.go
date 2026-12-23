package gateway

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

type provisioningConnection struct {
	Connection
	ready, closed chan struct{}
	closeOnce     sync.Once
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
	c.closeOnce.Do(func() { close(c.closed) })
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

// TestALinkIsAdmittedOnceItsConnectionIsAttached verifies that Admitted stays open while Connect runs, closes once the gateway has
// attached the connection, and that Online follows the connection being lost.
func TestALinkIsAdmittedOnceItsConnectionIsAttached(t *testing.T) {
	g, original, _, conn, cfg := routed(t)
	platform := original.Platform
	admitted := func(link *Link) bool {
		select {
		case <-link.Admitted():
			return true
		default:
			return false
		}
	}
	early, online := false, false
	platform.Connect = func(_ context.Context, l *Link) (Connection, error) {
		early, online = admitted(l), l.Online()
		return conn, nil
	}
	link := g.link(cfg, platform, "")
	g.mu.Lock()
	g.links[linkKey{"default", platform.Name}] = link
	g.mu.Unlock()
	if admitted(link) || link.Online() {
		t.Fatal("a link that never connected reads as admitted or online")
	}
	g.connect(link)
	if early || online {
		t.Fatalf("while Connect ran the link read as admitted = %v, online = %v, want neither", early, online)
	}
	if !admitted(link) || !link.Online() {
		t.Fatalf("after connecting the link reads as admitted = %v, online = %v, want both", admitted(link), link.Online())
	}
	link.Lost(errors.New("The socket closed."))
	if link.Online() || !admitted(link) {
		t.Fatalf("after losing its connection the link reads as online = %v, admitted = %v, want an admitted link offline",
			link.Online(), admitted(link))
	}
}

// TestMessagesAnEarlierLinkLeftAreHandledFirst verifies that a message a link receives before it took over what the link before it
// left waiting is handled behind those messages, in the order they all arrived.
func TestMessagesAnEarlierLinkLeftAreHandledFirst(t *testing.T) {
	g, original, _, conn, cfg := routed(t)
	platform := original.Platform
	chat := Chat{ID: "c1", Kind: Direct}
	handled := make(chan string, 4)
	arrived := func(id string) Message {
		message := wrote(chat, "7", id)
		message.ID, message.Taken = id, func(error) { handled <- id }
		return message
	}

	earlier := g.link(cfg, platform, "")
	earlier.mu.Lock()
	earlier.lanes[chat.ID+"\x00"+chat.Thread] = []Message{arrived("first"), arrived("second")}
	earlier.mu.Unlock()
	next := g.link(cfg, platform, "")
	earlier.handOver(next)
	next.Receive(arrived("third"))
	next.mu.Lock()
	waiting, working := len(next.held), len(next.lanes)
	next.conn, next.state = conn, Connected
	next.mu.Unlock()
	if waiting != 3 || working != 0 {
		t.Fatalf("before the link took over, %d messages wait and %d lanes are worked through, want 3 waiting and none handled", waiting, working)
	}

	next.adopt()
	for _, want := range []string{"first", "second", "third"} {
		select {
		case got := <-handled:
			if got != want {
				t.Fatalf("handled %q where %q was due", got, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("message %q was never handled", want)
		}
	}
	// A message that arrives once nothing waits goes straight to its lane.
	next.Receive(arrived("fourth"))
	select {
	case got := <-handled:
		if got != "fourth" {
			t.Fatalf("handled %q where %q was due", got, "fourth")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a message received after the link took over was never handled")
	}
}

func TestPendingLinkStaysConnectingUntilReadyCloses(t *testing.T) {
	g, original, _, conn, cfg := routed(t)
	platform := original.Platform
	pending := &provisioningConnection{Connection: conn, ready: make(chan struct{}), closed: make(chan struct{})}
	dialed := make(chan struct{})
	platform.Connect = func(_ context.Context, l *Link) (Connection, error) {
		l.Tell("Enter the pairing code 1234.")
		close(dialed)
		return pending, nil
	}
	link := g.link(cfg, platform, "")
	g.mu.Lock()
	g.links[linkKey{"default", platform.Name}] = link
	g.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		g.connect(link)
	}()
	select {
	case <-dialed:
	case <-time.After(5 * time.Second):
		t.Fatal("Connect did not run")
	}

	// Link remains Connecting with its pairing note until Ready closes.
	select {
	case <-done:
		t.Fatal("connect finished before Pending.Ready closed")
	case <-time.After(25 * time.Millisecond):
	}
	if s := g.Statuses("default")[0]; s.State != Connecting || s.Note != "Enter the pairing code 1234." {
		t.Fatalf("status while pending = %+v, want Connecting with pairing note", s)
	}

	link.Tell("")
	close(pending.ready)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("connect did not finish after Ready closed")
	}
	if s := g.Statuses("default")[0]; s.State != Connected || s.Note != "" {
		t.Fatalf("status after Ready closed = %+v, want Connected with empty note", s)
	}
}

func TestParkedFailureDuringDialCancelsLinkContext(t *testing.T) {
	g, original, _, conn, cfg := routed(t)
	platform := original.Platform
	dialCanceled := make(chan struct{})
	platform.Connect = func(ctx context.Context, l *Link) (Connection, error) {
		l.Lost(Stop(errors.New("bad credentials")))
		<-ctx.Done()
		close(dialCanceled)
		return conn, nil
	}
	link := g.link(cfg, platform, "")
	g.connect(link)
	select {
	case <-dialCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("abandoned dial was not canceled when parked link failed")
	}
	if !link.parked() || link.state != Failed {
		t.Fatalf("state=%s, parked=%v, want Failed and parked", link.state, link.parked())
	}
}
