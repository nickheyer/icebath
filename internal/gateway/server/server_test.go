package server

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/server"
	gatewayv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/gateway/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/gateway/v1/gatewayv1connect"
)

// fake stubs the gateway host interface for testing.
type fake struct {
	mu        sync.Mutex
	statuses  []gateway.Status
	connected []string
	refuse    error
	kept      int
	listeners map[int]func(profile string)
	listened  int
}

func (f *fake) Keep() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.kept++
}

func (f *fake) Statuses(string) []gateway.Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.statuses)
}

func (f *fake) PlacesOf(context.Context, string, gateway.Platform) []gateway.Place { return nil }
func (f *fake) Places(context.Context, string) []gateway.Place                     { return nil }

func (f *fake) ServesSessionsOnly() bool { return false }

func (f *fake) Reconnect(profile, platform string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.connected = append(f.connected, profile+"/"+platform)
	return f.refuse
}

func (f *fake) Platform(_ *config.Config, name string) (gateway.Platform, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, status := range f.statuses {
		if strings.EqualFold(status.Platform.Name, name) {
			return status.Platform, true
		}
	}
	return gateway.Platform{}, false
}

func (f *fake) Listen(fn func(profile string)) (stop func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listeners == nil {
		f.listeners = map[int]func(profile string){}
	}
	f.listened++
	id := f.listened
	f.listeners[id] = fn
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		delete(f.listeners, id)
	}
}

// set replaces the statuses and tells every listener that profile's list moved, as the gateway does when a connection changes.
func (f *fake) set(profile string, statuses []gateway.Status) {
	f.mu.Lock()
	f.statuses = statuses
	listeners := make([]func(string), 0, len(f.listeners))
	for _, fn := range f.listeners {
		listeners = append(listeners, fn)
	}
	f.mu.Unlock()
	for _, fn := range listeners {
		fn(profile)
	}
}

// quietly replaces the statuses without telling any listener.
func (f *fake) quietly(statuses []gateway.Status) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statuses = statuses
}

// reconnects returns the reconnects the fake was asked for.
func (f *fake) reconnects() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.connected)
}

// installer stubs the package host a Fix installs through.
type installer struct {
	installed []string
	fail      error
	problems  bool
}

func (i *installer) Install(_ context.Context, _ *config.Config, a packages.InstallArgs, r packages.Reporter) (bool, error) {
	i.installed = append(i.installed, a.Names...)
	r.Line("Downloading "+strings.Join(a.Names, ", ")+".", packages.ToneStep)
	if i.fail != nil {
		return false, i.fail
	}
	if i.problems {
		r.Line("The download was refused.", packages.ToneBad)
		return false, nil
	}
	r.Line("Installed "+strings.Join(a.Names, ", ")+".", packages.ToneGood)
	return true, nil
}

func (i *installer) Failed(error) (string, bool) { return "", false }

// fixes is the settings section the remedies of these tests turn on.
const fixes = "fixes"

// settings returns the config of a default profile with a chat app section for each of names and the settings remedies turn on.
func settings(t *testing.T, names ...string) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: gatewayconfig.Key, Title: "Chat apps"}})
	for _, name := range names {
		cfg.Register(config.Sections{{Key: gatewayconfig.Platform(name), Parent: gatewayconfig.Key, Title: name,
			Settings: gatewayconfig.Common(name, name, gatewayconfig.Has{})}})
	}
	cfg.Register(config.Sections{{Key: fixes, Title: "Fixes", Settings: []config.Setting{
		{Key: fixes + ".lookup", Title: "Address lookup", About: "Look up addresses another way.", Default: false},
		{Key: fixes + ".relay", Title: "Relay", About: "Send messages through a relay.", Default: false,
			Consent: "Messages pass through a relay you do not run."},
		{Key: fixes + ".tries", Title: "Tries", About: "How often to try.", Default: 3, Counts: "tries"},
	}}})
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
	return cfg
}

// serving returns the service over host, installing programs through programs.
func serving(cfg *config.Config, host *fake, programs *installer) *service {
	return &service{config: cfg, gateway: host, verbs: &Verbs{config: cfg, gateway: host, programs: programs}}
}

