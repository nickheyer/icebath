package remote

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/lotekrelay/icebath/v2/internal/config"
	serverv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
)

// pinging answers ServerService.Ping as an icebath server does.
type pinging struct {
	serverv1connect.UnimplementedServerServiceHandler
}

func (pinging) Ping(context.Context, *serverv1.PingRequest) (*serverv1.PingResponse, error) {
	return &serverv1.PingResponse{Pong: true}, nil
}

// answering starts a server that answers Ping to a request with password as Basic auth and refuses any other with 401, as an icebath
// server refuses a wrong password, and counts the requests it gets.
func answering(t *testing.T, password string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	services := connect.NewServer()
	serverv1connect.RegisterServerServiceHandler(services, pinging{})
	mux := http.NewServeMux()
	connecthttp.Mount(mux, services)
	asked := &atomic.Int32{}
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		if _, given, ok := r.BasicAuth(); !ok || given != password {
			w.Header().Set("WWW-Authenticate", `Basic realm="icebath"`)
			http.Error(w, "Invalid password.", http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(web.Close)
	return web, asked
}

// linkTo returns the connection link of the test server web with password.
func linkTo(t *testing.T, web *httptest.Server, password string) string {
	t.Helper()
	linked, err := Normalize(web.URL, password)
	if err != nil {
		t.Fatal(err)
	}
	return linked
}

// folder returns a settings folder with the profile default in it.
func folder(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, profiles, "default"), 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func noEnv(string) string { return "" }

// TestTheSavedServerIsWrittenReadAndRemovedAsOneFileOfTheProfile verifies the round trip of a saved server through its file: the JSON a
// client in any language reads, written for its owner alone, read back with its password, cleared by an empty address and removed with
// the profile.
func TestTheSavedServerIsWrittenReadAndRemovedAsOneFileOfTheProfile(t *testing.T) {
	dir := folder(t)
	if got, err := Read(dir, "default"); err != nil || got != "" {
		t.Fatalf("Read() with nothing saved = %q, %v, want empty", got, err)
	}
	const link = "http://icebath:secret-pass@192.168.1.20:7433"
	if err := Write(dir, "default", link); err != nil {
		t.Fatal(err)
	}
	if got, err := Read(dir, "default"); err != nil || got != link {
		t.Fatalf("Read() = %q, %v, want %q", got, err, link)
	}
	path := filepath.Join(dir, "profiles", "default", File)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var held map[string]string
	if err := json.Unmarshal(data, &held); err != nil || held["address"] != link || len(held) != 1 {
		t.Fatalf("%s holds %s, want {\"address\": %q}", File, data, link)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %v, want 0600", File, info.Mode().Perm())
		}
	}
	if err := Write(dir, "default", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an empty address left %s: %v", File, err)
	}
	if err := Write(dir, "default", link); err != nil {
		t.Fatal(err)
	}
	if err := Delete(dir, "default"); err != nil {
		t.Fatal(err)
	}
	if got, err := Read(dir, "default"); err != nil || got != "" {
		t.Fatalf("Read() after Delete = %q, %v, want empty", got, err)
	}
	if err := Delete(dir, "default"); err != nil {
		t.Fatalf("Delete() with nothing saved = %v, want nil", err)
	}
}

// TestASavedServerIsRefusedUnlessAClientCanConnectToIt verifies the validation of a saved server and of the profile it is saved for.
func TestASavedServerIsRefusedUnlessAClientCanConnectToIt(t *testing.T) {
	dir := folder(t)
	for _, address := range []string{"ftp://box:7433", "http://", "box:7433", "http://box:7433/?key=x", "http://box:7433/#part",
		"%zz"} {
		if err := Write(dir, "default", address); err == nil {
			t.Errorf("Write(%q) saved it, want it refused", address)
		}
	}
	if err := Write(dir, "missing", "http://box:7433"); err == nil || !strings.Contains(err.Error(), "Profile missing does not exist") {
		t.Errorf("Write() for a profile that does not exist = %v, want it refused", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "profiles", "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Write() for a missing profile made its folder: %v", err)
	}
	for _, name := range []string{"../escape", "Upper", ""} {
		if err := Write(dir, name, "http://box:7433"); err == nil {
			t.Errorf("Write() for profile %q saved it, want it refused", name)
		}
		if _, err := Read(dir, name); err == nil {
			t.Errorf("Read() for profile %q = nil error, want it refused", name)
		}
	}
	path := filepath.Join(dir, "profiles", "default", File)
	for _, data := range []string{"not json", `{"address": "ftp://box"}`} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Read(dir, "default")
		if unreadable, ok := errors.AsType[*Unreadable](err); !ok || unreadable.Profile != "default" ||
			!strings.Contains(err.Error(), "/server disconnect") {
			t.Errorf("Read() of %q = %v, want *Unreadable saying what to do", data, err)
		}
	}
}

