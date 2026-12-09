package generation

import (
	"context"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	webconfig "github.com/nickheyer/icebath/v2/internal/web/config"
)

// drawing is the test download body: the PNG signature and a few bytes
const drawing = "\x89PNG\r\n\x1a\nbytes-a"

// move is the redirect that a shelf path answers: the status and the Location. The Location gets the request query appended
type move struct {
	status int
	to     string
}

// shelf serves the test downloads at three loopback addresses: home, mapped (the home port under its IPv4-mapped IPv6 host, another
// host on the same port) and other (a second port). A path in moves answers its redirect, and every other path answers the drawing as a
// PNG picture
type shelf struct {
	home, mapped, other string

	mu    sync.Mutex
	moves map[string]move
	hops  []hop
}

// shelve starts the two test servers on loopback
func shelve(t *testing.T) *shelf {
	t.Helper()
	s := &shelf{}
	home := httptest.NewServer(s)
	t.Cleanup(home.Close)
	other := httptest.NewServer(s)
	t.Cleanup(other.Close)
	_, port, err := net.SplitHostPort(home.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	s.home, s.other = home.URL, other.URL
	s.mapped = "http://" + net.JoinHostPort("::ffff:127.0.0.1", port)
	return s
}

// route sets the redirects that the paths answer, and forgets the requests taken so far
func (s *shelf) route(moves map[string]move) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.moves, s.hops = moves, nil
}

// taken returns the requests that the servers took since the last route
func (s *shelf) taken() []hop {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.hops)
}

func (s *shelf) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.hops = append(s.hops, hop{method: r.Method, host: r.Host, path: r.URL.Path, referer: r.Referer(), header: r.Header.Clone(),
		query: r.URL.Query()})
	next, ok := s.moves[r.URL.Path]
	s.mu.Unlock()
	if !ok {
		w.Header().Set("Content-Type", "image/png")
		io.WriteString(w, drawing)
		return
	}
	to := next.to
	if to != "" && r.URL.RawQuery != "" {
		joint := "?"
		if strings.Contains(to, "?") {
			joint = "&"
		}
		to += joint + r.URL.RawQuery
	}
	if to != "" {
		w.Header().Set("Location", to)
	}
	w.WriteHeader(next.status)
}

// cacher returns a job on settings for the default profile with private addresses allowed, so the web client reaches the loopback
// servers
func cacher(t *testing.T) *Job {
	t.Helper()
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: webconfig.Key, Title: "Web", Settings: []config.Setting{
		{Key: webconfig.PrivateURLs, Title: "Private addresses", Default: true},
		{Key: webconfig.FakeIPRanges, Title: "Fake IP ranges", Default: []string{}},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return &Job{Config: cfg}
}

// cached reports whether the path is a PNG cache file with the drawing in it
func cached(path string) bool {
	data, err := os.ReadFile(path)
	return err == nil && string(data) == drawing && strings.HasSuffix(path, ".png")
}

// TestDownloadSendsTheHeadersOnlyToTheOrigin checks that the headers go with a first request on the Origin origin, and that a first
// request to another port or host, or a download without an Origin, goes without them
func TestDownloadSendsTheHeadersOnlyToTheOrigin(t *testing.T) {
	s := shelve(t)
	job := cacher(t)
	for _, c := range []struct {
		name, address, origin string
		kept                  bool
	}{
		{"same origin", s.home + "/media/a.png", s.home + "/v1", true},
		{"port", s.other + "/media/a.png", s.home + "/v1", false},
		{"host", s.mapped + "/media/a.png", s.home + "/v1", false},
		{"no origin", s.home + "/media/a.png", "", false},
	} {
		s.route(nil)
		path, err := job.Download(context.Background(), Image, c.address, Fetch{Prefix: "test", Headers: secrets, Origin: c.origin})
		hops := s.taken()
		if err != nil || !cached(path) || len(hops) != 1 {
			t.Fatalf("%s: the download answered %q after %+v: %v", c.name, path, hops, err)
		}
		if carries(hops[0]) != c.kept || !c.kept && leaks(hops[0]) {
			t.Errorf("%s: the request came in the form %+v", c.name, hops[0])
		}
	}
}

// TestDownloadRedirectsLeaveTheHeadersBehind checks that a redirect hop never gets the headers, on the origin or off it, for every
// redirect status. A hop on the origin keeps the first address's credential query parameter, and a hop to another port or host goes
// without it and without a Referer
func TestDownloadRedirectsLeaveTheHeadersBehind(t *testing.T) {
	s := shelve(t)
	job := cacher(t)
	for _, c := range []redirect{{"same origin", s.home + "/media/a.png", true}, {"host", s.mapped + "/media/a.png", false},
		{"port", s.other + "/media/a.png", false}} {
		for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect,
			http.StatusPermanentRedirect} {
			s.route(map[string]move{"/start": {status, c.to}})
			path, err := job.Download(context.Background(), Image, s.home+"/start?key=query-a&q=words", Fetch{Prefix: "test",
				Headers: secrets, Origin: s.home + "/v1"})
			hops := s.taken()
			if err != nil || !cached(path) || len(hops) != 2 || !carries(hops[0]) || hops[0].query.Get("key") != "query-a" {
				t.Fatalf("%s %d: the download answered %q after %+v: %v", c.name, status, path, hops, err)
			}
			next := hops[1]
			if next.path != "/media/a.png" || leaks(next) || next.query.Get("q") != "words" || c.kept != (next.query.Get("key") == "query-a") {
				t.Errorf("%s %d: the redirect came in the form %+v", c.name, status, next)
			}
		}
	}
}

