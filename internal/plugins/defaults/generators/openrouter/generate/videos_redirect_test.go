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

	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// heard is one request that a loopback test server took: the method, the path, the headers and the body
type heard struct {
	method string
	path   string
	header http.Header
	body   string
}

// move is the redirect that a relay answers for one path: the status and the Location
type move struct {
	status int
	to     string
}

// relay is a loopback test server that records each request, answers a path in moves with its redirect and every other path with a job
type relay struct {
	server *httptest.Server
	mu     sync.Mutex
	heard  []heard
	moves  map[string]move
}

// newRelay starts a relay that the test closes when it ends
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

// bounce sets the redirect that the relay answers for the path
func (r *relay) bounce(path string, status int, to string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.moves[path] = move{status: status, to: to}
}

// take returns the recorded requests and forgets them
func (r *relay) take() []heard {
	r.mu.Lock()
	defer r.mu.Unlock()
	taken := r.heard
	r.heard = nil
	return taken
}

// keyed lists the headers that the OpenRouter requests carry and that only the OpenRouter origin gets, with the Referer
var keyed = []string{"Authorization", "Http-Referer", "X-Title", "Referer"}

// TestRequestKeepsTheKeyOnItsOrigin checks that request sends the key and the attribution headers on a redirect within the OpenRouter
// origin, that a poll redirected to another origin, or back again, goes there without them and without a Referer, that a submit
// redirected there with 307 or 308 stops with that status before the body leaves, and that one redirected with 302 or 303 reaches the
// other origin as a GET without its body or its key
func TestRequestKeepsTheKeyOnItsOrigin(t *testing.T) {
	none := httpx.Env(func(string) string { return "" })
	headers := requestHeaders("key-a")
	submit := []byte(`{"model":"vendor/model-a","prompt":"a lake at dawn"}`)
	call := func(method, address string, body []byte) (int, []byte, error) {
		return request(context.Background(), none, method, address, headers, body, 10*time.Second)
	}
	t.Run("same origin", func(t *testing.T) {
		home := newRelay(t)
		home.bounce("/videos/job-a", http.StatusFound, home.server.URL+"/videos/job-a/moved")
		if status, _, err := call(http.MethodGet, home.server.URL+"/videos/job-a", nil); err != nil || status != http.StatusOK {
			t.Fatalf("the poll answered %d with %v", status, err)
		}
		hops := home.take()
		if len(hops) != 2 || hops[1].path != "/videos/job-a/moved" {
			t.Fatalf("the OpenRouter server took %+v", hops)
		}
		for i, hop := range hops {
			if hop.header.Get("Authorization") != "Bearer key-a" || hop.header.Get("X-Title") == "" {
				t.Errorf("request %d on the OpenRouter origin went with %v", i, hop.header)
			}
		}
	})
	t.Run("poll elsewhere", func(t *testing.T) {
		home, other := newRelay(t), newRelay(t)
		home.bounce("/videos/job-a", http.StatusFound, other.server.URL+"/away")
		other.bounce("/away", http.StatusFound, home.server.URL+"/back")
		status, raw, err := call(http.MethodGet, home.server.URL+"/videos/job-a", nil)
		if err != nil || status != http.StatusOK || !strings.Contains(string(raw), "job-a") {
			t.Fatalf("the poll answered %d and %q with %v", status, raw, err)
		}
		first, away := home.take(), other.take()
		if len(first) != 2 || first[0].header.Get("Authorization") != "Bearer key-a" || len(away) != 1 {
			t.Fatalf("the OpenRouter server took %+v and the other server took %+v", first, away)
		}
		for name, hop := range map[string]heard{"the other origin": away[0], "the return": first[1]} {
			for _, header := range keyed {
				if value := hop.header.Get(header); value != "" {
					t.Errorf("%s got %s = %q", name, header, value)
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
			if len(first) != 1 || first[0].header.Get("Authorization") != "Bearer key-a" || first[0].body != string(submit) {
				t.Fatalf("%d: the OpenRouter server took %+v", status, first)
			}
			resent := status == http.StatusTemporaryRedirect || status == http.StatusPermanentRedirect
			switch {
			case resent && (err == nil || got != status || len(away) != 0 ||
				!strings.Contains(err.Error(), fmt.Sprintf("answered with a redirect, HTTP %d,", status))):
				t.Errorf("%d: the submit answered %d with %v after the other server took %+v", status, got, err, away)
			case !resent && (err != nil || len(away) != 1 || away[0].method != http.MethodGet || away[0].body != ""):
				t.Errorf("%d: the submit answered %d with %v after the other server took %+v", status, got, err, away)
			case !resent:
				for _, header := range keyed {
					if value := away[0].header.Get(header); value != "" {
						t.Errorf("%d: the other origin got %s = %q", status, header, value)
					}
				}
			}
		}
	})
}
