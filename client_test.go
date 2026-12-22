package icebath

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
)

// TestAClientOfTheServerInThisProcessPlugsIn verifies everything a program gets from a client of its own server: a window ID, the
// server's active profile, a resolved language, no offered computer, no switch that needs another server, the shell environment of the
// folder and profile, a live call through the connection and the join told as an event.
func TestAClientOfTheServerInThisProcessPlugsIn(t *testing.T) {
	dir := isolated(t)
	srv := serving(t, ServerOptions{Dir: dir})
	events := newHeard()
	ctx := timed(t)
	c, err := srv.Client(ctx, ClientOptions{Answers: true, Events: events.hear})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(c.Window()) {
		t.Errorf("Window() = %q, want 32 lowercase hexadecimal characters", c.Window())
	}
	if c.Reach().Profile != profile.Default || c.Reach().Server != "" || c.Reach().Local {
		t.Errorf("Reach() = %+v, want the server in this process on profile default", c.Reach())
	}
	if c.Language() == "" {
		t.Error("the client resolved no language")
	}
	if c.DeviceMode() != DeviceOff {
		t.Errorf("DeviceMode() = %q, want %q for a client that offers no computer", c.DeviceMode(), DeviceOff)
	}
	if err := c.SetDeviceMode(DeviceAsk); !errors.Is(err, errUnoffered) {
		t.Errorf("SetDeviceMode() on a client that offers no computer = %v, want the refusal", err)
	}
	if c.NeedsReconnect(profile.Default) {
		t.Error("NeedsReconnect(default) = true for a profile with no saved server")
	}
	if block, err := c.SwitchBlock(ctx, profile.Default, ""); block != nil || err != nil {
		t.Errorf("SwitchBlock() = (%+v, %v), want nothing", block, err)
	}
	env := c.ShellEnv("")
	for _, want := range []string{config.HomeVariable + "=" + dir, config.ProfileVariable + "=" + profile.Default} {
		if !slices.Contains(env, want) {
			t.Errorf("ShellEnv() = %v, want %s", env, want)
		}
	}
	if _, err := configv1connect.NewConfigServiceClient(c.Conn()).Value(ctx, &configv1.ValueRequest{Key: serverconfig.Address}); err != nil {
		t.Errorf("a live ConfigService.Value failed: %v", err)
	}
	if joined := events.await(t, EventJoined, 1); joined.Hello == nil || joined.Reach.Profile != profile.Default || joined.Text == "" {
		t.Errorf("EventJoined = %+v, want the hello, the profile and a sentence", joined)
	}
	select {
	case <-c.Left():
		t.Error("Left() is closed while the server runs")
	default:
	}
	if err := srv.Stop(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.Left():
	case <-ctx.Done():
		t.Fatal("Left() stayed open after the server stopped")
	}
}

// TestALabelTheServerRefusesStillAnswers verifies that a window whose name the server cannot take is declared under the nearest name it
// takes and keeps the request kinds and client features it named, so one malformed field never costs it its approvals.
func TestALabelTheServerRefusesStillAnswers(t *testing.T) {
	isolated(t)
	far := remoteServer(t, "secret-password-6", profile.Default)
	c, err := Remote(timed(t), far.link(t), ClientOptions{Label: Label{Name: "My App", Version: "9.9"}, Answers: true,
		Handles: []string{RequestApproval, RequestClarify}, Features: []string{"custom_views"}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	windows := far.srv.Windows
	label, ok := windows.Label(c.Window())
	switch {
	case !ok || label.Name != "my-app" || label.Version != "9.9":
		t.Errorf("the server labels the window %+v (%t), want my-app 9.9", label, ok)
	case !windows.Answers(c.Window()):
		t.Error("the window answers no server requests")
	case !slices.Equal(windows.HandledRequests(c.Window()), []string{RequestApproval, RequestClarify}):
		t.Errorf("the window handles %v, want approval and clarify", windows.HandledRequests(c.Window()))
	case !slices.Equal(windows.ClientFeatures(c.Window()), []string{"custom_views"}):
		t.Errorf("the window declared the client features %v, want custom_views", windows.ClientFeatures(c.Window()))
	}
	if reach := c.Reach(); reach.Server != Redacted(far.link(t)) || reach.Profile != profile.Default {
		t.Errorf("Reach() = %+v, want the server at %s on profile default", reach, Redacted(far.link(t)))
	}
	if c.NeedsReconnect("work") || c.ShellEnv("") != nil {
		t.Error("a client made with Remote needs a reconnect, or carries a settings folder it does not have")
	}
}

// TestRemoteSaysWhyItReachesNoServer verifies that a wrong password, a server that does not answer and a redirect each fail the connect
// with an UnreachedError, and that a redirect never takes the password anywhere.
func TestRemoteSaysWhyItReachesNoServer(t *testing.T) {
	isolated(t)
	far := remoteServer(t, "secret-password-7", profile.Default)
	wrong, err := Normalize(far.web.URL, "not-the-password")
	if err != nil {
		t.Fatal(err)
	}
	_, err = Remote(timed(t), wrong, ClientOptions{})
	if unreached, ok := errors.AsType[*UnreachedError](err); !ok || !unreached.Rejected || unreached.Fix == "" ||
		strings.Contains(err.Error(), "not-the-password") {
		t.Errorf("Remote() with a wrong password = %v, want a rejected UnreachedError that hides the password", err)
	}
	var asked atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { asked.Add(1) }))
	defer target.Close()
	redirect := httptest.NewServer(http.RedirectHandler(target.URL, http.StatusTemporaryRedirect))
	defer redirect.Close()
	through, err := Normalize(redirect.URL, "secret-password-7")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Remote(timed(t), through, ClientOptions{}); err == nil {
		t.Error("Remote() through a redirect reached a server")
	}
	if n := asked.Load(); n != 0 {
		t.Errorf("the redirect's target got %d requests, want none", n)
	}
	far.answer(false)
	_, err = Remote(timed(t), far.link(t), ClientOptions{})
	if unreached, ok := errors.AsType[*UnreachedError](err); !ok || unreached.Rejected {
		t.Errorf("Remote() to a server that does not answer = %v, want an UnreachedError that is not a refusal", err)
	}
}

