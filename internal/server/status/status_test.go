package status

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	"github.com/lotekrelay/icebath/v2/internal/status"
)

// TestARedirectIsNoIcebath verifies that HTTP redirects at the server address are treated as another program even when FolderHeader is set.
func TestARedirectIsNoIcebath(t *testing.T) {
	cfg := config.New(t.TempDir())
	var asked atomic.Int32
	elsewhere := listening(t, func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		w.Header().Set(server.FolderHeader, server.Folder(cfg.Dir()))
		w.WriteHeader(http.StatusOK)
	})
	target := "http://" + elsewhere + server.LivePath
	if got := answers(context.Background(), cfg, elsewhere); got != ours || asked.Load() != 1 {
		t.Fatalf("answers() = %d after %d requests to target", got, asked.Load())
	}
	asked.Store(0)
	codes := []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect}
	for _, code := range codes {
		for _, named := range []bool{false, true} {
			front := listening(t, func(w http.ResponseWriter, r *http.Request) {
				if named {
					w.Header().Set(server.FolderHeader, server.Folder(cfg.Dir()))
				}
				http.Redirect(w, r, target, code)
			})
			if got := answers(context.Background(), cfg, front); got != stranger {
				t.Errorf("code %d redirect (header=%t) returned %d, want stranger", code, named, got)
			}
			if n := asked.Load(); n != 0 {
				t.Fatalf("code %d redirect (header=%t) forwarded %d requests to target", code, named, n)
			}
		}
	}
}

// TestAnswersTellWhoServes verifies probe classification across local, wildcard, foreign-config, non-icebath, and unreachable addresses.
func TestAnswersTellWhoServes(t *testing.T) {
	cfg := config.New(t.TempDir())
	serving := func(folder string, status int) string {
		return listening(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != server.LivePath {
				http.NotFound(w, r)
				return
			}
			if folder != "" {
				w.Header().Set(server.FolderHeader, folder)
			}
			w.WriteHeader(status)
		})
	}
	well := serving(server.Folder(cfg.Dir()), http.StatusOK)
	_, port, err := net.SplitHostPort(well)
	if err != nil {
		t.Fatal(err)
	}
	closed, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	quiet := closed.Addr().String()
	closed.Close()
	cases := []struct {
		name, address string
		want          answer
	}{
		{"this config dir", well, ours},
		{"empty host", ":" + port, ours},
		{"wildcard IPv4", "0.0.0.0:" + port, ours},
		{"wildcard IPv6", "[::]:" + port, ours},
		{"this config dir, unhealthy", serving(server.Folder(cfg.Dir()), http.StatusServiceUnavailable), ours},
		{"other config dir", serving(server.Folder(t.TempDir()), http.StatusOK), theirs},
		{"other program", serving("", http.StatusOK), stranger},
		{"closed port", quiet, nobody},
		{"missing port", "127.0.0.1", nobody},
	}
	for _, c := range cases {
		if got := answers(context.Background(), cfg, c.address); got != c.want {
			t.Errorf("%s (%s): answers() = %d, want %d", c.name, c.address, got, c.want)
		}
	}
}

// TestAnEmbeddedServerSaysWhereItServes verifies the Server row of a server a program runs in its own process: for the program's own
// clients while it publishes nothing, and as the host of the settings folder once it does, at the address it listens on.
func TestAnEmbeddedServerSaysWhereItServes(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	srv := server.New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	srv.Embed("")
	row := func() status.Row {
		t.Helper()
		sections := report{server: srv, config: cfg}.Sections(t.Context(), status.Ask{Config: cfg, Depth: status.Brief})
		if len(sections) != 1 || len(sections[0].Rows) == 0 {
			t.Fatalf("Sections() = %+v, want the Server section", sections)
		}
		return sections[0].Rows[0]
	}
	program := strconv.Itoa(os.Getpid())
	if own := row(); own.Value != "Running inside the program process "+program+" for its own clients" || own.Mark != status.Good {
		t.Fatalf("Server row of an unpublished embedded server = %q (%v)", own.Value, own.Mark)
	}
	hosted, err := srv.Host(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer hosted.Close()
	want := "Hosted by the program process " + program + " that embeds an icebath server at " + hosted.Address() + " for "
	if host := row(); !strings.HasPrefix(host.Value, want) || len(host.Notes) != 1 || !strings.Contains(host.Notes[0], "0 clients now") {
		t.Fatalf("Server row of a hosting embedded server = %q %q, want it to start with %q and count no client", host.Value, host.Notes,
			want)
	}
}

// TestThePasswordRowSaysWhereThePasswordComesFrom verifies the Password row: before any password exists, with the password
// ICEBATH_SERVER_TOKEN gives (named in the row, and marked when it is easy to guess), and for a publication by a program that runs the
// server in its own process, where the row shows the password its listener takes and, without a password, says that only clients on
// this computer reach the server, with tickets.
func TestThePasswordRowSaysWhereThePasswordComesFrom(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(serverconfig.TokenVariable, "")
	os.Unsetenv(serverconfig.TokenVariable)
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	srv := server.New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	// The server runs inside this test's process, so the report never looks for another server at the configured address.
	srv.Embed("")
	row := func() status.Row {
		t.Helper()
		for _, section := range (report{server: srv, config: cfg}).Sections(t.Context(), status.Ask{Config: cfg, Depth: status.Full}) {
			for _, each := range section.Rows {
				if each.Label == "Password" {
					return each
				}
			}
		}
		t.Fatal("the report has no Password row")
		return status.Row{}
	}
	if none := row(); none.Secret != "" || none.Value != "Generated on first server start" || none.Mark != status.Off {
		t.Errorf("Password row with no password = %+v", none)
	}
	const chosen = "chosen-password-0123456789"
	t.Setenv(serverconfig.TokenVariable, chosen)
	given := row()
	if given.Secret != chosen || given.Value != "in "+serverconfig.TokenVariable || given.Mark == status.Warn ||
		!strings.Contains(strings.Join(given.Notes, " "), serverconfig.TokenVariable) {
		t.Errorf("Password row with %s set = %+v, want its password named as the variable's", serverconfig.TokenVariable, given)
	}
	t.Setenv(serverconfig.TokenVariable, "weak")
	if weak := row(); weak.Secret != "weak" || weak.Mark != status.Warn {
		t.Errorf("Password row with a weak password = %+v, want it marked", weak)
	}
	os.Unsetenv(serverconfig.TokenVariable)
	bare, err := srv.Host(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(bare.Close)
	if tickets := row(); tickets.Secret != "" || tickets.Mark != status.Off || !strings.Contains(tickets.Value, "tickets") {
		t.Errorf("Password row for a publication without a password = %+v, want tickets only", tickets)
	}
	bare.Close()
	t.Setenv(serverconfig.TokenVariable, chosen)
	hosted, err := srv.Host(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer hosted.Close()
	if listened := row(); listened.Secret != chosen || listened.Value != "in "+serverconfig.TokenVariable {
		t.Errorf("Password row for a publication = %+v, want the password its listener takes", listened)
	}
}

// listening starts a test HTTP server on loopback and returns its host:port address.
func listening(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}
