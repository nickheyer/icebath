package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// slackFile is the base Slack file host used in redirect tests.
const slackFile = "https://files.slack.com"

// origins acts as a loopback server that redirects ?to= queries and records received headers and query params by path.
type origins struct {
	server  *httptest.Server
	mu      sync.Mutex
	heard   map[string]http.Header
	queried map[string]url.Values
}

func newOrigins(t *testing.T) *origins {
	o := &origins{heard: map[string]http.Header{}, queried: map[string]url.Values{}}
	o.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if to := r.URL.Query().Get("to"); to != "" {
			http.Redirect(w, r, to, http.StatusFound)
			return
		}
		o.mu.Lock()
		o.heard[r.URL.Path] = r.Header.Clone()
		o.queried[r.URL.Path] = r.URL.Query()
		o.mu.Unlock()
	}))
	t.Cleanup(o.server.Close)
	return o
}

// RoundTrip routes all requests over HTTP to the local test server regardless of scheme or host.
func (o *origins) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	out.URL.Scheme, out.URL.Host = "http", o.server.Listener.Addr().String()
	return o.server.Client().Transport.RoundTrip(out)
}

// seen returns recorded headers for path, or nil.
func (o *origins) seen(path string) http.Header {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.heard[path]
}

// query returns recorded query values for path, or nil.
func (o *origins) query(path string) url.Values {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.queried[path]
}

// hop builds a redirect URL carrying a test query parameter that propagates via Referer.
func hop(origin, target string) string {
	return origin + "/hop?key=query-a&to=" + url.QueryEscape(target)
}

// downloaded executes a test download request through the app's downloader client.
func downloaded(t *testing.T, o *origins, address string) {
	t.Helper()
	target, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	request, err := download(context.Background(), target, "xoxb-token-a")
	if err != nil {
		t.Fatal(err)
	}
	a, _, _ := offline(t)
	client := a.downloader("xoxb-token-a")
	client.Transport = o
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
}

func TestDownloadSendsTokenToSlackOnly(t *testing.T) {
	addresses := map[string]bool{slackFile + "/files-pri/T1-F1/a.txt": true, "https://FILES.slack.com:443/files-pri/T1-F1/a.txt": true,
		"http://files.slack.com/files-pri/T1-F1/a.txt": false, "https://files.slack.com:8443/files-pri/T1-F1/a.txt": false,
		"https://files.example.test/files-pri/T1-F1/a.txt": false}
	for address, carries := range addresses {
		target, err := url.Parse(address)
		if err != nil {
			t.Fatal(err)
		}
		request, err := download(context.Background(), target, "xoxb-token-a")
		if err != nil {
			t.Fatal(err)
		}
		if got := request.Header.Get("Authorization") != ""; got != carries {
			t.Errorf("request for %s includes Authorization = %v, want %v", address, got, carries)
		}
	}
}

func TestRedirectKeepsTokenOnSlack(t *testing.T) {
	o := newOrigins(t)
	downloaded(t, o, slackFile+"/first")
	downloaded(t, o, hop(slackFile, "https://FILES.slack.com:443/same"))
	downloaded(t, o, hop(slackFile, "https://files-origin.slack.com/grid"))
	for _, path := range []string{"/first", "/same", "/grid"} {
		if got := o.seen(path).Get("Authorization"); got != "Bearer xoxb-token-a" {
			t.Errorf("Authorization at %s = %q, want Bearer token", path, got)
		}
	}
	if got := o.seen("/same").Get("Referer"); !strings.Contains(got, "key=query-a") {
		t.Errorf("Referer on Slack = %q, want query param from prior URL", got)
	}
}

func TestRedirectDropsTokenOffSlack(t *testing.T) {
	targets := map[string]string{"scheme": "http://files.slack.com/scheme", "host": "https://cdn.example.test/host",
		"port": "https://files.slack.com:8443/port"}
	for change, target := range targets {
		t.Run(change, func(t *testing.T) {
			o := newOrigins(t)
			downloaded(t, o, hop(slackFile, target))
			got := o.seen("/" + change)
			if got == nil {
				t.Fatalf("redirect never reached %s", target)
			}
			for _, name := range []string{"Authorization", "Referer"} {
				if value := got.Get(name); value != "" {
					t.Errorf("%s = %q leaked to %s after %s change", name, value, target, change)
				}
			}
		})
	}
}

func TestRedirectNeverBringsTokenBack(t *testing.T) {
	o := newOrigins(t)
	downloaded(t, o, hop(slackFile, hop("https://cdn.example.test", slackFile+"/back")))
	got := o.seen("/back")
	if got == nil {
		t.Fatal("redirects never returned to Slack")
	}
	if value := got.Get("Authorization"); value != "" {
		t.Errorf("Authorization = %q leaked back to Slack after non-Slack hop", value)
	}
}

// TestRedirectKeepsFileSecretOnSlack verifies pub_secret stays on Slack hops and is stripped when leaving Slack.
func TestRedirectKeepsFileSecretOnSlack(t *testing.T) {
	o := newOrigins(t)
	public := func(target string) string {
		return slackFile + "/hop?pub_secret=secret-a&to=" + url.QueryEscape(target)
	}
	downloaded(t, o, public("https://files-origin.slack.com/grid?pub_secret=secret-a&q=words"))
	downloaded(t, o, public("https://cdn.example.test/left?pub_secret=secret-a&q=words"))
	if got := o.query("/grid"); got.Get("pub_secret") != "secret-a" || got.Get("q") != "words" {
		t.Errorf("query on Slack = %v, want pub_secret and q", got)
	}
	if got := o.query("/left"); got == nil || got.Has("pub_secret") || got.Get("q") != "words" {
		t.Errorf("query off Slack = %v, want only q", got)
	}
}

// TestRedirectStopsAfterThreeRedirects verifies downloads follow up to three redirects and fail on the fourth.
func TestRedirectStopsAfterThreeRedirects(t *testing.T) {
	for count, reached := range map[int]bool{3: true, 4: false} {
		o := newOrigins(t)
		address := slackFile + "/end"
		for range count {
			address = hop(slackFile, address)
		}
		target, err := url.Parse(address)
		if err != nil {
			t.Fatal(err)
		}
		request, err := download(context.Background(), target, "xoxb-token-a")
		if err != nil {
			t.Fatal(err)
		}
		a, _, _ := offline(t)
		client := a.downloader("xoxb-token-a")
		client.Transport = o
		response, err := client.Do(request)
		if response != nil {
			response.Body.Close()
		}
		if (err == nil) != reached || (o.seen("/end") != nil) != reached {
			t.Errorf("%d redirects: download failed with %v", count, err)
		}
	}
}
