package kernelapp

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	appslash "github.com/nickheyer/icebath/v2/internal/app/slash"
	"github.com/nickheyer/icebath/v2/internal/client"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/kernel"
	"github.com/nickheyer/icebath/v2/internal/languages"
	"github.com/nickheyer/icebath/v2/internal/profile"
	profileconfig "github.com/nickheyer/icebath/v2/internal/profile/config"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/calls"
	doctorv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/doctor/v1"
	slashv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/slash/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/slash/v1/slashv1connect"
	statusv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/status/v1"
	"github.com/nickheyer/icebath/v2/pkg/harness"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

type testRemoteHost struct {
	profile string
	reach   harness.Reach
}

func (h *testRemoteHost) WindowID() string                                       { return "win-test" }
func (h *testRemoteHost) Profile() string                                        { return h.profile }
func (h *testRemoteHost) UseProfile(name string)                                 { h.profile = name }
func (h *testRemoteHost) Language() string                                       { return "en" }
func (h *testRemoteHost) SetLanguage(string)                                     {}
func (h *testRemoteHost) Waits(func() time.Duration, func(*calls.TimedOut) bool) {}
func (h *testRemoteHost) Restarting(func())                                      {}
func (h *testRemoteHost) Settle(context.Context, *connect.Client) error          { return nil }
func (h *testRemoteHost) RequestWait() time.Duration                             { return 0 }
func (h *testRemoteHost) DeviceMode() string                                     { return harness.DeviceOff }
func (h *testRemoteHost) SetDeviceMode(string) error                             { return nil }
func (h *testRemoteHost) ResumeToken() string                                    { return "" }
func (h *testRemoteHost) Reach() harness.Reach                                   { return h.reach }

type testLocalHost struct {
	testRemoteHost
	local   *connect.Client
	backend string
	block   *harness.SwitchBlock
}

func (h *testLocalHost) LocalClient() *connect.Client             { return h.local }
func (h *testLocalHost) Backend(string) (string, error)           { return h.backend, nil }
func (h *testLocalHost) SetBackend(_, addr string) error          { h.backend = addr; return nil }
func (h *testLocalHost) NeedsRejoin(context.Context, string) bool { return false }
func (h *testLocalHost) ShellEnv(string) []string                 { return nil }
func (h *testLocalHost) CheckSwitch(context.Context, string, string) (*harness.SwitchBlock, error) {
	return h.block, nil
}

