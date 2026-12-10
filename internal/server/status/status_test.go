package status

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/server"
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

// listening starts a test HTTP server on loopback and returns its host:port address.
func listening(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}
