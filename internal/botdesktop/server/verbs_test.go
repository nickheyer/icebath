package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/lotekrelay/icebath/v2/internal/botdesktop"
	"github.com/lotekrelay/icebath/v2/internal/browser"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	botdesktopv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/botdesktop/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/botdesktop/v1/botdesktopv1connect"
)

// Window IDs of two clients, in the form the Icebath-Window header takes.
const (
	windowA = "00000000000000a1"
	windowB = "00000000000000b2"
)

// fixture is DesktopService and /desktop over a settings folder the test owns, on a computer without the desktop's programs or a package
// manager, so the desktop never runs and only its lease changes.
type fixture struct {
	srv     *server.Server
	verbs   *Verbs
	desktop *botdesktop.Desktop
	cfg     *config.Config
}

func compose(t *testing.T) fixture {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(config.ManagedDirEnv, filepath.Join(home, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(home, "run"))
	t.Setenv("TERMINAL_ENV", "local")
	t.Setenv("DISPLAY", "")
	t.Setenv("WAYLAND_DISPLAY", "")
	empty := filepath.Join(home, "bin")
	if err := os.MkdirAll(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", empty)
	cfg := config.New(filepath.Join(home, "icebath"))
	host := terminal.New(cfg, hooks.New(cfg))
	desktop := botdesktop.New(cfg, host, browser.New(cfg, packages.New(cfg)))
	srv := server.New(cfg)
	verbs := Register(srv, cfg, desktop)
	t.Cleanup(func() {
		srv.Close()
		desktop.Close()
		host.Close()
		cfg.Close()
	})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return fixture{srv: srv, verbs: verbs, desktop: desktop, cfg: cfg.In("default")}
}

// client returns DesktopService for a client in this process with window as its window, or with no window when window is empty.
func (f fixture) client(window string) botdesktopv1connect.DesktopServiceClient {
	interceptor := connect.ClientInterceptor(func(next connect.ClientFunc) connect.ClientFunc {
		return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
			if info, ok := connect.CallInfoForClientContext(ctx); ok && window != "" {
				info.RequestHeader().Set(server.WindowHeader, window)
			}
			return next(ctx, spec)
		}
	})
	return botdesktopv1connect.NewDesktopServiceClient(connect.NewClient(connectinprocess.New(f.srv.Services()), interceptor))
}

// run sends /desktop with line from from, the way the slash command does after an "@profile" prefix.
func (f fixture) run(ctx context.Context, from From, line string) (string, error) {
	return slash.Answered(f.verbs.Run(ctx, from, f.cfg, line))
}

// holder returns who controls the desktop now.
func (f fixture) holder() string {
	return f.desktop.Lease(f.cfg).Holder
}

// TestDesktopRefusesAVerbThatDoesNotApplyNow verifies that /desktop refuses each verb Screen.actions leaves out, with the desktop's
// state and the verbs that apply instead, and runs nothing: a stopped desktop on a computer without its programs starts, stops, takes
// a screenshot, installs and switches nothing.
func TestDesktopRefusesAVerbThatDoesNotApplyNow(t *testing.T) {
	f := compose(t)
	ctx := context.Background()
	st, err := f.desktop.Status(ctx, f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if acts := st.Actions(windowA); len(acts) != 0 {
		t.Fatalf("Actions = %v on a computer without the desktop's programs or a package manager, want an empty list", acts)
	}
	own := From{Viewer: windowA, Own: true, Here: true}
	for _, verb := range []string{"start", "stop", "stop force", "take", "take signing in", "release", "shot", "install", "switch", "keep"} {
		said, err := f.run(ctx, own, verb)
		if err == nil {
			t.Errorf("/desktop %s = %q, want it refused while it does not apply", verb, said)
			continue
		}
		if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "does not apply to the agent desktop now") ||
			!strings.Contains(err.Error(), st.Said(windowA)) {
			t.Errorf("/desktop %s refused with %v, want FailedPrecondition saying it does not apply and the desktop's state", verb, err)
		}
	}
	if holder := f.holder(); holder != botdesktop.Agent {
		t.Errorf("after the refused verbs %s has control, want the agent", holder)
	}
}

// TestDesktopGivesControlBackForItsHolderAndForceForAnyone verifies that /desktop release gives control back for the window that has it,
// that another window and a chat cannot without force, that release force works from anywhere, and that a chat which limits its
// sender's commands may not send it.
func TestDesktopGivesControlBackForItsHolderAndForceForAnyone(t *testing.T) {
	f := compose(t)
	ctx := context.Background()
	if _, err := f.desktop.Take(f.cfg, windowA, "signing in"); err != nil {
		t.Fatal(err)
	}
	if said, err := f.run(ctx, From{Viewer: windowB, Own: true}, "release"); err == nil ||
		connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("/desktop release from another window = %q, %v, want it refused while that window has no control", said, err)
	}
	if said, err := f.run(ctx, From{Chat: true}, "release"); err == nil || !strings.Contains(err.Error(), "came from no window") {
		t.Errorf("/desktop release from a chat = %q, %v, want it refused for lack of a window", said, err)
	}
	said, err := f.run(ctx, From{Viewer: windowA, Own: true}, "release")
	if err != nil || said != "The agent controls its desktop again." || f.holder() != botdesktop.Agent {
		t.Fatalf("/desktop release from the window with control = %q, %v (holder %s), want control back with the agent", said, err, f.holder())
	}
	if _, err := f.desktop.Take(f.cfg, windowA, ""); err != nil {
		t.Fatal(err)
	}
	if said, err := f.run(ctx, From{Chat: true, Limited: true}, "release force"); err == nil || !strings.Contains(err.Error(),
		"this chat may not do") || f.holder() != botdesktop.Human {
		t.Errorf("/desktop release force from a chat that limits its commands = %q, %v, want it refused", said, err)
	}
	if said, err := f.run(ctx, From{Chat: true}, "release force"); err != nil || f.holder() != botdesktop.Agent {
		t.Errorf("/desktop release force from a chat = %q, %v (holder %s), want control back with the agent", said, err, f.holder())
	}
}

