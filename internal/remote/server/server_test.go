package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/remote"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	remotev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/remote/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/remote/v1/remotev1connect"
	serverv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
)

// saved is the link the tests save, with the password a caller on this computer with host scope gets.
const saved = "http://icebath:saved-password@192.168.1.20:7433"

// composed is a server over a settings folder of its own with the profiles default and other, RemoteService registered on it.
type composed struct {
	cfg    *config.Config
	srv    *server.Server
	remote *remote.Remote
	verbs  *Verbs
}

func compose(t *testing.T) composed {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", filepath.Join(dir, "home"))
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	srv := server.New(cfg)
	rm := remote.New(cfg)
	verbs := Register(srv, cfg, rm)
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
	return composed{cfg: cfg, srv: srv, remote: rm, verbs: verbs}
}

// client returns a RemoteService client of c inside this process, a caller on this computer with host scope.
func (c composed) client() remotev1connect.RemoteServiceClient {
	return remotev1connect.NewRemoteServiceClient(client.InProcess(c.srv.Services, client.NewIdentity("default")))
}

// ticketed runs check inside a request a profile-scoped ticket of a second settings folder authenticated: a caller that reaches profile
// default alone, holds no capability to lower a protection and is not on this computer with host scope.
func ticketed(t *testing.T, check func(ctx context.Context)) {
	t.Helper()
	other := config.New(filepath.Join(t.TempDir(), "icebath"))
	t.Cleanup(func() { other.Close() })
	servertest.Ticketed(t, other)("default", server.PurposeNativeHTTP, server.ScopeProfile, check)
}

// pinging answers ServerService.Ping as an icebath server does.
type pinging struct {
	serverv1connect.UnimplementedServerServiceHandler
}

func (pinging) Ping(context.Context, *serverv1.PingRequest) (*serverv1.PingResponse, error) {
	return &serverv1.PingResponse{Pong: true}, nil
}