// TestLocalAttachesAndLeftClosesWhenTheHostLeaves verifies that Local attaches to the program that hosts the folder through its control
// channel, tells EventHostLeft and closes Left once that program stops, and that a folder nothing serves fails with an AttachError
// that says what to do.
func TestLocalAttachesAndLeftClosesWhenTheHostLeaves(t *testing.T) {
	dir := isolated(t)
	if _, err := Local(timed(t), dir, ClientOptions{}); err == nil {
		t.Fatal("Local() attached in a folder nothing serves")
	} else if attach, ok := errors.AsType[*AttachError](err); !ok || attach.Verdict.Action != ActServeHere {
		t.Errorf("Local() in a folder nothing serves = %v, want an AttachError that says to serve the folder here", err)
	}
	holder := startHelper(t, "embedded", dir)
	holder.await(t, "helper ready")
	events := newHeard()
	c, err := Local(timed(t), dir, ClientOptions{Answers: true, DesktopLocal: true, Events: events.hear})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if reach := c.Reach(); !reach.Local || !strings.HasPrefix(reach.Server, "http://") {
		t.Errorf("Reach() = %+v, want the folder's server attached through its control channel", reach)
	}
	if err := pinged(t, c); err != nil {
		t.Fatalf("a ping to the folder's server failed: %v", err)
	}
	holder.stop(t)
	if left := events.await(t, EventHostLeft, 1); !left.Embedded {
		t.Errorf("EventHostLeft = %+v, want the host marked as a program with an embedded server", left)
	}
	select {
	case <-c.Left():
	case <-timed(t).Done():
		t.Fatal("Left() stayed open after the host stopped")
	}
}

// TestAClosedClientMakesNoCalls verifies that every call through a closed client fails with Unavailable and ErrClosed, and that Close is
// safe to call again.
func TestAClosedClientMakesNoCalls(t *testing.T) {
	dir := isolated(t)
	srv := serving(t, ServerOptions{Dir: dir, Private: true})
	c, err := srv.Client(timed(t), ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := pinged(t, c); connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, ErrClosed) {
		t.Errorf("a ping through a closed client = %v, want Unavailable with ErrClosed", err)
	}
	if err := c.Close(); err != nil {
		t.Errorf("a second Close() = %v", err)
	}
	if _, err := c.Hello(timed(t), Cursors{}); !errors.Is(err, ErrClosed) {
		t.Errorf("Hello() through a closed client = %v, want ErrClosed", err)
	}
	if _, err := c.Contribute(Own{}); !errors.Is(err, ErrClosed) {
		t.Errorf("Contribute() to a closed client = %v, want ErrClosed", err)
	}
}

