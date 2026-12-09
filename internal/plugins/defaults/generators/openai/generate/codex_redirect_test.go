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

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// heard is one request that a loopback test server took: the path, the headers and the body
type heard struct {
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
	e.heard = append(e.heard, heard{path: r.URL.Path, header: r.Header.Clone(), body: string(body)})
}

// taken returns the recorded requests
func (e *ear) taken() []heard {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]heard(nil), e.heard...)
}

// TestPostCodexRefusesRedirects checks that postCodex sends the sign-in, the account header and the prompt to the Codex address, and
// that every redirect status ends the request with that status, so the server on the other origin never gets a request
func TestPostCodexRefusesRedirects(t *testing.T) {
	var other ear
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		other.record(r)
		io.WriteString(w, `{"data":[{"b64_json":"aGk="}]}`)
	}))
	t.Cleanup(elsewhere.Close)
	none := httpx.Env(func(string) string { return "" })
	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect} {
		var home ear
		codex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			home.record(r)
			w.Header().Set("Location", elsewhere.URL+r.URL.Path)
			w.WriteHeader(status)
		}))
		route := provider.Route{BaseURL: codex.URL, APIKey: "token-a", Headers: map[string]string{"ChatGPT-Account-Id": "account-a"}}
		_, _, got, err := postCodex(context.Background(), none, route, map[string]any{"prompt": "a lake at dawn"}, nil)
		codex.Close()
		if err == nil || got != status || !strings.Contains(err.Error(), fmt.Sprintf("answered with a redirect, HTTP %d.", status)) {
			t.Errorf("%d: postCodex answered status %d with %v", status, got, err)
		}
		asked := home.taken()
		switch {
		case len(asked) != 1:
			t.Fatalf("%d: the Codex server took %d requests", status, len(asked))
		case asked[0].path != "/images/generations" || asked[0].header.Get("Authorization") != "Bearer token-a" ||
			asked[0].header.Get("ChatGPT-Account-Id") != "account-a" || !strings.Contains(asked[0].body, "a lake at dawn"):
			t.Errorf("%d: the Codex server took %+v", status, asked[0])
		}
	}
	if leaked := other.taken(); len(leaked) != 0 {
		t.Errorf("the server on the other origin took %+v", leaked)
	}
}