// TestDesktopInstallsOnlyForAClientOnTheServersComputer verifies that /desktop install is refused to a chat, to one of icebath's own
// clients on another computer, and to a sender held to a guard, before anything is checked or claimed.
func TestDesktopInstallsOnlyForAClientOnTheServersComputer(t *testing.T) {
	f := compose(t)
	ctx := context.Background()
	for name, from := range map[string]From{"a chat": {Chat: true}, "a client on another computer": {Viewer: windowA, Own: true}} {
		if said, err := f.run(ctx, from, "install"); err == nil || !strings.Contains(err.Error(), "runs only from your icebath client") {
			t.Errorf("/desktop install from %s = %q, %v, want it refused", name, said, err)
		}
	}
	guarded := tools.WithGuard(ctx, "Only the owner of this chat may change that.")
	if said, err := f.run(guarded, From{Viewer: windowA, Own: true, Here: true}, "install"); err == nil ||
		!strings.Contains(err.Error(), "Only the owner") {
		t.Errorf("/desktop install from a guarded sender = %q, %v, want it refused with the guard's reason", said, err)
	}
	if _, err := f.verbs.installing(f.cfg, false); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("an install for a caller elsewhere = %v, want PermissionDenied", err)
	}
}

// TestDesktopHoldsTheSandboxImageToTheUsersWord verifies that /desktop switch and keep need a sender allowed to lower a protection: a
// ticket without that capability and a guarded sender are refused before the switch is looked at.
func TestDesktopHoldsTheSandboxImageToTheUsersWord(t *testing.T) {
	f := compose(t)
	guarded := tools.WithGuard(context.Background(), "Only the owner of this chat may change that.")
	for _, verb := range []string{"switch", "keep"} {
		if said, err := f.run(guarded, From{Viewer: windowA, Own: true}, verb); err == nil || !strings.Contains(err.Error(), "Only the owner") {
			t.Errorf("/desktop %s from a guarded sender = %q, %v, want it refused", verb, said, err)
		}
	}
	other := config.New(filepath.Join(t.TempDir(), "icebath"))
	t.Cleanup(func() { other.Close() })
	servertest.Ticketed(t, other)("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		for _, verb := range []string{"switch", "keep"} {
			if said, err := f.run(ctx, From{Viewer: windowA, Own: true}, verb); err == nil || !strings.Contains(err.Error(), "does not allow") {
				t.Errorf("/desktop %s through a ticket without CanLower = %q, %v, want it refused", verb, said, err)
			}
		}
	})
	guards := (&service{}).Guards()
	for _, procedure := range []string{botdesktopv1connect.DesktopServiceInstallProcedure, botdesktopv1connect.DesktopServiceSwitchProcedure} {
		if guards[procedure] != server.CanLower {
			t.Errorf("DesktopService guards %s with %q, want %q", procedure, guards[procedure], server.CanLower)
		}
	}
}

