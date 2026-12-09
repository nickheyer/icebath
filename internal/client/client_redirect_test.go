package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	profilev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
)

// TestRemoteRefusesRedirects checks both connection kinds that Remote makes against two loopback servers on two ports. The server at the
// address answers every call with a redirect to the other server. The call fails, the server at the address gets the user and password
// when the address has them, and the other server never gets a request
func TestRemoteRefusesRedirects(t *testing.T) {
	type took struct {
		server string
		user   string
		pass   string
		signed bool
	}
	var mu sync.Mutex
	var heard []took
	listen := func(server string, next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			user, pass, signed := r.BasicAuth()
			mu.Lock()
			heard = append(heard, took{server: server, user: user, pass: pass, signed: signed})
			mu.Unlock()
			next.ServeHTTP(w, r)
		})
	}
	away := httptest.NewServer(listen("away", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })))
	t.Cleanup(away.Close)
	home := httptest.NewServer(listen("home", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, away.URL+r.URL.Path, http.StatusFound)
	})))
	t.Cleanup(home.Close)
	none := func(string) string { return "" }
	for _, c := range []struct {
		address    string
		user, pass string
	}{
		{"http://user-a:pass-a@" + strings.TrimPrefix(home.URL, "http://"), "user-a", "pass-a"},
		{home.URL, "", ""},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, err := profilev1connect.NewProfileServiceClient(Remote(c.address, NewWindow(""), none)).List(ctx, &profilev1.ListRequest{})
		cancel()
		if err == nil {
			t.Errorf("%s: the call through a redirect succeeded", c.address)
		}
		mu.Lock()
		taken := heard
		heard = nil
		mu.Unlock()
		if len(taken) != 1 || taken[0].server != "home" {
			t.Fatalf("%s: the servers took %+v", c.address, taken)
		}
		if got := taken[0]; got.signed != (c.user != "") || got.user != c.user || got.pass != c.pass {
			t.Errorf("%s: the server at the address got %+v", c.address, got)
		}
	}
}
