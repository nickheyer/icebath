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

// ear records the requests that a loopback test server takes
type ear struct {
	mu    sync.Mutex
	heard []heard
}

// record keeps the request with its body
func (e *ear) record(r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.heard = append(e.heard, heard{method: r.Method, path: r.URL.Path, header: r.Header.Clone(), body: string(body)})
}

// taken returns the recorded requests
func (e *ear) taken() []heard {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]heard(nil), e.heard...)
}

// TestSendRefusesRedirects checks that a submit and a poll send the xAI key to the xAI address, and that every redirect status ends the
// request with that status, so the server on the other origin never gets a request
func TestSendRefusesRedirects(t *testing.T) {
	const prompt = `{"prompt":"a lake at dawn"}`
	var other ear
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		other.record(r)
		io.WriteString(w, `{"request_id":"job-b","status":"done"}`)
	}))
	t.Cleanup(elsewhere.Close)
	none := httpx.Env(func(string) string { return "" })
	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect} {
		var home ear
		xai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			home.record(r)
			w.Header().Set("Location", elsewhere.URL+r.URL.Path)
			w.WriteHeader(status)
		}))
		for _, c := range []struct {
			method, path string
			body         []byte
		}{{http.MethodPost, "/videos/generations", []byte(prompt)}, {http.MethodGet, "/videos/job-a", nil}} {
			got, raw, err := send(context.Background(), none, c.method, xai.URL+c.path, "key-a", c.body, 10*time.Second)
			said := fmt.Sprintf("answered with a redirect, HTTP %d.", status)
			if err == nil || got != status || raw != nil || !strings.Contains(err.Error(), said) {
				t.Errorf("%d %s: send answered status %d and %q with %v", status, c.method, got, raw, err)
			}
		}
		xai.Close()
		asked := home.taken()
		if len(asked) != 2 {
			t.Fatalf("%d: the xAI server took %d requests", status, len(asked))
		}
		for _, hop := range asked {
			if hop.header.Get("Authorization") != "Bearer key-a" {
				t.Errorf("%d: the xAI server took %s %s with %v", status, hop.method, hop.path, hop.header)
			}
		}
		submitted := asked[0]
		if submitted.method != http.MethodPost || submitted.header.Get("X-Idempotency-Key") == "" || submitted.body != prompt {
			t.Errorf("%d: the submit came to the xAI server as %+v", status, submitted)
		}
	}
	if leaked := other.taken(); len(leaked) != 0 {
		t.Errorf("the server on the other origin took %+v", leaked)
	}
}
