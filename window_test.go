package icebath

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	profilev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
)

// unset clears the variable name for the rest of the test, and gives it back as it was when the test ends.
func unset(t *testing.T, name string) {
	t.Helper()
	t.Setenv(name, "")
	os.Unsetenv(name)
}

// TestAWindowFollowsItsProfile verifies that a client holds its window on its profile on the server: a rename another window makes moves
// the window to the new name, and a deletion moves it to the default profile, each told with EventProfile, whether the server told the
// window or the window found out when it held the profile again.
func TestAWindowFollowsItsProfile(t *testing.T) {
	dir := isolated(t)
	srv := serving(t, ServerOptions{Dir: dir, Private: true})
	ctx := timed(t)
	other, err := srv.Client(ctx, ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	profiles := profilev1connect.NewProfileServiceClient(other.Conn())
	if _, err := profiles.Create(ctx, &profilev1.CreateRequest{Name: "work"}); err != nil {
		t.Fatal(err)
	}
	events := newHeard()
	c, err := srv.Client(ctx, ClientOptions{Profile: "work", Events: events.hear})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := profiles.Rename(ctx, &profilev1.RenameRequest{Old: "work", New: "job", Others: true}); err != nil {
		t.Fatal(err)
	}
	if moved := events.await(t, EventProfile, 1); moved.Profile != "job" || c.Profile() != "job" || c.Reach().Profile != "job" ||
		!strings.Contains(moved.Text, "job") {
		t.Errorf("after a rename the window works in %q (event %+v), want job", c.Profile(), moved)
	}
	if _, err := profiles.Delete(ctx, &profilev1.DeleteRequest{Name: "job", Others: true}); err != nil {
		t.Fatal(err)
	}
	if moved := events.await(t, EventProfile, 2); moved.Profile != profile.Default || c.Profile() != profile.Default {
		t.Errorf("after a deletion the window works in %q (event %+v), want the default profile", c.Profile(), moved)
	}
	if err := pinged(t, c); err != nil {
		t.Errorf("a ping after the profile moved failed: %v", err)
	}
}

// TestSettingsAreFollowedFromTheirValueOn verifies that FollowSettings calls first with the value a setting has as the follow starts
// and then with each change another client makes, and that Value reads the same value.
func TestSettingsAreFollowedFromTheirValueOn(t *testing.T) {
	dir := isolated(t)
	srv := serving(t, ServerOptions{Dir: dir, Private: true})
	ctx := timed(t)
	c, err := srv.Client(ctx, ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	calls := make(chan []Change, 16)
	following, stop := context.WithCancel(ctx)
	followed := make(chan error, 1)
	go func() {
		followed <- c.FollowSettings(following, "", []string{extensionsconfig.Debug}, func(changes []Change) { calls <- changes })
	}()
	await := func(what string) []Change {
		t.Helper()
		select {
		case changes := <-calls:
			return changes
		case <-ctx.Done():
			t.Fatalf("FollowSettings never called with %s", what)
			return nil
		}
	}
	first := await("the value as the follow starts")
	if len(first) != 1 || first[0].Key != extensionsconfig.Debug || first[0].JSON != "false" {
		t.Errorf("the first call = %+v, want %s as it is", first, extensionsconfig.Debug)
	}
	if _, err := configv1connect.NewConfigServiceClient(clientOf(t, srv).Conn()).Set(ctx, &configv1.SetRequest{Key: extensionsconfig.Debug,
		Value: "true"}); err != nil {
		t.Fatal(err)
	}
	if changed := await("the change"); len(changed) != 1 || changed[0].JSON != "true" || !changed[0].Found {
		t.Errorf("the change = %+v, want %s true", changed, extensionsconfig.Debug)
	}
	if value, found, err := c.Value(ctx, extensionsconfig.Debug, ""); err != nil || !found || value != "true" {
		t.Errorf("Value() = (%q, %t, %v), want true", value, found, err)
	}
	stop()
	if err := <-followed; !errors.Is(err, context.Canceled) {
		t.Errorf("FollowSettings() ended with %v, want the end of its context", err)
	}
	if err := c.FollowSettings(ctx, "", nil, func([]Change) { t.Error("FollowSettings() with no keys called back") }); err != nil {
		t.Errorf("FollowSettings() with no keys = %v, want nil at once", err)
	}
}

// clientOf returns a client of srv for the test, closed when the test ends.
func clientOf(t *testing.T, srv *Server) *Client {
	t.Helper()
	c, err := srv.Client(timed(t), ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// TestAWindowReportsWhatItShows verifies that an activity report reaches the server, that one naming more sessions than a report holds
// sends the first ones, and that the server refuses a basis that is neither of the two.
func TestAWindowReportsWhatItShows(t *testing.T) {
	dir := isolated(t)
	srv := serving(t, ServerOptions{Dir: dir, Private: true})
	ctx := timed(t)
	c := clientOf(t, srv)
	shown := make([]string, PresenceSessionsMost+4)
	for i := range shown {
		shown[i] = "session-" + strings.Repeat("a", i+1)
	}
	if err := c.Report(ctx, Activity{Sessions: shown, Idle: 3 * time.Second}); err != nil {
		t.Errorf("Report() of %d sessions = %v, want the first %d sent", len(shown), err, PresenceSessionsMost)
	}
	if err := c.Report(ctx, Activity{Away: true}); err != nil {
		t.Errorf("Report() of a user who left = %v", err)
	}
	if err := c.Report(ctx, Activity{Basis: "elsewhere"}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("Report() with an unknown basis = %v, want InvalidArgument", err)
	}
}

// TestTheBrowserIsElsewhereInARemoteShell verifies that a client of the server in this process finds the user's browser on the server's
// computer, and elsewhere once this process runs in a shell reached over SSH.
func TestTheBrowserIsElsewhereInARemoteShell(t *testing.T) {
	dir := isolated(t)
	srv := serving(t, ServerOptions{Dir: dir, Private: true})
	ctx := timed(t)
	c := clientOf(t, srv)
	for _, name := range []string{"SSH_CLIENT", "SSH_TTY", "CLOUD_SHELL", "CODESPACES", "CODESPACE_NAME", "GITPOD_WORKSPACE_ID", "REPL_ID",
		"STACKBLITZ"} {
		unset(t, name)
	}
	if credentials.Remote() || c.BrowserElsewhere(ctx) {
		t.Error("BrowserElsewhere() = true for a client of the server in this process")
	}
	t.Setenv("SSH_CLIENT", "192.0.2.10 50000 22")
	if !c.BrowserElsewhere(ctx) {
		t.Error("BrowserElsewhere() = false in a shell reached over SSH")
	}
}