// TestTheTerminalAppAttaches verifies that the terminal app attaches to a headless program, registers all screens without mutating
// server-side doctor/status registries, exposes DoctorChecker/StatusReporter/LocaleCarrier/ClientInfo contracts, builds screens cleanly,
// and closes without error.
func TestTheTerminalAppAttaches(t *testing.T) {
	root := t.TempDir()
	// Isolate test state from host user, desktop, icebath, and managed folders.
	for name, folder := range map[string]string{"HOME": "home", "USERPROFILE": "home", "XDG_CONFIG_HOME": "home/config",
		"XDG_CACHE_HOME": "home/cache", "XDG_DATA_HOME": "home/data", "XDG_STATE_HOME": "home/state", "AppData": "home/appdata",
		"LocalAppData": "home/localappdata", profile.HomeEnv: "icebath", config.ManagedDirEnv: "managed"} {
		t.Setenv(name, filepath.Join(root, filepath.FromSlash(folder)))
	}
	t.Setenv(config.ManagedSystemEnv, "")
	// Force a dumb terminal so screen construction does not allocate shared memory.
	t.Setenv("TERM", "dumb")
	ctx, end := context.WithCancel(t.Context())
	defer end()
	cfg := config.New(filepath.Join(root, "icebath"))
	prog := kernel.ComposeHeadless(ctx, end, cfg)
	front := New()
	front.Attach(prog)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir(profile.Default), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use(profile.Default); err != nil {
		t.Fatal(err)
	}
	// Verify that every global section uses a top-level global key.
	for _, section := range cfg.Sections() {
		if section.Global && !cfg.Global(section.Key) {
			t.Errorf("section %s is marked Global but stored per-profile", section.Key)
		}
	}
	// Verify that Attach did not register window checks or sections directly on the server registries.
	if plan, err := prog.Registries.Doctor.Host().Plan(cfg, doctor.Ask{Window: true}); err != nil || len(plan) != 0 {
		t.Errorf("Attach registered terminal doctor checks on prog.Registries.Doctor: plan %v, err %v", plan, err)
	}
	if report := prog.Registries.Status.Host().Windowed(ctx, cfg, status.Brief, status.Ends, ""); len(report.Sections) != 0 {
		t.Errorf("Attach registered terminal status sections on prog.Registries.Status: %v", report.Sections)
	}
	var attached harness.Frontend = front
	_, seated := attached.(harness.Seated)
	_, reacher := attached.(harness.Reacher)
	_, sayer := attached.(harness.Sayer)
	_, shedder := attached.(harness.Shedder)
	_, mover := attached.(harness.Mover)
	_, speaker := attached.(harness.Speaker)
	_, consenter := attached.(harness.Consenter)
	_, markdown := attached.(harness.MarkdownDrawer)
	_, picker := attached.(harness.SessionPicker)
	_, identifier := attached.(harness.Identifier)
	_, doctorChecker := attached.(harness.DoctorChecker)
	_, statusReporter := attached.(harness.StatusReporter)
	_, localeCarrier := attached.(harness.LocaleCarrier)
	_, attacher := attached.(kernel.Attacher)
	if !seated || !reacher || !sayer || !shedder || !mover || !speaker || !consenter || !markdown || !picker ||
		!identifier || !doctorChecker || !statusReporter || !localeCarrier || !attacher {
		t.Errorf("terminal app missing harness interface: seated %v, reacher %v, sayer %v, shedder %v, mover %v, "+
			"speaker %v, consenter %v, markdown %v, picker %v, identifier %v, doctor %v, status %v, locales %v, attacher %v",
			seated, reacher, sayer, shedder, mover, speaker, consenter, markdown, picker,
			identifier, doctorChecker, statusReporter, localeCarrier, attacher)
	}
	wantRequests := []string{harness.RequestApproval, harness.RequestClarify, harness.RequestSecret, harness.RequestSudo}
	if got := front.ClientInfo().HandledRequests; !slices.Equal(got, wantRequests) {
		t.Errorf("ClientInfo().HandledRequests = %v, want %v", got, wantRequests)
	}
	// Verify window-side doctor checks and status sections run through the public harness interfaces.
	plan, results, err := front.DoctorChecks(ctx, &doctorv1.RunRequest{Profile: profile.Default}, true)
	if err != nil {
		t.Fatalf("DoctorChecks(planOnly) failed: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("DoctorChecks(planOnly) returned %d results, want 0", len(results))
	}
	var names []string
	for _, check := range plan.GetChecks() {
		names = append(names, check.GetName())
	}
	for _, want := range []string{"app.keys", "app.notify", "app.graphics"} {
		if !slices.Contains(names, want) {
			t.Errorf("DoctorChecks plan = %v, missing %q", names, want)
		}
	}
	answer, err := front.StatusSections(ctx, &statusv1.ReportRequest{Profile: profile.Default, Depth: statusv1.Depth_DEPTH_FULL})
	if err != nil {
		t.Fatalf("StatusSections() failed: %v", err)
	}
	if len(answer.GetSections()) != 1 || answer.GetSections()[0].GetName() != "app" || !answer.GetSections()[0].GetWindow() {
		t.Errorf("StatusSections() = %+v, want one window section named app", answer.GetSections())
	}
	// Verify bundled locale catalogs load cleanly through LocaleCarrier.
	files := front.Locales()
	if files == nil {
		t.Fatal("Locales() returned nil")
	}
	var reg languages.Registry
	reg.Register(languages.Carrying(files))
	const appKey = "Unknown language %s. Run /language to list available languages."
	if !reg.Speaks("es") || !reg.Replaces("es", appKey) {
		t.Errorf("LocaleCarrier bundle missing Spanish translation for %q", appKey)
	}
	// Verify that Seat adapts remote-only Host and LocalHost into ConnectionState and LocalClient cleanly.
	front.Seat(&testRemoteHost{
		profile: "work",
		reach:   harness.Reach{Profile: "work", Server: "https://remote.example", Fell: "remote.example"},
	})
	if front.localClient() != nil {
		t.Error("remote-only Seat set a non-nil localClient")
	}
	if st := front.connectionState(); st == nil || st.LocalBackend() || st.Profile() != "work" ||
		!strings.Contains(st.Unreached(), "remote.example") {
		t.Errorf("unexpected remote connectionState: %#v", st)
	}
	inproc := client.InProcess(prog.Server.Services, nil)
	// Every client action the terminal app declares it performs is a screen it opens under that word, so the server never offers it
	// a command that does nothing here. The session commands among them are pinned beside the chat window's own table.
	words := map[string]bool{}
	for _, screen := range front.currentApp().Screens(inproc) {
		for _, word := range slices.Concat(screen.Slash, screen.Aliases) {
			words[word] = true
		}
	}
	for _, feature := range appslash.ClientFeatures() {
		if name, ok := strings.CutPrefix(feature, "action."); !ok || !words[name] {
			t.Errorf("the terminal app declares client feature %q without a screen that performs it", feature)
		}
	}
	// Every screen the terminal app opens by a slash word is a command the server lists under that word, with something for a client
	// to show or do. A client that is no terminal learns of every view from the server alone.
	catalog, err := slashv1connect.NewSlashServiceClient(inproc).List(ctx, &slashv1.ListRequest{})
	if err != nil {
		t.Fatalf("SlashService.List failed: %v", err)
	}
	listed := map[string]*slashv1.Command{}
	for _, command := range catalog.GetCommands() {
		for _, word := range slices.Concat([]string{command.GetName()}, command.GetAliases()) {
			listed[word] = command
		}
	}
	for _, screen := range front.currentApp().Screens(inproc) {
		for _, word := range screen.Slash {
			switch command := listed[word]; {
			case command == nil:
				t.Errorf("the terminal app opens a screen with /%s, and the server lists no command under that word", word)
			case command.GetUiAction() == nil:
				t.Errorf("the server lists /%s with nothing for a client to show or do, and the terminal app opens a screen with it", word)
			}
		}
	}
	localHost := &testLocalHost{
		testRemoteHost: testRemoteHost{profile: profile.Default, reach: harness.Reach{Profile: profile.Default, Local: true}},
		local:          inproc,
		backend:        "https://saved.example",
		block:          &harness.SwitchBlock{WorkingSessions: 1},
	}
	front.Seat(localHost)
	if front.localClient() != inproc {
		t.Error("LocalHost Seat did not wire localClient")
	}
	st := front.connectionState()
	if st == nil || !st.LocalBackend() || !st.Local() {
		t.Fatalf("unexpected LocalHost connectionState: %#v", st)
	}
	if got, err := st.Backend(profile.Default); err != nil || got != "https://saved.example" {
		t.Errorf("Backend() = %q, %v", got, err)
	}
	if err := st.SetBackend(profile.Default, "https://next.example"); err != nil || localHost.backend != "https://next.example" {
		t.Errorf("SetBackend() err=%v backend=%q", err, localHost.backend)
	}
	if block, err := st.CheckSwitch(ctx, profile.Default, ""); err != nil || block == nil || block.WorkingSessions != 1 {
		t.Errorf("CheckSwitch() = %+v, %v", block, err)
	}
	// Build screens against the in-process server without a terminal, seeding the active profile as App.Run does.
	screens := front.app.Screens(inproc)
	opts := tui.Options{Settings: map[string]string{profileconfig.Active: strconv.Quote(profile.Default)}}
	if _, err := tui.New(ctx, screens, opts); err != nil {
		t.Errorf("tui.New() failed: %v", err)
	}
	if err := front.app.Close(); err != nil {
		t.Errorf("app.Close() failed: %v", err)
	}
	if err := prog.Stop(); err != nil {
		t.Errorf("prog.Stop() failed: %v", err)
	}
	// Verify Attach(nil) is guarded and does not panic.
	New().Attach(nil)
}

// TestTheServerPageSaysWhyTheWindowFellBack verifies that the connection state the server page reads says why the window uses the
// local server: work that held the move is not reported as a server that could not be reached.
func TestTheServerPageSaysWhyTheWindowFellBack(t *testing.T) {
	const held = "1 session is working on the local server. Stop them or wait for completion, then move."
	host := &testLocalHost{testRemoteHost: testRemoteHost{profile: "work",
		reach: harness.Reach{Profile: "work", Fell: "http://box:7777", Why: held, Answers: true}}}
	state := &hostConnectionState{host: host, local: host}
	if got := state.Unreached(); got != held {
		t.Fatalf("Unreached() with a held move = %q, want %q", got, held)
	}
	host.reach.Why = ""
	if got := state.Unreached(); got != "The server at http://box:7777 could not be reached." {
		t.Fatalf("Unreached() with no reason given = %q", got)
	}
	host.reach.Fell = ""
	if got := state.Unreached(); got != "" {
		t.Fatalf("Unreached() on the profile's own server = %q, want empty", got)
	}
}
