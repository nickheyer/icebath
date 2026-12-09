package server

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	webhooksv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/webhooks/v1"
	"github.com/nickheyer/icebath/v2/pkg/hooksig"
)

// TestTheTestNeverFollowsARedirect checks testClient through Test. The listener gets the signed test event with the webhook secret in
// X-Gitlab-Token. After a redirect from the listener to another port, to another host on the same port or to another path on the
// listener, no server gets a second request, and Test answers with the redirect status and target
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
	// This icebath has the listener, and the listener report gives the test server address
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
			t.Fatalf("%d to %s: the listener took %d requests", code, location, len(taken))
		}
		if taken[0].method != http.MethodPost || taken[0].body != event || taken[0].header.Get("X-Gitlab-Token") != "secret-a" {
			t.Errorf("%d to %s: the listener got %s %q with %v", code, location, taken[0].method, taken[0].body, taken[0].header)
		}
		if gone := away.take(); len(gone) > 0 {
			t.Errorf("%d to %s: the redirect target took %+v", code, location, gone)
		}
		if answered.GetNote() != note {
			t.Errorf("%d to %s: the note is %q", code, location, answered.GetNote())
		}
		return answered
	}
	// Without a redirect the listener answer comes back in words
	accepted := said(map[string]any{"status": statusAccepted})
	if answered := test(0, ""); answered.GetStatus() != http.StatusAccepted || answered.GetAnswer() != accepted {
		t.Fatalf("the test answered %d %q", answered.GetStatus(), answered.GetAnswer())
	}
	mapped := "http://" + net.JoinHostPort("::ffff:127.0.0.1", port) + "/elsewhere"
	for _, code := range redirects {
		// Each Location the listener sends, and the full target that the answer shows for it
		for location, shown := range map[string]string{other.URL + "/elsewhere": other.URL + "/elsewhere", mapped: mapped,
			"/elsewhere": listener.URL + "/elsewhere"} {
			answered := test(code, location)
			want := "It answered with a redirect to " + shown + ", which the test never follows."
			if answered.GetStatus() != int32(code) || answered.GetAnswer() != want {
				t.Errorf("%d to %s: the test answered %d %q, want %q", code, location, answered.GetStatus(), answered.GetAnswer(), want)
			}
		}
	}
}
