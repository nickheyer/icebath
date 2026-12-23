package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect/v2"

	profilev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
)

// TestRemoteRefusesRedirects verifies that Remote rejects HTTP redirects (with and without basic auth) without forwarding requests.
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
		ctx, cancel := context.WithTimeout(t.Context(), awaited)
		_, err := profilev1connect.NewProfileServiceClient(Remote(c.address, NewIdentity(""), none)).List(ctx, &profilev1.ListRequest{})
		cancel()
		switch {
		case err == nil:
			t.Errorf("%s: call through redirect unexpectedly succeeded", c.address)
		case connect.CodeOf(err) == connect.CodeDeadlineExceeded:
			t.Errorf("%s: the call timed out instead of refusing the redirect", c.address)
		}
		mu.Lock()
		taken := heard
		heard = nil
		mu.Unlock()
		if len(taken) != 1 || taken[0].server != "home" {
			t.Fatalf("%s: recorded requests = %+v, want 1 request to home", c.address, taken)
		}
		if got := taken[0]; got.signed != (c.user != "") || got.user != c.user || got.pass != c.pass {
			t.Errorf("%s: home server got %+v (want signed=%v user=%q pass=%q)", c.address, got, c.user != "", c.user, c.pass)
		}
	}
}
