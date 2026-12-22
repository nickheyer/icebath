package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
)

// keeping is a test Keeper returning configured problems.
type keeping struct {
	problems []Problem
}

func (*keeping) Mount(*connect.Server) {}

func (k *keeping) Unwell(context.Context) []Problem { return k.problems }

// pass is the test server password.
const pass = "test-server-password"

// probed sends an HTTP request to the health handler with optional basic auth.
func probed(handler http.Handler, method, path, given string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, nil)
	if given != "" {
		request.SetBasicAuth("icebath", given)
	}
	answer := httptest.NewRecorder()
	handler.ServeHTTP(answer, request)
	return answer
}

// stranger asserts an unauthenticated plain-text health response without auth challenge headers.
func stranger(t *testing.T, answer *httptest.ResponseRecorder, status int, word string) {
	t.Helper()
	if answer.Code != status || answer.Body.String() != word || answer.Header().Get("Content-Type") != "text/plain; charset=utf-8" ||
		answer.Header().Get("Cache-Control") != "no-store" || answer.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("unauthenticated response = %d %q with %v, want %d %q", answer.Code, answer.Body.String(), answer.Header(), status, word)
	}
}

// whole decodes the authenticated JSON health response.
type whole struct {
	Status   string              `json:"status"`
	Well     bool                `json:"well"`
	Serving  bool                `json:"serving"`
	Address  string              `json:"address"`
	Since    string              `json:"since"`
	Problems []map[string]string `json:"problems"`
}

func keyHolder(t *testing.T, answer *httptest.ResponseRecorder, status int) whole {
	t.Helper()
	if answer.Code != status || answer.Header().Get("Content-Type") != "application/json" || answer.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("authenticated response = %d with %v, want %d", answer.Code, answer.Header(), status)
	}
	var read whole
	if err := json.Unmarshal(answer.Body.Bytes(), &read); err != nil {
		t.Fatalf("failed to decode JSON response %q: %v", answer.Body.String(), err)
	}
	return read
}

