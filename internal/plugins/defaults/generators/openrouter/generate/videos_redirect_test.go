package generate

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// heard records an HTTP request received by a loopback test server.
type heard struct {
	method string
	path   string
	header http.Header
	body   string
}

// move configures a redirect status and Location target for a path.
type move struct {
	status int
	to     string
}

// relay is a loopback test server that records requests and serves configured redirects or a stub job.
type relay struct {
	server *httptest.Server
	mu     sync.Mutex
	heard  []heard
	moves  map[string]move
}

// newRelay starts a relay server and registers its cleanup.
func newRelay(t *testing.T) *relay {
	t.Helper()
	r := &relay{moves: map[string]move{}}
	r.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.heard = append(r.heard, heard{method: req.Method, path: req.URL.Path, header: req.Header.Clone(), body: string(body)})
		next, moved := r.moves[req.URL.Path]
		r.mu.Unlock()
		if moved {
			w.Header().Set("Location", next.to)
			w.WriteHeader(next.status)
			return
		}
		io.WriteString(w, `{"id":"job-a","status":"in_progress"}`)
	}))
	t.Cleanup(r.server.Close)
	return r
}

// bounce configures a redirect response for path.
func (r *relay) bounce(path string, status int, to string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.moves[path] = move{status: status, to: to}
}

// take returns and clears all recorded requests.
func (r *relay) take() []heard {
	r.mu.Lock()
	defer r.mu.Unlock()
	taken := r.heard
	r.heard = nil
	return taken
}

// keyed lists sensitive auth, custom route, and attribution headers that must stay on the OpenRouter origin.
var keyed = []string{"Authorization", "Http-Referer", "X-Title", "Referer", "X-Extra"}

// TestRequestKeepsTheKeyOnItsOrigin verifies that credentials stay on the OpenRouter origin across redirects and that 307/308 cross-origin redirects are blocked.
func TestRequestKeepsTheKeyOnItsOrigin(t *testing.T) {
	none := httpx.Env(func(string) string { return "" })
	headers := routeHeaders(provider.Route{APIKey: "key-a", Headers: map[string]string{"X-Extra": "x"}})
	submit := []byte(`{"model":"vendor/model-a","prompt":"a lake at dawn"}`)
	call := func(method, address string, body []byte) (int, []byte, error) {
		return request(context.Background(), none, method, address, headers, body, 10*time.Second)
	}
	t.Run("same origin", func(t *testing.T) {
		home := newRelay(t)
		home.bounce("/videos/job-a", http.StatusFound, home.server.URL+"/videos/job-a/moved")
		if status, _, err := call(http.MethodGet, home.server.URL+"/videos/job-a", nil); err != nil || status != http.StatusOK {
			t.Fatalf("poll returned status=%d err=%v", status, err)
		}
		hops := home.take()
		if len(hops) != 2 || hops[1].path != "/videos/job-a/moved" {
			t.Fatalf("unexpected OpenRouter requests: %+v", hops)
		}
		for i, hop := range hops {
			if hop.header.Get("Authorization") != "Bearer key-a" || hop.header.Get("X-Title") == "" || hop.header.Get("X-Extra") != "x" {
				t.Errorf("same-origin hop %d missing expected headers: %v", i, hop.header)
			}
		}
	})
	t.Run("poll elsewhere", func(t *testing.T) {
		home, other := newRelay(t), newRelay(t)
		home.bounce("/videos/job-a", http.StatusFound, other.server.URL+"/away")
		other.bounce("/away", http.StatusFound, home.server.URL+"/back")
		status, raw, err := call(http.MethodGet, home.server.URL+"/videos/job-a", nil)
		if err != nil || status != http.StatusOK || !strings.Contains(string(raw), "job-a") {
			t.Fatalf("poll returned status=%d body=%q err=%v", status, raw, err)
		}
		first, away := home.take(), other.take()
		if len(first) != 2 || first[0].header.Get("Authorization") != "Bearer key-a" || first[0].header.Get("X-Extra") != "x" || len(away) != 1 {
			t.Fatalf("unexpected hop counts: home=%+v other=%+v", first, away)
		}
		for name, hop := range map[string]heard{"other origin": away[0], "return hop": first[1]} {
			for _, header := range keyed {
				if value := hop.header.Get(header); value != "" {
					t.Errorf("%s unexpectedly received %s = %q", name, header, value)
				}
			}
		}
	})
	t.Run("submit elsewhere", func(t *testing.T) {
		for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect, http.StatusFound, http.StatusSeeOther} {
			home, other := newRelay(t), newRelay(t)
			home.bounce("/videos", status, other.server.URL+"/videos")
			got, _, err := call(http.MethodPost, home.server.URL+"/videos", submit)
			first, away := home.take(), other.take()
			if len(first) != 1 || first[0].header.Get("Authorization") != "Bearer key-a" || first[0].header.Get("X-Extra") != "x" || first[0].body != string(submit) {
				t.Fatalf("%d: unexpected OpenRouter request: %+v", status, first)
			}
			resent := status == http.StatusTemporaryRedirect || status == http.StatusPermanentRedirect
			switch {
			case resent && (err == nil || got != status || len(away) != 0 ||
				!strings.Contains(err.Error(), fmt.Sprintf("returned a redirect (HTTP %d)", status))):
				t.Errorf("%d: submit returned status=%d err=%v, other=%+v", status, got, err, away)
			case !resent && (err != nil || len(away) != 1 || away[0].method != http.MethodGet || away[0].body != ""):
				t.Errorf("%d: submit returned status=%d err=%v, other=%+v", status, got, err, away)
			case !resent:
				for _, header := range keyed {
					if value := away[0].header.Get(header); value != "" {
						t.Errorf("%d: other origin unexpectedly received %s = %q", status, header, value)
					}
				}
			}
		}
	})
}
