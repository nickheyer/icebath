package doctor

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/remote"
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

// TestTheDoctorSaysWhetherTheSavedServerAnswers verifies the findings when no server is saved, when the saved server answers, refuses
// the password or does not answer, and when it cannot be read, a case the repair clears.
func TestTheDoctorSaysWhetherTheSavedServerAnswers(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	rm := remote.New(cfg)
	c := checks{remote: rm}
	listed := c.Checks(cfg)
	if len(listed) != 1 || listed[0].Name != "remote.server" || listed[0].Reach != doctor.Online || listed[0].Limit <= remote.ReachWait {
		t.Fatalf("Checks() = %+v, want one online check given more than remote.ReachWait", listed)
	}
	run := func() []doctor.Finding {
		t.Helper()
		found, err := c.server(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	if found := run(); len(found) != 0 {
		t.Fatalf("findings with no saved server = %+v, want none", found)
	}

	services := connect.NewServer()
	serverv1connect.RegisterServerServiceHandler(services, pinging{})
	mux := http.NewServeMux()
	connecthttp.Mount(mux, services)
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, given, ok := r.BasicAuth(); !ok || given != "right" {
			http.Error(w, "Invalid password.", http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(web.Close)
	save := func(password string) {
		t.Helper()
		link, err := remote.Normalize(web.URL, password)
		if err != nil {
			t.Fatal(err)
		}
		if err := rm.Save("default", link); err != nil {
			t.Fatal(err)
		}
	}
	save("right")
	if found := run(); len(found) != 1 || found[0].Status != doctor.Good || found[0].Detail != web.URL {
		t.Fatalf("findings for an answering server = %+v", found)
	}
	save("wrong")
	if found := run(); len(found) != 1 || found[0].Status != doctor.Fail || found[0].Key != "rejected" || found[0].Fix == "" {
		t.Fatalf("findings for a refused password = %+v", found)
	}
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gone := "http://icebath:right@" + closed.Addr().String()
	closed.Close()
	if err := rm.Save("default", gone); err != nil {
		t.Fatal(err)
	}
	if found := run(); len(found) != 1 || found[0].Status != doctor.Fail || found[0].Key != "unreached" {
		t.Fatalf("findings for a server that does not answer = %+v", found)
	}

	path, _ := remote.Path(cfg.Dir(), "default")
	if err := os.WriteFile(path, []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	found := run()
	if len(found) != 1 || found[0].Key != "unreadable" || found[0].Repair == nil {
		t.Fatalf("findings for an unreadable saved server = %+v", found)
	}
	if _, err := found[0].Repair(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, err := rm.Saved("default"); err != nil || got != "" {
		t.Fatalf("saved server after the repair = %q, %v, want it cleared", got, err)
	}
}