// app returns a chat app platform named name.
func app(name string) gateway.Platform {
	return gateway.Platform{Name: name, Title: "The " + name, About: "Messages by " + name}
}

// named returns the listed app named name.
func named(t *testing.T, apps []*gatewayv1.App, name string) *gatewayv1.App {
	t.Helper()
	at := slices.IndexFunc(apps, func(a *gatewayv1.App) bool { return a.GetName() == name })
	if at < 0 {
		t.Fatalf("%s is not listed", name)
	}
	return apps[at]
}

func TestGatewayService(t *testing.T) {
	names := []string{"pigeon", "lantern", "drum", "horn", "bell", "smoke", "flag"}
	cfg := settings(t, names...)
	if err := cfg.Set(gatewayconfig.Enabled("smoke"), true); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(gatewayconfig.Enabled("flag"), false); err != nil {
		t.Fatal(err)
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
	s := serving(cfg, host, &installer{})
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
		if listed := named(t, apps, names[i]); listed.GetState() != state || listed.GetSection() != "gateway."+names[i] {
			t.Errorf("%s state = %v in %s, want %v", names[i], listed.GetState(), listed.GetSection(), state)
		}
	}
	if pigeon := named(t, apps, "pigeon"); pigeon.GetTitle() != "The pigeon" || pigeon.GetAbout() != "Messages by pigeon" ||
		pigeon.GetAccount() != "Coo" || !pigeon.GetSince().AsTime().Equal(since) || pigeon.GetNext() != nil {
		t.Errorf("connected app = %v", pigeon)
	}
	if lantern := named(t, apps, "lantern"); lantern.GetNote() != "Enter the code 1234 on your phone." || lantern.GetSince() != nil {
		t.Errorf("action-needed app = %v", lantern)
	}
	if drum := named(t, apps, "drum"); drum.GetProblem() != "The token was refused." || !drum.GetNext().AsTime().Equal(next) {
		t.Errorf("failed app = %v", drum)
	}
	// Disabled and unconfigured apps suppress stale problem and note fields.
	for _, name := range []string{"smoke", "flag"} {
		if quiet := named(t, apps, name); quiet.GetProblem() != "" || quiet.GetNote() != "" {
			t.Errorf("%s unexpectedly retained problem=%q note=%q", quiet.GetName(), quiet.GetProblem(), quiet.GetNote())
		}
	}

	// Reconnect by app name and map host errors to FailedPrecondition.
	if _, err := s.Reconnect(ctx, &gatewayv1.ReconnectRequest{App: "drum"}); err != nil || !slices.Equal(host.reconnects(), []string{"default/drum"}) {
		t.Fatalf("reconnect err=%v, connected=%v", err, host.reconnects())
	}
	host.refuse = errors.New("Another icebath process on this machine is managing chat apps for default.")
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

// TestListOrdersAppsAndSaysTheirStanding verifies that List puts the apps that need the person first, then the apps turned on, then
// the apps turned off, keeping the server's order inside each group, and gives each app its short status, whether it needs the
// person, what can be done with it, and the counts of apps connected and turned on.
func TestListOrdersAppsAndSaysTheirStanding(t *testing.T) {
	names := []string{"flag", "pigeon", "drum", "lantern", "horn", "smoke", "bell", "kite", "reed", "wire"}
	cfg := settings(t, names...)
	if err := cfg.Set(gatewayconfig.Enabled("flag"), false); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(gatewayconfig.Enabled("smoke"), true); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	host := &fake{statuses: []gateway.Status{
		{Platform: app("flag"), Note: "an old note"},
		{Platform: app("pigeon"), Wanted: true, State: gateway.Connected, Identity: gateway.Person{Name: "Coo"}, Since: now.Add(-time.Hour)},
		{Platform: app("drum"), Wanted: true, State: gateway.Failed, Problem: "The token was refused.", Next: now.Add(time.Minute)},
		{Platform: app("lantern"), Wanted: true, State: gateway.Connecting, Note: "Enter the code 1234 on your phone."},
		{Platform: app("horn"), Wanted: true},
		{Platform: app("smoke")},
		{Platform: app("bell"), Wanted: true, Here: true},
		{Platform: app("kite"), Wanted: true, State: gateway.Failed, Problem: "kitectl is missing.", Needs: "kitectl"},
		{Platform: app("reed"), Wanted: true, State: gateway.Failed, Problem: "No answer.",
			Remedy: &gateway.Remedy{Key: fixes + ".relay", State: "Can't reach reed", Ask: "Send reed's messages through a relay?"}},
		{Platform: app("wire"), Wanted: true, State: gateway.Connected, Note: "Approve the new device."},
	}}
	listed := serving(cfg, host, &installer{}).verbs.Apps(cfg)
	var order, standings []string
	for _, listedApp := range listed.GetApps() {
		order, standings = append(order, listedApp.GetName()), append(standings, listedApp.GetStanding())
	}
	if want := []string{"drum", "lantern", "smoke", "kite", "reed", "wire", "pigeon", "horn", "bell", "flag"}; !slices.Equal(order, want) {
		t.Fatalf("ordered apps = %q, want %q", order, want)
	}
	if want := []string{"Not connected", "Action needed", "Not set up", "Needs kitectl", "Can't reach reed", "Action needed", "Connected",
		"Running elsewhere", "Connecting", "Off"}; !slices.Equal(standings, want) {
		t.Fatalf("standings = %q, want %q", standings, want)
	}
	for _, listedApp := range listed.GetApps() {
		wants := slices.Contains([]string{"drum", "lantern", "smoke", "kite", "reed", "wire"}, listedApp.GetName())
		if listedApp.GetWaits() != wants {
			t.Errorf("%s waits = %v, want %v", listedApp.GetName(), listedApp.GetWaits(), wants)
		}
	}
	if listed.GetConnected() != 2 || listed.GetEnabled() != 9 {
		t.Errorf("counts = %d connected, %d enabled, want 2 and 9", listed.GetConnected(), listed.GetEnabled())
	}
	reconnect := []gatewayv1.AppAction{gatewayv1.AppAction_APP_ACTION_RECONNECT, gatewayv1.AppAction_APP_ACTION_TURN_OFF}
	fix := []gatewayv1.AppAction{gatewayv1.AppAction_APP_ACTION_FIX, gatewayv1.AppAction_APP_ACTION_TURN_OFF}
	off := []gatewayv1.AppAction{gatewayv1.AppAction_APP_ACTION_TURN_OFF}
	for name, want := range map[string][]gatewayv1.AppAction{
		"pigeon": reconnect, "drum": reconnect, "lantern": reconnect, "bell": reconnect, "wire": reconnect,
		"horn": off, "smoke": off, "kite": fix, "reed": fix,
		"flag": {gatewayv1.AppAction_APP_ACTION_TURN_ON},
	} {
		if got := named(t, listed.GetApps(), name).GetActions(); !slices.Equal(got, want) {
			t.Errorf("%s actions = %v, want %v", name, got, want)
		}
	}
	if ask := named(t, listed.GetApps(), "kite").GetFixAsk(); ask != "Install kitectl? The kite connects once it is installed." {
		t.Errorf("kite fix question = %q", ask)
	}
	if ask := named(t, listed.GetApps(), "reed").GetFixAsk(); ask != "Send reed's messages through a relay? Messages pass through a relay "+
		"you do not run." {
		t.Errorf("reed fix question = %q, want the remedy's question and its setting's consent text", ask)
	}
	if ask := named(t, listed.GetApps(), "drum").GetFixAsk(); ask != "" {
		t.Errorf("drum fix question = %q, want none", ask)
	}
	// An app turned off hides the note an earlier connection left.
	if flag := named(t, listed.GetApps(), "flag"); flag.GetNote() != "" || flag.GetWaits() {
		t.Errorf("app turned off = %v", flag)
	}
	host.set("default", []gateway.Status{{Platform: app("flag")}})
	if alone := serving(cfg, host, &installer{}).verbs.Apps(cfg); alone.GetEnabled() != 0 || alone.GetConnected() != 0 {
		t.Errorf("counts with every app off = %d connected, %d enabled", alone.GetConnected(), alone.GetEnabled())
	}
}

// TestReconnectRefusesAnAppThatIsOffOrNotSetUp verifies that Reconnect refuses a chat app turned off and one missing required
// settings, each with what to do, and never asks the gateway to reconnect it.
func TestReconnectRefusesAnAppThatIsOffOrNotSetUp(t *testing.T) {
	cfg := settings(t, "flag", "smoke")
	if err := cfg.Set(gatewayconfig.Enabled("flag"), false); err != nil {
		t.Fatal(err)
	}
	unready := app("smoke")
	unready.Ready = func(*config.Config) bool { return false }
	host := &fake{statuses: []gateway.Status{{Platform: app("flag")}, {Platform: unready}}}
	s := serving(cfg, host, &installer{})
	for name, want := range map[string]string{
		"flag":  "The flag is turned off. Turn it on with /chatapps on flag first.",
		"smoke": "The smoke is missing required settings. Fill them in with /settings gateway.smoke, and it connects.",
	} {
		_, err := s.Reconnect(context.Background(), &gatewayv1.ReconnectRequest{App: name})
		if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), want) {
			t.Errorf("Reconnect(%s) = %v, want FailedPrecondition saying %q", name, err, want)
		}
	}
	if connected := host.reconnects(); len(connected) != 0 {
		t.Errorf("reconnects asked of the gateway = %v, want none", connected)
	}
}

