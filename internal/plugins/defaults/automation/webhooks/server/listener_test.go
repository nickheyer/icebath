package server

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	webhooksconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/config"
	"github.com/nickheyer/icebath/v2/pkg/hooksig"
)

// profiled returns settings in a temporary folder with the webhooks settings registered and the profile default in use
func profiled(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	webhooksconfig.Register(cfg)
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
	return cfg
}

// heard is one request that a loopback test server took: the method, the path, the headers and the body
type heard struct {
	method, path string
	header       http.Header
	body         string
}

// ear records the requests that a loopback test server takes
type ear struct {
	mu    sync.Mutex
	heard []heard
}

// keep records the request with its full body
func (e *ear) keep(request *http.Request) {
	body, _ := io.ReadAll(request.Body)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.heard = append(e.heard, heard{method: request.Method, path: request.URL.Path, header: request.Header.Clone(), body: string(body)})
}

// take returns the recorded requests and forgets them
func (e *ear) take() []heard {
	e.mu.Lock()
	defer e.mu.Unlock()
	taken := e.heard
	e.heard = nil
	return taken
}

// elsewhere starts a redirect target on its own loopback port. The target records every request and accepts it the way an inbox does
func elsewhere(t *testing.T) (*httptest.Server, *ear) {
	t.Helper()
	got := &ear{}
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.keep(r)
		answer(w, http.StatusAccepted, map[string]any{"status": statusAccepted})
	}))
	t.Cleanup(target.Close)
	return target, got
}

// redirects lists every status that Go's client follows with a Location header
var redirects = []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect,
	http.StatusPermanentRedirect}

// TestTheListenerIsToldAsWritten checks that the listener takes the address from its variable, while every address that the user sees,
// for the listener and for each webhook, is the settings text with ${NAME} unexpanded
func TestTheListenerIsToldAsWritten(t *testing.T) {
	cfg := profiled(t)
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	at := taken.Addr().String()
	t.Setenv("ICEBATH_TEST_HOOKS", at)
	t.Setenv("ICEBATH_TEST_PUBLIC", "https://never-shown.example.com")
	if err := cfg.Set(webhooksconfig.Address, "${ICEBATH_TEST_HOOKS}"); err != nil {
		t.Fatal(err)
	}
	hooks := &Service{config: cfg, boxes: map[string]func(){}}
	if hooks.wanted() != at {
		t.Fatalf("the listener takes %s", hooks.wanted())
	}
	// Each webhook address starts with the listener address on this computer, the way the settings write it
	record := service{hooks: hooks}.record(context.Background(), cfg, &Hook{Name: "gh"})
	if record.GetUrl() != "http://${ICEBATH_TEST_HOOKS}/p/default/webhooks/gh" {
		t.Fatalf("the webhook's address is %s", record.GetUrl())
	}
	// The problem with an address that the listener can't take shows the address the way the settings write it, in the log and in the
	// listener report for every icebath
	hooks.listen()
	listening, _, address, written, problem := hooks.standing()
	if listening || address != at || written != "${ICEBATH_TEST_HOOKS}" {
		t.Fatalf("the listener state is %v at %s, written %s", listening, address, written)
	}
	if !strings.Contains(problem, "${ICEBATH_TEST_HOOKS}") || strings.Contains(problem, at) || !strings.Contains(problem, "in use") {
		t.Fatalf("the listener says %q", problem)
	}
	// A public address starts each webhook address the way the settings write it, and never shows the value of the variable
	if err := cfg.Set(webhooksconfig.Public, "${ICEBATH_TEST_PUBLIC}/"); err != nil {
		t.Fatal(err)
	}
	if base := hooks.base(); base != "${ICEBATH_TEST_PUBLIC}" {
		t.Fatalf("the webhooks start with %s", base)
	}
	record = service{hooks: hooks}.record(context.Background(), cfg, &Hook{Name: "gh"})
	if record.GetUrl() != "${ICEBATH_TEST_PUBLIC}/p/default/webhooks/gh" || strings.Contains(record.GetUrl(), "never-shown") {
		t.Fatalf("the webhook's address is %s", record.GetUrl())
	}
}

// TestForwardNeverFollowsARedirect checks inboxClient through forward. The inbox gets the sender's signature and credential headers and
// the event body. After a redirect from the inbox to another port, to another host on the same port or back to the inbox, no server gets
// a second request, and forward answers 502, so the sender and Carry count the event as failed
func TestForwardNeverFollowsARedirect(t *testing.T) {
	other, away := elsewhere(t)
	box := &ear{}
	inbox := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		box.keep(r)
		status, err := strconv.Atoi(r.URL.Query().Get("status"))
		if err != nil {
			answer(w, http.StatusAccepted, map[string]any{"status": statusAccepted})
			return
		}
		w.Header().Set("Location", r.URL.Query().Get("to"))
		w.WriteHeader(status)
	}))
	t.Cleanup(inbox.Close)
	_, port, err := net.SplitHostPort(inbox.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	// A GitLab sender puts the webhook secret itself in X-Gitlab-Token, and other senders sign the body or send their own credentials
	header := http.Header{}
	header.Set("Content-Type", "application/json")
	header.Set("X-Gitlab-Token", "secret-a")
	header.Set(hooksig.IcebathHeader, "sha256=signature-a")
	header.Set("Authorization", "Bearer token-a")
	header.Set("Cookie", "sid=cookie-a")
	const event = `{"action": "opened"}`
	const refused = "The icebath that runs the profile answered with a redirect, which the listener never follows. Send it again."
	hooks := &Service{}
	at := inbox.URL + path("default", "gh")
	// Without a redirect the inbox answer comes back unchanged
	if code, reply := hooks.forward(context.Background(), at, header, []byte(event)); code != http.StatusAccepted ||
		reply["status"] != statusAccepted {
		t.Fatalf("forward answered %d %v", code, reply)
	}
	box.take()
	for _, status := range redirects {
		for _, to := range []string{other.URL + "/elsewhere", "http://" + net.JoinHostPort("::ffff:127.0.0.1", port) + "/elsewhere",
			"/elsewhere"} {
			query := url.Values{"status": {strconv.Itoa(status)}, "to": {to}}
			code, reply := hooks.forward(context.Background(), at+"?"+query.Encode(), header, []byte(event))
			reason, _ := reply["reason"].(string)
			if code != http.StatusBadGateway || reply["status"] != statusFailed || reason != refused {
				t.Errorf("%d to %s: forward answered %d %v", status, to, code, reply)
			}
			got := box.take()
			if len(got) != 1 {
				t.Fatalf("%d to %s: the inbox took %d requests", status, to, len(got))
			}
			for name := range header {
				if got[0].header.Get(name) != header.Get(name) {
					t.Errorf("%d to %s: the inbox got %s = %q, want %q", status, to, name, got[0].header.Get(name), header.Get(name))
				}
			}
			if got[0].method != http.MethodPost || got[0].body != event {
				t.Errorf("%d to %s: the inbox got %s %q", status, to, got[0].method, got[0].body)
			}
			if gone := away.take(); len(gone) > 0 {
				t.Errorf("%d to %s: the redirect target took %+v", status, to, gone)
			}
		}
	}
}