// TestATypedAddressBecomesTheLinkAClientConnectsWith verifies how an address and a password given for a server become a saved server.
func TestATypedAddressBecomesTheLinkAClientConnectsWith(t *testing.T) {
	for _, tc := range []struct{ address, password, want string }{
		{"192.168.1.20", "pw", "http://icebath:pw@192.168.1.20:7433"},
		{" box.lan:8000 ", "pw", "http://icebath:pw@box.lan:8000"},
		{"box.lan", "", "http://box.lan:7433"},
		{"[fd00::1]", "pw", "http://icebath:pw@[fd00::1]:7433"},
		{"https://icebath.example.com/", "pw", "https://icebath:pw@icebath.example.com"},
		{"http://box.lan", "pw", "http://icebath:pw@box.lan"},
		{"http://someone:kept@box.lan:7433", "", "http://icebath:kept@box.lan:7433"},
		{"http://someone:kept@box.lan:7433", "given", "http://icebath:given@box.lan:7433"},
		{"HTTP://Box.lan:7433/base/", "", "http://Box.lan:7433/base"},
	} {
		got, err := Normalize(tc.address, tc.password)
		switch {
		case tc.want == "" && err == nil:
			t.Errorf("Normalize(%q, %q) = %q, want it refused", tc.address, tc.password, got)
		case tc.want != "" && (err != nil || got != tc.want):
			t.Errorf("Normalize(%q, %q) = %q, %v, want %q", tc.address, tc.password, got, err, tc.want)
		}
	}
	for _, address := range []string{"", "   ", "ftp://box", "http://box:7433?x=1"} {
		if got, err := Normalize(address, "pw"); err == nil {
			t.Errorf("Normalize(%q) = %q, want it refused", address, got)
		}
	}
	const saved = "http://icebath:old@box.lan:7433"
	if got := Keep("https://box.lan:8443", saved); got != "https://icebath:old@box.lan:8443" {
		t.Errorf("Keep() on the saved host = %q, want the saved password kept", got)
	}
	if got := Keep("http://other.lan:7433", saved); got != "http://other.lan:7433" {
		t.Errorf("Keep() on another host = %q, want no password handed to it", got)
	}
	if got := Keep("http://icebath:new@box.lan:7433", saved); got != "http://icebath:new@box.lan:7433" {
		t.Errorf("Keep() with a password given = %q, want the one given", got)
	}
	if got := Address("http://icebath:secret@box.lan:7433/base"); got != "http://box.lan:7433/base" {
		t.Errorf("Address() = %q, want the address without credentials", got)
	}
	if got := Address("%zz"); got != "that address" {
		t.Errorf("Address() of a broken URL = %q", got)
	}
	if password, ok := Password("http://icebath:secret@box.lan"); !ok || password != "secret" {
		t.Errorf("Password() = %q, %v", password, ok)
	}
	if _, ok := Password("http://box.lan"); ok {
		t.Error("Password() of an address without one reported one")
	}
}

