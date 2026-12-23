package server

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	webhooksv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/webhooks/v1"
	"github.com/lotekrelay/icebath/v2/pkg/hooksig"
)

// TestTheTestNeverFollowsARedirect verifies that Test preserves the X-Gitlab-Token secret, never follows redirects, and returns the
// redirect status and target.
func TestTheTestNeverFollowsARedirect(t *testing.T) {
	cfg := profiled(t)
	other, away := elsewhere(t)
	got := &ear{}
	var mu sync.Mutex
	var status int
	var to string
	listener := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.keep(r)
		mu.Lock()
		code, location := status, to
		mu.Unlock()
		if r.URL.Path != path("default", "gh") || code == 0 {
			answer(w, http.StatusAccepted, map[string]any{"status": statusAccepted})
			return
		}
		w.Header().Set("Location", location)
		w.WriteHeader(code)
	}))
	t.Cleanup(listener.Close)
	address := listener.Listener.Addr().String()
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate this process owning the listener and point listener status to the test server.
	hooks := &Service{config: cfg, boxes: map[string]func(){}, public: &http.Server{}}
	hooks.say(listenerStatus{Address: address, Written: address})
	err = storeOf(cfg.In("default")).Change(context.Background(), func(made map[string]*Hook) error {
		made["gh"] = &Hook{Secret: "secret-a", Scheme: hooksig.GitLab, Created: time.Now().UTC()}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	const event = `{"action": "opened"}`
	note := "Sent to the listener at http://" + address + path("default", "gh") + "."
	test := func(code int, location string) *webhooksv1.TestResponse {
		t.Helper()
		mu.Lock()
		status, to = code, location
		mu.Unlock()
		answered, err := service{hooks: hooks}.Test(context.Background(), &webhooksv1.TestRequest{Profile: "default", Name: "gh",
			Payload: event})
		if err != nil {
			t.Fatalf("%d to %s: %v", code, location, err)
		}
		taken := got.take()
		if len(taken) != 1 {
			t.Fatalf("%d to %s: listener received %d requests", code, location, len(taken))
		}
		if taken[0].method != http.MethodPost || taken[0].body != event || taken[0].header.Get("X-Gitlab-Token") != "secret-a" {
			t.Errorf("%d to %s: listener got %s %q with %v", code, location, taken[0].method, taken[0].body, taken[0].header)
		}
		if gone := away.take(); len(gone) > 0 {
			t.Errorf("%d to %s: redirect target received %+v", code, location, gone)
		}
		if answered.GetNote() != note {
			t.Errorf("%d to %s: note is %q", code, location, answered.GetNote())
		}
		return answered
	}
	// Without a redirect, the listener response is returned formatted.
	accepted := said(map[string]any{"status": statusAccepted})
	if answered := test(0, ""); answered.GetStatus() != http.StatusAccepted || answered.GetAnswer() != accepted {
		t.Fatalf("test returned %d %q", answered.GetStatus(), answered.GetAnswer())
	}
	mapped := "http://" + net.JoinHostPort("::ffff:127.0.0.1", port) + "/elsewhere"
	for _, code := range redirects {
		// Check each Location header value and its resolved display target.
		for location, shown := range map[string]string{other.URL + "/elsewhere": other.URL + "/elsewhere", mapped: mapped,
			"/elsewhere": listener.URL + "/elsewhere"} {
			answered := test(code, location)
			want := "Listener returned a redirect to " + shown + ", which tests do not follow."
			if answered.GetStatus() != int32(code) || answered.GetAnswer() != want {
				t.Errorf("%d to %s: test returned %d %q, want %q", code, location, answered.GetStatus(), answered.GetAnswer(), want)
			}
		}
	}
}