// TestDesktopSaysItsStateAndHowItIsCalled verifies the bare /desktop and /desktop status answer with the state and its details, help
// answers with the verbs, and an unknown verb or a word a verb does not take answers with the usage.
func TestDesktopSaysItsStateAndHowItIsCalled(t *testing.T) {
	f := compose(t)
	ctx := context.Background()
	st, err := f.desktop.Status(ctx, f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"", "status"} {
		said, err := f.run(ctx, From{Viewer: windowA, Own: true}, line)
		if err != nil || !strings.HasPrefix(said, "**Agent desktop**, profile default: "+st.Said(windowA)) ||
			!strings.Contains(said, "- Runs: On the server's computer") {
			t.Errorf("/desktop %s = %q, %v, want the state and where it runs", line, said, err)
		}
	}
	if said, err := f.run(ctx, From{}, "help"); err != nil || !strings.Contains(said, "`release [force]`") {
		t.Errorf("/desktop help = %q, %v, want the verbs", said, err)
	}
	for line, want := range map[string]string{"dance": "/desktop has no dance", "stop now": "takes only force after it",
		"shot twice": "takes nothing after it", "status please": "takes nothing after it"} {
		if said, err := f.run(ctx, From{}, line); err != nil || !strings.Contains(said, Usage) || !strings.Contains(said, want) {
			t.Errorf("/desktop %s = %q, %v, want the usage and %q", line, said, err, want)
		}
	}
}

