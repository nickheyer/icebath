package server

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/spotify/account"
	spotifyconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/spotify/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	spotifyv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/spotify/v1"
)

// spotified returns a Spotify service over a settings folder of its own whose Web API and accounts service are api, signed in with an
// access token that lasts past the test.
func spotified(t *testing.T, api *httptest.Server) (*service, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(spotifyconfig.APIBaseEnv, api.URL)
	t.Setenv(spotifyconfig.AccountsBaseEnv, api.URL)
	t.Setenv(spotifyconfig.ClientIDEnv, "client-a")
	cfg := config.New(dir)
	toolsconfig.Register(cfg, func() []config.Option { return nil }, nil, nil)
	spotifyconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	signin, err := json.Marshal(account.Signin{Type: "Bearer", Access: "token-a", Refresh: "refresh-a", Expires: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(account.Dir(cfg), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(account.Path(cfg), signin, 0o600); err != nil {
		t.Fatal(err)
	}
	accounts := account.New(cfg)
	t.Cleanup(func() {
		accounts.Stop(cfg.Profile())
		cfg.Close()
	})
	return &service{config: cfg, accounts: accounts, verbs: &Verbs{config: cfg, accounts: accounts}}, cfg
}

// TestControlWithARequestIDActsOnce verifies that Control sent again with the same request ID answers as the first one did without asking
// Spotify again, and that another request ID or none asks again.
func TestControlWithARequestIDActsOnce(t *testing.T) {
	var paused atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Path == "/me/player/pause" {
			paused.Add(1)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer api.Close()
	srv, _ := spotified(t, api)
	control := func(id string) *spotifyv1.ControlResponse {
		t.Helper()
		said, err := srv.Control(t.Context(), &spotifyv1.ControlRequest{Verb: "pause", RequestId: id})
		if err != nil {
			t.Fatal(err)
		}
		return said
	}
	first := control("control-a")
	if again := control("control-a"); !proto.Equal(again, first) || paused.Load() != 1 {
		t.Fatalf("Control sent again with its request ID = %v after %d pauses, want the first answer %v after one", again, paused.Load(),
			first)
	}
	for want, id := range []string{"control-b", ""} {
		control(id)
		if paused.Load() != int32(want+2) {
			t.Errorf("Control with request ID %q left %d pauses, want %d", id, paused.Load(), want+2)
		}
	}
}

// TestPasteWithARequestIDDeliversOnce verifies that Paste sent again with the same request ID answers as the first one did without
// handing the address to the sign-in again, and that another request ID or none hands it again and is refused, the sign-in being
// answered or over.
func TestPasteWithARequestIDDeliversOnce(t *testing.T) {
	// The accounts service refuses every code, so the sign-in ends once the pasted address is handed over.
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	defer api.Close()
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	redirect := "http://127.0.0.1:" + strconv.Itoa(free.Addr().(*net.TCPAddr).Port) + "/callback"
	free.Close()
	t.Setenv(spotifyconfig.RedirectEnv, redirect)
	srv, cfg := spotified(t, api)
	signing, err := srv.accounts.SignIn(cfg)
	if err != nil {
		t.Fatal(err)
	}
	link, err := url.Parse(signing.Link)
	if err != nil {
		t.Fatal(err)
	}
	pasted := redirect + "?code=code-a&state=" + url.QueryEscape(link.Query().Get("state"))
	paste := func(id string) error {
		_, err := srv.Paste(t.Context(), &spotifyv1.PasteRequest{Id: signing.ID, Pasted: pasted, RequestId: id})
		return err
	}
	for range 2 {
		if err := paste("paste-a"); err != nil {
			t.Fatalf("Paste with request ID paste-a = %v, want the first answer each time", err)
		}
	}
	for _, id := range []string{"paste-b", ""} {
		if err := paste(id); err == nil {
			t.Errorf("Paste with request ID %q was taken again, want it handed over again and refused", id)
		}
	}
}

// TestCommandWithARequestIDRunsOnce verifies that Command sent again with the same request ID answers as the first one did without
// running the command again, and that another request ID or none runs it again.
func TestCommandWithARequestIDRunsOnce(t *testing.T) {
	api := httptest.NewServer(http.NotFoundHandler())
	defer api.Close()
	srv, _ := spotified(t, api)
	command := func(id string) string {
		t.Helper()
		said, err := srv.Command(t.Context(), &spotifyv1.CommandRequest{Line: "signout", RequestId: id})
		if err != nil {
			t.Fatal(err)
		}
		return said.GetSaid()
	}
	first := command("command-a")
	if again := command("command-a"); again != first {
		t.Errorf("Command sent again with its request ID = %q, want the first answer %q", again, first)
	}
	for _, id := range []string{"command-b", ""} {
		if other := command(id); other == first {
			t.Errorf("Command with request ID %q = %q, the first answer, want the sign-out run again on a profile signed out", id, other)
		}
	}
}
