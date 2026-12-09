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

// liveBrowserPath is the DevTools browser path that a synthetic DevToolsActivePort file gives
const liveBrowserPath = "/devtools/browser/0a1b2c3d-4e5f-4789-abcd-ef0123456789"

// liveVersion is the /json/version answer from a browser with liveBrowserPath
const liveVersion = `{"webSocketDebuggerUrl":"ws://127.0.0.1:9` + liveBrowserPath + `"}`

// loopbackPort returns the listening port for a loopback test server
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

// devtoolsProbe answers a redirect with the redirect itself, the server at the redirect target never gets a request, and a port that
// redirects its probe never counts as the live browser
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
	resp, err := devtoolsProbe.Get(home.URL + "/json/version")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || heard.Load() != 0 {
		t.Errorf("the probe answered %d after the other server got %d requests", resp.StatusCode, heard.Load())
	}
	if devtoolsLive(loopbackPort(t, home), liveBrowserPath) || heard.Load() != 0 {
		t.Errorf("a redirecting port counted as the live browser after the other server got %d requests", heard.Load())
	}
	if !devtoolsLive(loopbackPort(t, other), liveBrowserPath) {
		t.Error("the port that answers with the browser id is not live")
	}
}

// An answer outside the 2xx range never counts as the live browser, even when its body gives the browser id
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
			t.Errorf("an answer with status %d counted as the live browser", status)
		}
	}
}
