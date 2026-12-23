package slash

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/remote"
	remoteserver "github.com/lotekrelay/icebath/v2/internal/remote/server"
	remotestatus "github.com/lotekrelay/icebath/v2/internal/remote/status"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// fixture is /server over a settings folder of its own with the profiles default and other.
type fixture struct {
	cfg     *config.Config
	remote  *remote.Remote
	command slash.Command
}

func compose(t *testing.T) fixture {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", filepath.Join(dir, "home"))
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	srv := server.New(cfg)
	su := status.New(cfg)
	rm := remote.New(cfg)
	remotestatus.Register(su, rm)
	var registry slash.Registry
	Register(&registry, remoteserver.Register(srv, cfg, rm), su)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, profile := range []string{"default", "other"} {
		if err := os.MkdirAll(cfg.ProfileDir(profile), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	for _, command := range registry.Commands(cfg) {
		if command.Name == "server" {
			return fixture{cfg: cfg, remote: rm, command: command}
		}
	}
	t.Fatal("/server is not registered")
	return fixture{}
}

// run sends /server with argument as the caller in ctx.
func (f fixture) run(ctx context.Context, argument string) (string, error) {
	return f.command.Run(ctx, &slash.Call{Argument: argument, Config: f.cfg, Platform: "tui"})
}

// ticketed runs check inside a request a profile-scoped ticket of a second settings folder authenticated: a caller that reaches profile
// default alone and holds no capability to lower a protection.
func ticketed(t *testing.T, check func(ctx context.Context)) {
	t.Helper()
	other := config.New(filepath.Join(t.TempDir(), "icebath"))
	t.Cleanup(func() { other.Close() })
	servertest.Ticketed(t, other)("default", server.PurposeNativeHTTP, server.ScopeProfile, check)
}

// TestServerSavesAndClearsTheServerOfAProfileForTheUserAlone verifies that /server connect saves the server a profile's clients use only
// for a caller allowed to lower a protection, for the profile @profile names, and that /server disconnect clears it.
func TestServerSavesAndClearsTheServerOfAProfileForTheUserAlone(t *testing.T) {
	f := compose(t)
	ctx := context.Background()
	if f.command.UiAction == nil || f.command.UiAction.Target != "server" || !f.command.LocalOnly {
		t.Fatalf("/server = %+v, want the server view of icebath's own clients", f.command)
	}
	guarded := tools.WithGuard(ctx, "Only the owner of this chat may change that.")
	if said, err := f.run(guarded, "connect 192.168.1.20 secret-pass"); err == nil || !strings.Contains(err.Error(), "Only the owner") {
		t.Fatalf("/server connect from a guarded sender = %q, %v, want it refused", said, err)
	}
	ticketed(t, func(ctx context.Context) {
		if said, err := f.run(ctx, "connect 192.168.1.20 secret-pass"); err == nil || !strings.Contains(err.Error(), "does not allow") {
			t.Errorf("/server connect through a ticket without CanLower = %q, %v, want it refused", said, err)
		}
	})
	if got, _ := f.remote.Saved("default"); got != "" {
		t.Fatalf("a refused /server connect saved %q", got)
	}
	said, err := f.run(ctx, "connect 192.168.1.20 secret-pass")
	if err != nil || !strings.Contains(said, "connect to the server at http://192.168.1.20:7433") || strings.Contains(said, "secret-pass") {
		t.Fatalf("/server connect = %q, %v", said, err)
	}
	if got, _ := f.remote.Saved("default"); got != "http://icebath:secret-pass@192.168.1.20:7433" {
		t.Fatalf("saved %q", got)
	}
	if _, err := f.run(ctx, "@other connect http://icebath:other-pass@box.lan:7433"); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.remote.Saved("other"); got != "http://icebath:other-pass@box.lan:7433" {
		t.Fatalf("saved %q for @other", got)
	}
	if said, err := f.run(ctx, "connect box.lan"); err == nil || !strings.Contains(err.Error(), "password") {
		t.Fatalf("/server connect without a password = %q, %v, want it refused", said, err)
	}
	if said, err := f.run(ctx, "disconnect"); err != nil || !strings.Contains(said, "connect to this server") {
		t.Fatalf("/server disconnect = %q, %v", said, err)
	}
	if got, _ := f.remote.Saved("default"); got != "" {
		t.Fatalf("saved %q after /server disconnect", got)
	}
	if got, _ := f.remote.Saved("other"); got == "" {
		t.Fatal("/server disconnect cleared the server of another profile")
	}
}

// TestServerShowsThePasswordOnlyToACallerThatMaySeeIt verifies that the bare /server answers with the server section and the link for
// another computer, and that a caller held to one profile gets neither the password nor the link.
func TestServerShowsThePasswordOnlyToACallerThatMaySeeIt(t *testing.T) {
	f := compose(t)
	ctx := context.Background()
	if err := f.remote.Save("default", "http://icebath:saved-password@192.168.1.20:7433"); err != nil {
		t.Fatal(err)
	}
	said, err := f.run(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"**Server**", "Server for this profile", "Another server at http://192.168.1.20:7433",
		"**Connect from another computer**", "listens on no network address"} {
		if !strings.Contains(said, want) {
			t.Errorf("/server is missing %q:\n%s", want, said)
		}
	}
	if strings.Contains(said, "saved-password") {
		t.Errorf("/server printed the whole password of the saved server:\n%s", said)
	}
	ticketed(t, func(ctx context.Context) {
		scoped, err := f.run(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(scoped, remote.Withheld) || strings.Contains(scoped, "Connect from another computer") ||
			strings.Contains(scoped, "saved-password") {
			t.Errorf("/server by a profile-scoped caller:\n%s", scoped)
		}
		if said, err := f.run(ctx, "link"); err == nil || !strings.Contains(err.Error(), "reaches one profile only") {
			t.Errorf("/server link by a profile-scoped caller = %q, %v, want it refused", said, err)
		}
	})
	if said, err := f.run(ctx, "link"); err != nil || !strings.Contains(said, "listens on no network address") {
		t.Errorf("/server link = %q, %v", said, err)
	}
}

// TestServerAnswersHelpAndMistakesAsReplies verifies that help and a mistyped verb are answered rather than failed.
func TestServerAnswersHelpAndMistakesAsReplies(t *testing.T) {
	f := compose(t)
	ctx := context.Background()
	for _, argument := range []string{"help", "connect --help"} {
		if said, err := f.run(ctx, argument); err != nil || !strings.Contains(said, "`disconnect`") {
			t.Errorf("/server %s = %q, %v, want the guide", argument, said, err)
		}
	}
	for _, argument := range []string{"join box.lan", "disconnect now", "connect", "link now"} {
		if said, err := f.run(ctx, argument); err != nil || !strings.Contains(said, "/server usage:") {
			t.Errorf("/server %s = %q, %v, want the usage", argument, said, err)
		}
	}
	if said, err := f.run(ctx, "check"); err == nil || !strings.Contains(err.Error(), "has no saved server") {
		t.Errorf("/server check with no saved server = %q, %v", said, err)
	}
}