// TestDesktopServiceActsForTheCallingWindow verifies that Take, Release, Status and Thumbnail with no viewer act for the window that
// calls them, that a call from no window must give a viewer, and that Stop refuses while a human has control unless force is set.
func TestDesktopServiceActsForTheCallingWindow(t *testing.T) {
	f := compose(t)
	ctx := t.Context()
	a, b := f.client(windowA), f.client(windowB)
	if _, err := f.client("").Take(ctx, &botdesktopv1.TakeRequest{}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("Take with no viewer from no window = %v, want InvalidArgument", err)
	}
	taken, err := a.Take(ctx, &botdesktopv1.TakeRequest{Reason: "checking"})
	if err != nil {
		t.Fatal(err)
	}
	if want := (botdesktop.Lease{Viewer: windowA}).Hash(); taken.GetHolder() != botdesktop.Human || taken.GetViewerHash() != want {
		t.Fatalf("Take from window A = %v, want window A in control (hash %s)", taken, want)
	}
	mine, err := a.Status(ctx, &botdesktopv1.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(mine.GetActions(), botdesktop.ActRelease) || !strings.Contains(mine.GetState(), "You still have control (checking)") {
		t.Errorf("Status for window A = %v, %q, want release offered to the window with control", mine.GetActions(), mine.GetState())
	}
	theirs, err := b.Status(ctx, &botdesktopv1.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(theirs.GetActions(), botdesktop.ActRelease) || !strings.Contains(theirs.GetState(), "A human still has control") {
		t.Errorf("Status for window B = %v, %q, want release left out for a window without control", theirs.GetActions(), theirs.GetState())
	}
	named, err := b.Status(ctx, &botdesktopv1.StatusRequest{Viewer: windowA})
	if err != nil || !slices.Contains(named.GetActions(), botdesktop.ActRelease) {
		t.Errorf("Status from window B for viewer A = %v, %v, want the named viewer's actions", named.GetActions(), err)
	}
	if reply, err := b.Thumbnail(ctx, &botdesktopv1.ThumbnailRequest{}); err != nil || reply.GetSuppressed() != humanHasControl ||
		reply.GetPath() != "" {
		t.Errorf("Thumbnail while a human has control = %v, %v, want it withheld", reply, err)
	}
	if _, err := b.Stop(ctx, &botdesktopv1.StopRequest{}); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("Stop without force while a human has control = %v, want PermissionDenied", err)
	}
	if _, err := b.Release(ctx, &botdesktopv1.ReleaseRequest{}); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("Release from window B = %v, want PermissionDenied while window A has control", err)
	}
	released, err := a.Release(ctx, &botdesktopv1.ReleaseRequest{})
	if err != nil || released.GetHolder() != botdesktop.Agent {
		t.Fatalf("Release from window A = %v, %v, want control back with the agent", released, err)
	}
	if _, err := b.Take(ctx, &botdesktopv1.TakeRequest{}); err != nil {
		t.Fatal(err)
	}
	stopped, err := a.Stop(ctx, &botdesktopv1.StopRequest{Force: true})
	if err != nil || stopped.GetStopped() || stopped.GetStatus().GetLease().GetHolder() != botdesktop.Agent {
		t.Errorf("Stop with force = %v, %v, want control back with the agent and nothing stopped", stopped, err)
	}
}

// TestWatchSendsTheWholeStateAtOnceAndAfterEveryLeaseChange verifies that Watch sends the desktop's state when it opens and the whole
// state again after control moves, for the calling window, so a client never merges a change into the state it has.
func TestWatchSendsTheWholeStateAtOnceAndAfterEveryLeaseChange(t *testing.T) {
	f := compose(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	stream, err := f.client(windowA).Watch(ctx, &botdesktopv1.WatchRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	// until reads states until one satisfies want, since the desktop may report a change twice.
	until := func(what string, want func(*botdesktopv1.Screen) bool) *botdesktopv1.Screen {
		t.Helper()
		for {
			status, err := stream.Receive()
			if err != nil {
				t.Fatalf("waiting for %s: %v", what, err)
			}
			if want(status) {
				return status
			}
		}
	}
	first := until("the state at once", func(*botdesktopv1.Screen) bool { return true })
	if first.GetLease().GetHolder() != botdesktop.Agent || first.GetProfile() != "default" || first.GetState() == "" {
		t.Fatalf("first state = %v, want the profile's state with the agent in control", first)
	}
	if _, err := f.desktop.Take(f.cfg, windowA, "watching"); err != nil {
		t.Fatal(err)
	}
	held := until("the state after the take", func(s *botdesktopv1.Screen) bool { return s.GetLease().GetHolder() == botdesktop.Human })
	if !slices.Contains(held.GetActions(), botdesktop.ActRelease) || !strings.Contains(held.GetState(), "You still have control (watching)") {
		t.Errorf("state after the take = %v, %q, want release offered to the watching window", held.GetActions(), held.GetState())
	}
	if _, err := f.desktop.Release(f.cfg, botdesktop.Handback{Viewer: windowA}); err != nil {
		t.Fatal(err)
	}
	back := until("the state after the release", func(s *botdesktopv1.Screen) bool { return s.GetLease().GetHolder() == botdesktop.Agent })
	if slices.Contains(back.GetActions(), botdesktop.ActRelease) {
		t.Errorf("state after the release offers %v, want release left out", back.GetActions())
	}
}
