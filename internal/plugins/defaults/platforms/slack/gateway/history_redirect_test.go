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

// slackFile is the Slack file host where every test download begins
const slackFile = "https://files.slack.com"

// origins is a loopback server that every synthetic origin reaches. A request with a to parameter is sent on to that address, and every
// other request has its headers and its query recorded by path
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

// RoundTrip sends the request over plain http to the loopback server, whatever scheme, host and port its address names
func (o *origins) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	out.URL.Scheme, out.URL.Host = "http", o.server.Listener.Addr().String()
	return o.server.Client().Transport.RoundTrip(out)
}

// seen returns the headers the request for the path brought, nil when none came
func (o *origins) seen(path string) http.Header {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.heard[path]
}

// query returns the query the request for the path brought, nil when none came
func (o *origins) query(path string) url.Values {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.queried[path]
}

// hop returns an address on the origin that redirects to the target. Its query holds a token, which the next request carries in its
// Referer
func hop(origin, target string) string {
	return origin + "/hop?key=query-a&to=" + url.QueryEscape(target)
}

// downloaded sends the download request for the address with a synthetic app token through the app download client on the test
// transport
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
			t.Errorf("the request for %s carries the token = %v, want %v", address, got, carries)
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
			t.Errorf("Authorization at %s = %q, want the app token", path, got)
		}
	}
	if got := o.seen("/same").Get("Referer"); !strings.Contains(got, "key=query-a") {
		t.Errorf("Referer on Slack = %q, want the address before with its query", got)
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
				t.Fatalf("the redirect never reached %s", target)
			}
			for _, name := range []string{"Authorization", "Referer"} {
				if value := got.Get(name); value != "" {
					t.Errorf("%s = %q reached %s after the %s changed", name, value, target, change)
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
		t.Fatal("the redirects never came back to Slack")
	}
	if value := got.Get("Authorization"); value != "" {
		t.Errorf("Authorization = %q came back to Slack after a hop to another host", value)
	}
}

// TestRedirectKeepsFileSecretOnSlack checks that the pub_secret in a public file link goes to every Slack origin in the chain, and that
// a redirect off Slack that repeats it gets the plain query parameter without it
func TestRedirectKeepsFileSecretOnSlack(t *testing.T) {
	o := newOrigins(t)
	public := func(target string) string {
		return slackFile + "/hop?pub_secret=secret-a&to=" + url.QueryEscape(target)
	}
	downloaded(t, o, public("https://files-origin.slack.com/grid?pub_secret=secret-a&q=words"))
	downloaded(t, o, public("https://cdn.example.test/left?pub_secret=secret-a&q=words"))
	if got := o.query("/grid"); got.Get("pub_secret") != "secret-a" || got.Get("q") != "words" {
		t.Errorf("the query on Slack = %v, want the file secret and the plain parameter", got)
	}
	if got := o.query("/left"); got == nil || got.Has("pub_secret") || got.Get("q") != "words" {
		t.Errorf("the query off Slack = %v, want only the plain parameter", got)
	}
}

// TestRedirectStopsAfterThreeRedirects checks that a download follows three redirects on Slack and refuses the fourth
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
			t.Errorf("%d redirects: the download ended with %v", count, err)
		}
	}
}