func TestHealthTellsAStrangerAWordAndTheHolderOfThePasswordAll(t *testing.T) {
	srv, _ := serving(t)
	kept := &keeping{}
	srv.Register(kept)
	handler := srv.handler(pass)

	// Unstarted server fails both readiness and liveness checks.
	stranger(t, probed(handler, http.MethodGet, HealthPath, ""), http.StatusServiceUnavailable, "unwell\n")
	stranger(t, probed(handler, http.MethodGet, LivePath, ""), http.StatusServiceUnavailable, "unwell\n")
	if read := keyHolder(t, probed(handler, http.MethodGet, HealthPath, pass), http.StatusServiceUnavailable); read.Well ||
		read.Serving || read.Address != "" || read.Since != "" || len(read.Problems) != 0 {
		t.Fatalf("unstarted server returned %+v", read)
	}

	// Serving server with no problems.
	since := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	srv.mu.Lock()
	srv.at, srv.since = "127.0.0.1:7433", since
	srv.mu.Unlock()
	stranger(t, probed(handler, http.MethodGet, HealthPath, ""), http.StatusOK, "ok\n")
	stranger(t, probed(handler, http.MethodGet, LivePath, ""), http.StatusOK, "ok\n")
	stranger(t, probed(handler, http.MethodHead, HealthPath, ""), http.StatusOK, "")
	stranger(t, probed(handler, http.MethodHead, LivePath, ""), http.StatusOK, "")
	if read := keyHolder(t, probed(handler, http.MethodGet, HealthPath, pass), http.StatusOK); read.Status != "ok" || !read.Well ||
		!read.Serving || read.Address != "127.0.0.1:7433" || read.Since != "2026-12-01T08:00:00Z" || read.Problems == nil || len(read.Problems) != 0 {
		t.Fatalf("healthy server returned %+v", read)
	}

	// Failing subsystem makes /healthz fail while /livez remains ok.
	kept.problems = []Problem{{Name: "chatapps", Title: "Chat apps", Why: "Default Telegram failed to connect: invalid token."}}
	for _, given := range []string{"", "wrong-password"} {
		answer := probed(handler, http.MethodGet, HealthPath, given)
		stranger(t, answer, http.StatusServiceUnavailable, "unwell\n")
		for _, secret := range []string{"chatapps", "Chat apps", "Telegram", "token", "127.0.0.1", "7433"} {
			if strings.Contains(answer.Body.String()+strings.Join(answer.Header().Values("Content-Type"), ""), secret) {
				t.Fatalf("unauthenticated response leaked %q in %q", secret, answer.Body.String())
			}
		}
		stranger(t, probed(handler, http.MethodHead, HealthPath, given), http.StatusServiceUnavailable, "")
		stranger(t, probed(handler, http.MethodGet, LivePath, given), http.StatusOK, "ok\n")
	}
	read := keyHolder(t, probed(handler, http.MethodGet, HealthPath, pass), http.StatusServiceUnavailable)
	if read.Status != "unwell" || read.Well || !read.Serving || len(read.Problems) != 1 || read.Problems[0]["name"] != "chatapps" ||
		read.Problems[0]["title"] != "Chat apps" || read.Problems[0]["why"] != kept.problems[0].Why {
		t.Fatalf("unhealthy server returned %+v", read)
	}
	if answer := probed(handler, http.MethodHead, HealthPath, pass); answer.Code != http.StatusServiceUnavailable || answer.Body.Len() != 0 {
		t.Fatalf("authenticated HEAD response = %d %q", answer.Code, answer.Body.String())
	}

	// Unsupported methods return 405 with Allow header.
	for _, path := range []string{HealthPath, LivePath} {
		if answer := probed(handler, http.MethodPost, path, ""); answer.Code != http.StatusMethodNotAllowed || answer.Header().Get("Allow") != "GET, HEAD" {
			t.Fatalf("POST %s returned %d with %v", path, answer.Code, answer.Header())
		}
	}

	// Direct Server.Health call reflects the same state.
	health := srv.Health(context.Background())
	if health.Well() || health.At != "127.0.0.1:7433" || !health.Since.Equal(since) || len(health.Problems) != 1 {
		t.Fatalf("srv.Health() = %+v", health)
	}
	kept.problems = nil
	if !srv.Health(context.Background()).Well() {
		t.Fatal("srv.Health().Well() = false with no problems")
	}
}

// A server a program runs in its own process and that listens on no address serves that program's own clients, so it is well while no
// subsystem has a problem. A standalone server that listens nowhere is not well, and an embedded server that listens is well as any is.
func TestAServerInsideAProgramIsWellWithoutAnAddress(t *testing.T) {
	srv, _ := serving(t)
	kept := &keeping{}
	srv.Register(kept)
	if health := srv.Health(t.Context()); health.Inside || health.Well() {
		t.Fatalf("a standalone server that listens nowhere = %+v, want neither inside nor well", health)
	}
	srv.Embed("")
	if health := srv.Health(t.Context()); !health.Inside || !health.Well() || health.At != "" {
		t.Fatalf("an embedded server that listens nowhere = %+v, want inside and well", health)
	}
	kept.problems = []Problem{{Name: "chatapps", Title: "Chat apps", Why: "Default Telegram failed to connect."}}
	if health := srv.Health(t.Context()); !health.Inside || health.Well() {
		t.Fatalf("an embedded server with a problem = %+v, want inside and not well", health)
	}
	kept.problems = nil
	srv.mu.Lock()
	srv.at = "127.0.0.1:7433"
	srv.mu.Unlock()
	if health := srv.Health(t.Context()); health.Inside || !health.Well() || health.At != "127.0.0.1:7433" {
		t.Fatalf("an embedded server that listens = %+v, want well at its address and not inside", health)
	}
}