// fixing serves s in process and returns a call of Fix that gives the progress lines, the last sentence and the error.
func fixing(t *testing.T, s *service) func(request *gatewayv1.FixRequest) (progress []string, said string, err error) {
	t.Helper()
	srv := server.New(s.config)
	srv.Register(s)
	t.Cleanup(func() { srv.Close() })
	client := gatewayv1connect.NewGatewayServiceClient(connect.NewClient(connectinprocess.New(srv.Services())))
	return func(request *gatewayv1.FixRequest) (progress []string, said string, err error) {
		stream, err := client.Fix(t.Context(), request)
		if err != nil {
			return nil, "", err
		}
		defer stream.Close()
		for {
			got, err := stream.Receive()
			if errors.Is(err, io.EOF) {
				return progress, said, nil
			}
			if err != nil {
				return progress, said, err
			}
			switch part := got.GetPart().(type) {
			case *gatewayv1.FixResponse_Progress:
				progress = append(progress, part.Progress)
			case *gatewayv1.FixResponse_Said:
				said = part.Said
			}
		}
	}
}

// TestFixInstallsTheProgramThenReconnects verifies that Fix of an app that needs a program installs it, streams the install's lines,
// reconnects the app, and says so, and that an install that fails or reports problems leaves the app as it was.
func TestFixInstallsTheProgramThenReconnects(t *testing.T) {
	cfg := settings(t, "kite")
	needing := []gateway.Status{{Platform: app("kite"), Wanted: true, State: gateway.Failed, Needs: "kitectl"}}
	host := &fake{statuses: needing}
	programs := &installer{}
	s := serving(cfg, host, programs)
	fix := fixing(t, s)
	progress, said, err := fix(&gatewayv1.FixRequest{App: "kite"})
	if err != nil {
		t.Fatalf("Fix = %v", err)
	}
	if !slices.Equal(programs.installed, []string{"kitectl"}) || !slices.Equal(host.reconnects(), []string{"default/kite"}) {
		t.Fatalf("installed %v and reconnected %v, want kitectl and default/kite", programs.installed, host.reconnects())
	}
	if !slices.Equal(progress, []string{"Installing kitectl for The kite.", "Downloading kitectl.", "Installed kitectl."}) {
		t.Errorf("progress = %q", progress)
	}
	if said != "kitectl is installed, and The kite is reconnecting." {
		t.Errorf("said = %q", said)
	}

	for _, broken := range []*installer{{problems: true}, {fail: errors.New("the archive is damaged")}} {
		s.verbs.programs = broken
		before := len(host.reconnects())
		_, said, err := fix(&gatewayv1.FixRequest{App: "kite"})
		if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "The kite was not reconnected.") ||
			said != "" {
			t.Errorf("Fix with a failing install = %q, %v, want FailedPrecondition saying the app was not reconnected", said, err)
		}
		if connected := host.reconnects(); len(connected) != before {
			t.Errorf("Fix with a failing install reconnected %v", connected[before:])
		}
	}
}