// TestReachTellsARefusedPasswordFromAServerThatDoesNotAnswer verifies that a reach sends the password as Basic auth, that a refused
// password and a server that does not answer give different reasons naming the server without its password, and that a redirect is never
// followed, so the password reaches no other address.
func TestReachTellsARefusedPasswordFromAServerThatDoesNotAnswer(t *testing.T) {
	web, _ := answering(t, "right-password")
	if err := Reach(t.Context(), linkTo(t, web, "right-password"), noEnv, 5*time.Second); err != nil {
		t.Fatalf("Reach() with the right password = %v, want nil", err)
	}
	err := Reach(t.Context(), linkTo(t, web, "wrong-password"), noEnv, 5*time.Second)
	unreached, ok := errors.AsType[*Unreached](err)
	if !ok || !unreached.Rejected || err.Error() != "The server at "+web.URL+" rejected the password." ||
		!strings.Contains(unreached.Fix(), "/server link") {
		t.Fatalf("Reach() with a wrong password = %v, want a refused password naming %s", err, web.URL)
	}

	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gone := "http://icebath:right-password@" + closed.Addr().String()
	closed.Close()
	err = Reach(t.Context(), gone, noEnv, 5*time.Second)
	if unreached, ok := errors.AsType[*Unreached](err); !ok || unreached.Rejected ||
		err.Error() != "icebath cannot reach the server at http://"+closed.Addr().String()+"." || strings.Contains(err.Error(), "right-password") {
		t.Fatalf("Reach() of a closed port = %v, want an unreached server named without its password", err)
	}

	target, asked := answering(t, "right-password")
	redirect := httptest.NewServer(http.RedirectHandler(target.URL+"/icebath.server.v1.ServerService/Ping", http.StatusTemporaryRedirect))
	t.Cleanup(redirect.Close)
	err = Reach(t.Context(), linkTo(t, redirect, "right-password"), noEnv, 5*time.Second)
	if unreached, ok := errors.AsType[*Unreached](err); !ok || unreached.Rejected {
		t.Fatalf("Reach() of a redirect = %v, want an unreached server", err)
	}
	if got := asked.Load(); got != 0 {
		t.Fatalf("the redirect target got %d requests, want none", got)
	}
	if err := Reach(t.Context(), "ftp://box", noEnv, time.Second); err == nil {
		t.Fatal("Reach() of an address no client connects to = nil")
	}
}