// answering starts a server that answers Ping to a request with password as Basic auth and refuses any other with 401.
func answering(t *testing.T, password string) *httptest.Server {
	t.Helper()
	services := connect.NewServer()
	serverv1connect.RegisterServerServiceHandler(services, pinging{})
	mux := http.NewServeMux()
	connecthttp.Mount(mux, services)
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, given, ok := r.BasicAuth(); !ok || given != password {
			http.Error(w, "Invalid password.", http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(web.Close)
	return web
}

// TestOnlyACallerHereWithHostScopeGetsThePasswordOfTheSavedServer verifies that Get gives the whole address to a caller on this computer
// with host scope, so it can connect there, and to any other caller the address without credentials and whether a password is saved.
func TestOnlyACallerHereWithHostScopeGetsThePasswordOfTheSavedServer(t *testing.T) {
	c := compose(t)
	if err := c.remote.Save("default", saved); err != nil {
		t.Fatal(err)
	}
	got, err := c.client().Get(t.Context(), &remotev1.GetRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got.GetProfile() != "default" || got.GetAddress() != saved || got.GetShown() != "http://192.168.1.20:7433" || !got.GetHasPassword() ||
		!got.GetCleartext() || got.GetProblem() != "" {
		t.Fatalf("Get() in process = %+v, want the whole address", got)
	}
	s := &service{verbs: c.verbs}
	// A caller that is neither in this process nor ticketed connected with the server password from wherever it is.
	away, err := s.Get(context.Background(), &remotev1.GetRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if away.GetAddress() != "http://192.168.1.20:7433" || !away.GetHasPassword() || strings.Contains(away.String(), "saved-password") {
		t.Fatalf("Get() by a password caller = %+v, want the address without credentials", away)
	}
	ticketed(t, func(ctx context.Context) {
		scoped, err := s.Get(ctx, &remotev1.GetRequest{Profile: "default"})
		if err != nil {
			t.Fatal(err)
		}
		if scoped.GetAddress() != "http://192.168.1.20:7433" || strings.Contains(scoped.String(), "saved-password") {
			t.Errorf("Get() by a profile-scoped caller = %+v, want the address without credentials", scoped)
		}
		if _, err := s.Get(ctx, &remotev1.GetRequest{Profile: "other"}); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("Get() of another profile by a profile-scoped caller = %v, want PermissionDenied", err)
		}
	})
	if reads := s.Reads(); !slices.Equal(reads, []string{remotev1connect.RemoteServiceGetProcedure,
		remotev1connect.RemoteServiceWatchProcedure}) {
		t.Errorf("Reads() = %v, want Get and Watch alone", reads)
	}
	path, _ := remote.Path(c.cfg.Dir(), "default")
	if err := os.WriteFile(path, []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	broken, err := c.client().Get(t.Context(), &remotev1.GetRequest{})
	if err != nil || broken.GetAddress() != "" || !strings.Contains(broken.GetProblem(), "/server disconnect") {
		t.Fatalf("Get() of an unreadable file = %+v, %v, want the problem", broken, err)
	}
}

// TestSavingTheServerIsHeldToTheUserAndClearingItIsNot verifies that Set saves only for a caller allowed to lower a protection, that a
// guarded sender is refused, that clearing needs no more than the profile, and that a server without a password is refused.
func TestSavingTheServerIsHeldToTheUserAndClearingItIsNot(t *testing.T) {
	c := compose(t)
	s := &service{verbs: c.verbs}
	ticketed(t, func(ctx context.Context) {
		_, err := s.Set(ctx, &remotev1.SetRequest{Profile: "default", Address: saved})
		if err == nil || !strings.Contains(err.Error(), "does not allow") {
			t.Errorf("Set() through a ticket without CanLower = %v, want it refused", err)
		}
	})
	if got, _ := c.remote.Saved("default"); got != "" {
		t.Fatalf("a refused Set() saved %q", got)
	}
	guarded := tools.WithGuard(context.Background(), "Only the owner of this chat may change that.")
	if _, err := s.Set(guarded, &remotev1.SetRequest{Profile: "default", Address: saved}); err == nil ||
		!strings.Contains(err.Error(), "Only the owner") {
		t.Errorf("Set() from a guarded sender = %v, want it refused", err)
	}
	if _, err := c.client().Set(t.Context(), &remotev1.SetRequest{Address: "192.168.1.20"}); connect.CodeOf(err) != connect.CodeInvalidArgument ||
		!strings.Contains(err.Error(), "password") {
		t.Errorf("Set() without a password = %v, want it refused for the password", err)
	}
	set, err := c.client().Set(t.Context(), &remotev1.SetRequest{Address: "192.168.1.20", Password: "saved-password"})
	if err != nil {
		t.Fatal(err)
	}
	if set.GetAddress() != "http://192.168.1.20:7433" || !strings.Contains(set.GetNote(), "http://192.168.1.20:7433") {
		t.Fatalf("Set() = %+v", set)
	}
	if got, _ := c.remote.Saved("default"); got != saved {
		t.Fatalf("saved %q, want %q", got, saved)
	}
	// A changed port keeps the saved password of the same host, and no password reaches another host.
	if _, err := c.client().Set(t.Context(), &remotev1.SetRequest{Address: "192.168.1.20:8000"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := c.remote.Saved("default"); got != "http://icebath:saved-password@192.168.1.20:8000" {
		t.Fatalf("saved %q after a changed port, want the password kept", got)
	}
	if _, err := c.client().Set(t.Context(), &remotev1.SetRequest{Address: "192.168.1.30:7433"}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("Set() of another host without a password = %v, want it refused", err)
	}
	ticketed(t, func(ctx context.Context) {
		cleared, err := s.Set(ctx, &remotev1.SetRequest{Profile: "default", Clear: true})
		if err != nil || cleared.GetAddress() != "" || !strings.Contains(cleared.GetNote(), "connect to this server") {
			t.Errorf("Set(clear) through a ticket without CanLower = %+v, %v, want it cleared", cleared, err)
		}
	})
	if got, _ := c.remote.Saved("default"); got != "" {
		t.Fatalf("saved %q after clearing", got)
	}
}

// TestWatchSendsEveryChangeOfTheSavedServer verifies that Watch sends what Get answers at once and again after each change.
func TestWatchSendsEveryChangeOfTheSavedServer(t *testing.T) {
	c := compose(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	stream, err := c.client().Watch(ctx, &remotev1.GetRequest{})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	first, err := stream.Receive()
	if err != nil || first.GetAddress() != "" || first.GetProfile() != "default" {
		t.Fatalf("first Watch() answer = %+v, %v, want no saved server", first, err)
	}
	if _, err := c.client().Set(ctx, &remotev1.SetRequest{Address: saved}); err != nil {
		t.Fatal(err)
	}
	next, err := stream.Receive()
	if err != nil || next.GetAddress() != saved {
		t.Fatalf("Watch() after Set = %+v, %v, want %s", next, err, saved)
	}
	if _, err := c.client().Set(ctx, &remotev1.SetRequest{Clear: true}); err != nil {
		t.Fatal(err)
	}
	last, err := stream.Receive()
	if err != nil || last.GetAddress() != "" || last.GetShown() != "" {
		t.Fatalf("Watch() after clearing = %+v, %v, want no saved server", last, err)
	}
}

// TestCheckSaysWhetherTheServerAnswersAndAcceptsItsPassword verifies Check of the saved server, of an address given, of a refused
// password and of a profile with no saved server.
func TestCheckSaysWhetherTheServerAnswersAndAcceptsItsPassword(t *testing.T) {
	c := compose(t)
	web := answering(t, "right-password")
	if _, err := c.client().Check(t.Context(), &remotev1.CheckRequest{}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("Check() with no saved server = %v, want FailedPrecondition", err)
	}
	answered, err := c.client().Check(t.Context(), &remotev1.CheckRequest{Address: web.URL, Password: "right-password"})
	if err != nil || !answered.GetAnswers() || answered.GetProblem() != "" || answered.GetAddress() != web.URL {
		t.Fatalf("Check() of an answering server = %+v, %v", answered, err)
	}
	link, err := remote.Normalize(web.URL, "wrong-password")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.remote.Save("default", link); err != nil {
		t.Fatal(err)
	}
	refused, err := c.client().Check(t.Context(), &remotev1.CheckRequest{})
	if err != nil || refused.GetAnswers() || !refused.GetRejected() || !strings.Contains(refused.GetProblem(), "rejected the password") ||
		strings.Contains(refused.GetProblem(), "wrong-password") {
		t.Fatalf("Check() of the saved server with a wrong password = %+v, %v", refused, err)
	}
	fixed, err := c.client().Check(t.Context(), &remotev1.CheckRequest{Password: "right-password"})
	if err != nil || !fixed.GetAnswers() {
		t.Fatalf("Check() of the saved server with the password given = %+v, %v", fixed, err)
	}
	if _, err := c.client().Check(t.Context(), &remotev1.CheckRequest{Address: "ftp://box"}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("Check() of an address no client connects to = %v, want InvalidArgument", err)
	}
}