// TestFixTurnsOnTheRemedyThenReconnects verifies that Fix of an app that offers a remedy turns its setting on and reconnects the app,
// that a remedy whose setting asks for consent waits for it, and that an app with nothing to fix, an app turned off and a remedy that
// names a setting that does not turn on are refused with a sentence.
func TestFixTurnsOnTheRemedyThenReconnects(t *testing.T) {
	cfg := settings(t, "reed", "drum", "flag", "wire")
	if err := cfg.Set(gatewayconfig.Enabled("flag"), false); err != nil {
		t.Fatal(err)
	}
	host := &fake{statuses: []gateway.Status{
		{Platform: app("reed"), Wanted: true, State: gateway.Failed, Remedy: &gateway.Remedy{Key: fixes + ".lookup", State: "Can't reach reed",
			Ask: "Look reed up another way?"}},
		{Platform: app("drum"), Wanted: true, State: gateway.Failed, Remedy: &gateway.Remedy{Key: fixes + ".relay", State: "Can't reach drum"}},
		{Platform: app("flag")},
		{Platform: app("wire"), Wanted: true, State: gateway.Failed, Remedy: &gateway.Remedy{Key: fixes + ".tries"}},
	}}
	s := serving(cfg, host, &installer{})
	ctx := context.Background()
	said, err := s.verbs.Fix(ctx, cfg, "reed", false, func(string) {})
	if err != nil || said != "Address lookup ("+fixes+".lookup) is on, and The reed is reconnecting." || !cfg.GetBool(fixes+".lookup") {
		t.Fatalf("Fix(reed) = %q, %v, lookup %v", said, err, cfg.GetBool(fixes+".lookup"))
	}
	if !slices.Equal(host.reconnects(), []string{"default/reed"}) {
		t.Errorf("reconnects = %v, want default/reed", host.reconnects())
	}
	if _, err := s.verbs.Fix(ctx, cfg, "drum", false, func(string) {}); err == nil ||
		err.Error() != "Messages pass through a relay you do not run. Confirm to turn it on." || cfg.GetBool(fixes+".relay") {
		t.Errorf("Fix(drum) without consent = %v, relay %v, want it refused with the consent text", err, cfg.GetBool(fixes+".relay"))
	}
	if _, err := s.verbs.Fix(ctx, cfg, "drum", true, func(string) {}); err != nil || !cfg.GetBool(fixes+".relay") {
		t.Errorf("Fix(drum) with consent = %v, relay %v", err, cfg.GetBool(fixes+".relay"))
	}
	for name, want := range map[string]string{
		"flag": "The flag is turned off. Turn it on with /chatapps on flag first.",
		"wire": "The fix of The wire names " + fixes + ".tries, which is not a setting that turns on.",
	} {
		_, err := s.verbs.Fix(ctx, cfg, name, true, func(string) {})
		if r, ok := errors.AsType[*refused](err); !ok || r.code != connect.CodeFailedPrecondition || r.said != want {
			t.Errorf("Fix(%s) = %v, want FailedPrecondition %q", name, err, want)
		}
	}
	host.set("default", []gateway.Status{{Platform: app("reed"), Wanted: true, State: gateway.Connected}})
	if _, err := s.verbs.Fix(ctx, cfg, "reed", true, func(string) {}); err == nil || err.Error() != "The reed has nothing to fix." {
		t.Errorf("Fix of a connected app = %v, want it refused as having nothing to fix", err)
	}
}

