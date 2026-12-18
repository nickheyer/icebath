package tools

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync/atomic"
	"testing"
)

// liveBrowserPath is a synthetic DevTools browser path for test fixtures.
const liveBrowserPath = "/devtools/browser/0a1b2c3d-4e5f-4789-abcd-ef0123456789"

// liveVersion is the /json/version payload matching liveBrowserPath.
const liveVersion = `{"webSocketDebuggerUrl":"ws://127.0.0.1:9` + liveBrowserPath + `"}`

// loopbackPort extracts the TCP port from server.URL.
func loopbackPort(t *testing.T, server *httptest.Server) int {
	t.Helper()
	address, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(address.Port())
	if err != nil {
		t.Fatal(err)
	}
	return port
}

// TestDevtoolsProbeNeverFollowsARedirect verifies that devtoolsProbe and devtoolsLive do not follow HTTP redirects.
func TestDevtoolsProbeNeverFollowsARedirect(t *testing.T) {
	var heard atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		heard.Add(1)
		io.WriteString(w, liveVersion)
	}))
	t.Cleanup(other.Close)
	home := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusFound)
	}))
	t.Cleanup(home.Close)
	resp, err := devtoolsProbe().Get(home.URL + "/json/version")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || heard.Load() != 0 {
		t.Errorf("probe status = %d, target requests = %d; want 302 and 0", resp.StatusCode, heard.Load())
	}
	if devtoolsLive(loopbackPort(t, home), liveBrowserPath) || heard.Load() != 0 {
		t.Errorf("redirecting port reported live (target requests = %d)", heard.Load())
	}
	if !devtoolsLive(loopbackPort(t, other), liveBrowserPath) {
		t.Error("answering port reported not live")
	}
}

// TestDevtoolsLiveNeedsASuccessfulAnswer verifies that non-2xx HTTP responses never count as live even with a valid body.
func TestDevtoolsLiveNeedsASuccessfulAnswer(t *testing.T) {
	for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect, http.StatusNotFound} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "http://127.0.0.1:9/json/version")
			w.WriteHeader(status)
			io.WriteString(w, liveVersion)
		}))
		live := devtoolsLive(loopbackPort(t, server), liveBrowserPath)
		server.Close()
		if live {
			t.Errorf("status %d counted as live", status)
		}
	}
}