// TestDownloadNeverBringsTheCredentialsBack checks that the first address's user info signs the first request, and that a chain that
// leaves the origin and returns carries neither that user info nor the first address's credential query parameter, even when a
// redirect repeats them
func TestDownloadNeverBringsTheCredentialsBack(t *testing.T) {
	s := shelve(t)
	job := cacher(t)
	signed := strings.Replace(s.home, "http://", "http://user-a:pass-a@", 1)
	s.route(map[string]move{"/start": {http.StatusFound, s.other + "/bounce"},
		"/bounce": {http.StatusFound, signed + "/back?key=query-a"}})
	path, err := job.Download(context.Background(), Image, signed+"/start?key=query-a&q=words", Fetch{Prefix: "test", Origin: s.home})
	hops := s.taken()
	if err != nil || !cached(path) || len(hops) != 3 || hops[1].path != "/bounce" || hops[2].path != "/back" {
		t.Fatalf("the download answered %q after %+v: %v", path, hops, err)
	}
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("user-a:pass-a"))
	if first := hops[0]; first.header.Get("Authorization") != basic || first.query.Get("key") != "query-a" {
		t.Errorf("the first request came in the form %+v", first)
	}
	for _, next := range hops[1:] {
		if next.header.Get("Authorization") != "" || next.referer != "" || next.query.Has("key") || next.query.Get("q") != "words" {
			t.Errorf("the redirect to %s came in the form %+v", next.path, next)
		}
	}
}

// TestDownloadChecksEachHop checks that a download on the Origin origin skips the private address checks, and that a redirect from it
// to another port on this computer is refused before any request goes there when the settings refuse private addresses
func TestDownloadChecksEachHop(t *testing.T) {
	s := shelve(t)
	job := cacher(t)
	if err := job.Config.Set(webconfig.PrivateURLs, false); err != nil {
		t.Fatal(err)
	}
	s.route(nil)
	path, err := job.Download(context.Background(), Image, s.home+"/media/a.png", Fetch{Prefix: "test", Origin: s.home})
	if err != nil || !cached(path) {
		t.Fatalf("a download on the Origin origin answered %q: %v", path, err)
	}
	s.route(map[string]move{"/start": {http.StatusFound, s.other + "/media/a.png"}})
	path, err = job.Download(context.Background(), Image, s.home+"/start", Fetch{Prefix: "test", Headers: secrets, Origin: s.home})
	hops := s.taken()
	if err == nil || path != "" || !strings.Contains(err.Error(), "failed the SSRF safety check") || len(hops) != 1 {
		t.Errorf("a redirect to a private address answered %q after %+v: %v", path, hops, err)
	}
}

// TestDownloadStopsAfterFiveRedirects checks that a download follows 5 redirects and fails on the sixth, and that a redirect without a
// Location fails
func TestDownloadStopsAfterFiveRedirects(t *testing.T) {
	s := shelve(t)
	job := cacher(t)
	s.route(map[string]move{"/loop": {http.StatusFound, s.home + "/loop"}})
	path, err := job.Download(context.Background(), Image, s.home+"/loop", Fetch{Prefix: "test", Origin: s.home})
	if hops := s.taken(); err == nil || path != "" || len(hops) != maxRedirects+1 || !strings.Contains(err.Error(), "exceeded 5 redirects") {
		t.Errorf("a redirect loop answered %q after %d requests: %v", path, len(hops), err)
	}
	s.route(map[string]move{"/start": {http.StatusFound, ""}})
	path, err = job.Download(context.Background(), Image, s.home+"/start", Fetch{Prefix: "test", Origin: s.home})
	if hops := s.taken(); err == nil || path != "" || len(hops) != 1 || !strings.Contains(err.Error(), "redirected without a Location") {
		t.Errorf("a redirect without a Location answered %q after %d requests: %v", path, len(hops), err)
	}
}