// TestTurnRefusesUnreadyPlatform verifies that turning on an app missing required settings is refused, and turning it off works.
func TestTurnRefusesUnreadyPlatform(t *testing.T) {
	cfg := settings(t, "kite")
	if err := cfg.Set(gatewayconfig.Enabled("kite"), false); err != nil {
		t.Fatal(err)
	}

	platform := gateway.Platform{Name: "kite", Title: "Kite", Ready: func(*config.Config) bool { return false }}
	host := &fake{statuses: []gateway.Status{{Platform: platform}}}
	s := serving(cfg, host, &installer{})
	ctx := context.Background()

	_, err := s.Turn(ctx, &gatewayv1.TurnRequest{App: "kite", On: true})
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("Turn(on) err = %v, want CodeFailedPrecondition", err)
	}
	if !strings.Contains(err.Error(), "missing required settings") || !strings.Contains(err.Error(), "/settings gateway.kite") {
		t.Errorf("Turn(on) err = %q, want missing required settings message naming the section", err.Error())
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

// TestTurnAndFixNeedTheStandingToLowerAProtection verifies that turning a chat app on or off, which writes its enabled setting, and
// fixing one, which writes a setting or installs a program, are held to callers that may lower a protection, as a ConfigService write
// of that setting is, so an agent process never calls them and a client icebath cannot verify waits for the user's word.
func TestTurnAndFixNeedTheStandingToLowerAProtection(t *testing.T) {
	var guarded server.Guarded = &service{}
	guards := guarded.Guards()
	for _, procedure := range []string{gatewayv1connect.GatewayServiceTurnProcedure, gatewayv1connect.GatewayServiceFixProcedure} {
		if guards[procedure] != server.CanLower {
			t.Errorf("Guards()[%s] = %q, want %q", procedure, guards[procedure], server.CanLower)
		}
	}
}

// TestWatchSendsTheListAgainWhenItMoves verifies that Watch sends the list when the stream begins, again when the gateway says the
// profile's list moved and the list changed, never twice the same list, and again when a setting of the profile is written.
func TestWatchSendsTheListAgainWhenItMoves(t *testing.T) {
	cfg := settings(t, "pigeon", "drum")
	host := &fake{statuses: []gateway.Status{{Platform: app("pigeon"), Wanted: true, State: gateway.Connecting, Here: true}}}
	srv := server.New(cfg)
	srv.Register(serving(cfg, host, &installer{}))
	t.Cleanup(func() { srv.Close() })
	client := gatewayv1connect.NewGatewayServiceClient(connect.NewClient(connectinprocess.New(srv.Services())))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream, err := client.Watch(ctx, &gatewayv1.ListRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	received := make(chan *gatewayv1.ListResponse, 8)
	go func() {
		defer close(received)
		for {
			got, err := stream.Receive()
			if err != nil {
				return
			}
			received <- got
		}
	}()
	next := func(what string) *gatewayv1.ListResponse {
		t.Helper()
		select {
		case got, ok := <-received:
			if !ok {
				t.Fatalf("the watch ended before %s", what)
			}
			return got
		case <-time.After(10 * time.Second):
			t.Fatalf("no message came for %s", what)
		}
		return nil
	}
	if first := next("the first list"); len(first.GetApps()) != 1 || first.GetApps()[0].GetStanding() != "Connecting" {
		t.Fatalf("first list = %v", first)
	}
	// A move that changes nothing sends nothing, so the next message is the change after it.
	host.set("default", []gateway.Status{{Platform: app("pigeon"), Wanted: true, State: gateway.Connecting, Here: true}})
	host.set("another", []gateway.Status{{Platform: app("pigeon"), Wanted: true, State: gateway.Connecting, Here: true}})
	host.set("default", []gateway.Status{{Platform: app("pigeon"), Wanted: true, State: gateway.Connected, Here: true}})
	if connected := next("the connection"); connected.GetConnected() != 1 || connected.GetApps()[0].GetStanding() != "Connected" {
		t.Fatalf("list after the connection = %v", connected)
	}
	// The gateway says nothing of this app, so only the write of its setting sends the list again.
	host.quietly([]gateway.Status{{Platform: app("pigeon"), Wanted: true, State: gateway.Connected, Here: true}, {Platform: app("drum")}})
	if err := cfg.Set(gatewayconfig.Enabled("drum"), true); err != nil {
		t.Fatal(err)
	}
	for {
		two := next("the written setting")
		if len(two.GetApps()) == 2 && named(t, two.GetApps(), "drum").GetState() == gatewayv1.State_STATE_INCOMPLETE {
			break
		}
	}
}