// TestTheHostReachesWithinItsWait verifies that a reach gives up on a silent server once its wait runs out, that the host gives a reach
// ReachWait, and that Answers bounds a quick look by AnswerWait.
func TestTheHostReachesWithinItsWait(t *testing.T) {
	dir := folder(t)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	if ReachWait != 15*time.Second {
		t.Errorf("ReachWait = %v, want the 15 seconds a client gives a saved server by default", ReachWait)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	// A server that never answers holds a reach until its wait runs out.
	held := make(chan struct{})
	silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-held:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(silent.Close)
	t.Cleanup(func() { close(held) })
	host := New(cfg)
	started := time.Now()
	err := Reach(t.Context(), linkTo(t, silent, "pw"), cfg.Getenv, 2*time.Second)
	if took := time.Since(started); err == nil || took < time.Second || took > 30*time.Second {
		t.Fatalf("Reach() of a silent server = %v after %v, want it to give up after its 2 second wait", err, took)
	}
	started = time.Now()
	err = Answers(t.Context(), linkTo(t, silent, "pw"), cfg.Getenv)
	if took := time.Since(started); err == nil || took < AnswerWait-time.Second || took > 30*time.Second {
		t.Fatalf("Answers() of a silent server = %v after %v, want it to give up after %v", err, took, AnswerWait)
	}
	web, _ := answering(t, "pw")
	if err := host.Reach(t.Context(), cfg, linkTo(t, web, "pw")); err != nil {
		t.Fatalf("Reach() of an answering server = %v", err)
	}
	if err := Answers(t.Context(), linkTo(t, web, "pw"), cfg.Getenv); err != nil {
		t.Fatalf("Answers() of an answering server = %v", err)
	}
}

// TestExplainSaysWhyACallToTheSavedServerFailed verifies that a dial error and an HTTP 401 become the reasons a reach gives, and that
// every other error is left as it is.
func TestExplainSaysWhyACallToTheSavedServerFailed(t *testing.T) {
	const saved = "http://icebath:secret@box.lan:7433"
	dialed := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	if err := Explain(connect.NewError(connect.CodeUnavailable, "dial failed").WithCause(dialed), saved); err == nil ||
		err.Error() != "icebath cannot reach the server at http://box.lan:7433." {
		t.Errorf("Explain(dial error) = %v", err)
	}
	for _, message := range []string{"HTTP status 401 Unauthorized", "401 Unauthorized"} {
		refused := connect.NewError(connect.CodeUnauthenticated, message)
		if err := Explain(refused, saved); err == nil || err.Error() != "The server at http://box.lan:7433 rejected the password." {
			t.Errorf("Explain(%q) = %v", message, err)
		}
	}
	for _, other := range []error{connect.NewError(connect.CodeNotFound, "Session s1 does not exist."),
		connect.NewError(connect.CodeUnauthenticated, "Sign in to the provider again.")} {
		if err := Explain(other, saved); err != other {
			t.Errorf("Explain(%v) = %v, want it unchanged", other, err)
		}
	}
	// A refusal a real call gets from an icebath server, which answers a wrong password with HTTP 401 and a plain text body.
	web, _ := answering(t, "right-password")
	conn := connect.NewClient(connecthttp.NewTransport(web.Client(), web.URL))
	_, err := serverv1connect.NewServerServiceClient(conn).Ping(t.Context(), &serverv1.PingRequest{})
	if explained := Explain(err, linkTo(t, web, "wrong")); explained == nil ||
		explained.Error() != "The server at "+web.URL+" rejected the password." {
		t.Errorf("Explain() of a real refusal %v = %v", err, explained)
	}
	if err := Explain(dialed, ""); err != dialed {
		t.Errorf("Explain() with no saved server = %v, want the error unchanged", err)
	}
	if Explain(nil, saved) != nil {
		t.Error("Explain(nil) is not nil")
	}
}

// TestFollowersSeeEveryChangeOfTheSavedServer verifies that a follower of the file sees a change any program makes, and that a follower
// of the host sees the changes made through it, each once.
func TestFollowersSeeEveryChangeOfTheSavedServer(t *testing.T) {
	dir := folder(t)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	host := New(cfg)
	ctx, cancel := context.WithCancel(t.Context())
	var following sync.WaitGroup
	t.Cleanup(func() {
		cancel()
		following.Wait()
	})
	byFile, byHost := make(chan string, 16), make(chan string, 16)
	following.Go(func() {
		Follow(ctx, dir, "default", func(address string, err error) {
			if err != nil {
				t.Errorf("Follow() told %v", err)
			}
			byFile <- address
		})
	})
	following.Go(func() {
		host.Follow(ctx, "default", func(address string, err error) {
			if err != nil {
				t.Errorf("host Follow() told %v", err)
			}
			byHost <- address
		})
	})
	next := func(told chan string, want, who string) {
		t.Helper()
		select {
		case got := <-told:
			if got != want {
				t.Fatalf("%s told %q, want %q", who, got, want)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("%s told nothing, want %q", who, want)
		}
	}
	next(byFile, "", "the file follower")
	next(byHost, "", "the host follower")
	const link = "http://icebath:pw@box.lan:7433"
	if err := host.Save("default", link); err != nil {
		t.Fatal(err)
	}
	next(byHost, link, "the host follower")
	next(byFile, link, "the file follower")
	if err := Write(dir, "default", ""); err != nil {
		t.Fatal(err)
	}
	next(byFile, "", "the file follower")
	next(byHost, "", "the host follower")
	if err := host.Save("missing", link); err == nil {
		t.Fatal("Save() for a profile that does not exist = nil")
	}
	select {
	case got := <-byHost:
		t.Fatalf("the host follower told %q with nothing changed", got)
	case got := <-byFile:
		t.Fatalf("the file follower told %q with nothing changed", got)
	case <-time.After(3 * time.Second):
	}
}