// TestObserveAndEnsureSayWhatServesTheFolder verifies the public observation of a folder nothing serves and of one a program hosts.
func TestObserveAndEnsureSayWhatServesTheFolder(t *testing.T) {
	dir := isolated(t)
	seen := Observe(timed(t), dir)
	if next, err := seen.Next(); seen.State != StateAbsent || err != nil || next != ActServeHere {
		t.Errorf("an empty folder is %s, next %q (%v), want absent and serve here", seen.State, next, err)
	}
	if verdict := Ensure(timed(t), dir, Ensuring{Retire: true, Profile: profile.Default}); verdict.Action != ActServeHere ||
		verdict.Message() == "" {
		t.Errorf("Ensure() on an empty folder = %+v, want serve here with a message", verdict)
	}
	holder := startHelper(t, "embedded", dir)
	holder.await(t, "helper ready")
	seen = Observe(timed(t), dir)
	if seen.State != StateHosted || !seen.Server.Embedded || seen.Server.PID != holder.pid() || seen.Server.Instance == "" ||
		seen.Outdated() || seen.Older() {
		t.Errorf("a folder a program hosts is %+v, want hosted by the helper with this build", seen)
	}
	if verdict := Ensure(timed(t), dir, Ensuring{}); verdict.Action != ActAttach {
		t.Errorf("Ensure() on a hosted folder = %+v, want attach", verdict)
	}
	holder.stop(t)
}

// TestASavedServerIsKeptAsAUserTypedIt verifies that Save keeps the address a client dials for what a user typed, keeps a password the
// profile saved when only the port changes, and that an empty address removes the saved server.
func TestASavedServerIsKeptAsAUserTypedIt(t *testing.T) {
	dir := folderWith(t, isolated(t))
	if err := Save(dir, profile.Default, "box.example:9000"); err != nil {
		t.Fatal(err)
	}
	if saved, err := Saved(dir, profile.Default); err != nil || saved != "http://box.example:9000" {
		t.Errorf("Saved() = (%q, %v), want http://box.example:9000", saved, err)
	}
	withPassword, err := Normalize("http://box.example:9000", "secret-password-8")
	if err != nil {
		t.Fatal(err)
	}
	if err := Save(dir, profile.Default, withPassword); err != nil {
		t.Fatal(err)
	}
	if err := Save(dir, profile.Default, "http://box.example:9100"); err != nil {
		t.Fatal(err)
	}
	saved, err := Saved(dir, profile.Default)
	if err != nil || !strings.Contains(saved, "secret-password-8") || !strings.HasSuffix(saved, ":9100") {
		t.Errorf("Saved() after a port change = (%q, %v), want the new port with the password kept", saved, err)
	}
	if shown := Redacted(saved); shown != "http://box.example:9100" {
		t.Errorf("Redacted() = %q, want the address without its password", shown)
	}
	info, err := os.Stat(filepath.Join(dir, "profiles", profile.Default, "server.json"))
	if err != nil || runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		t.Errorf("the saved server file is %v (%v), want it readable by this account only", info, err)
	}
	if err := Save(dir, profile.Default, ""); err != nil {
		t.Fatal(err)
	}
	if saved, err := Saved(dir, profile.Default); err != nil || saved != "" {
		t.Errorf("Saved() after removing it = (%q, %v), want empty", saved, err)
	}
}

// TestTheComputerIsOfferedAsTheUserChose verifies that a client given DeviceOptions keeps the mode the user chose in this computer's
// settings folder, refuses a mode that is no mode, and reads the mode another program keeps there.
func TestTheComputerIsOfferedAsTheUserChose(t *testing.T) {
	dir := isolated(t)
	srv := serving(t, ServerOptions{Dir: dir, Private: true})
	device := t.TempDir()
	c, err := srv.Client(timed(t), ClientOptions{Device: &DeviceOptions{Dir: device, Driver: func() string { return "" }}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if c.DeviceMode() != DeviceOff {
		t.Errorf("a fresh computer is offered as %q, want off", c.DeviceMode())
	}
	if err := c.SetDeviceMode(DeviceAsk); err != nil {
		t.Fatal(err)
	}
	if c.DeviceMode() != DeviceAsk {
		t.Errorf("DeviceMode() = %q after it was set to ask", c.DeviceMode())
	}
	data, err := os.ReadFile(filepath.Join(device, "device.json"))
	if err != nil {
		t.Fatal(err)
	}
	var kept struct {
		ID   string `json:"device_id"`
		Mode string `json:"mode"`
	}
	if err := json.Unmarshal(data, &kept); err != nil || kept.Mode != DeviceAsk || kept.ID == "" {
		t.Errorf("this computer keeps %s, want its ID and the mode ask", data)
	}
	if err := c.SetDeviceMode("sometimes"); err == nil {
		t.Error("SetDeviceMode() took a mode that is no mode")
	}
}
