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

// TestARedirectIsNoIcebath checks that the probe takes a redirect at the server address as the answer of another program, for every
// redirect status and also when the redirect carries the folder header, and that the icebath server the redirect points to gets no request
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
		t.Fatalf("the server the redirects point to answered %d after %d requests", got, asked.Load())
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
				t.Errorf("a %d redirect with the folder header %t reads as %d", code, named, got)
			}
			if n := asked.Load(); n != 0 {
				t.Fatalf("a %d redirect with the folder header %t reached the server it points to %d times", code, named, n)
			}
		}
	}
}

// TestAnswersTellWhoServes checks each answer of the probe: an icebath server of this settings folder, well or not, on the address
// as written and on the any-address forms that the probe asks on loopback; a server of another folder; a program without the folder
// header; and an address where nothing listens or that names no port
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
		{"this folder", well, ours},
		{"no host", ":" + port, ours},
		{"any IPv4 address", "0.0.0.0:" + port, ours},
		{"any IPv6 address", "[::]:" + port, ours},
		{"this folder, not well", serving(server.Folder(cfg.Dir()), http.StatusServiceUnavailable), ours},
		{"another folder", serving(server.Folder(t.TempDir()), http.StatusOK), theirs},
		{"another program", serving("", http.StatusOK), stranger},
		{"nothing listens", quiet, nobody},
		{"no port", "127.0.0.1", nobody},
	}
	for _, c := range cases {
		if got := answers(context.Background(), cfg, c.address); got != c.want {
			t.Errorf("%s: %s answered %d, want %d", c.name, c.address, got, c.want)
		}
	}
}

// listening serves the handler on loopback until the test ends and returns its address as host and port
func listening(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}
