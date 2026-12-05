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

// What the test keeps going, as unwell as the test says it is
type keeping struct {
	problems []Problem
}

func (*keeping) Mount(*connect.Server) {}

func (k *keeping) Unwell(context.Context) []Problem { return k.problems }

// The password of the server of the test
const pass = "the password of the server of the test"

// What the routes of health answer the request
func probed(handler http.Handler, method, path, given string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, nil)
	if given != "" {
		request.SetBasicAuth("icebath", given)
	}
	answer := httptest.NewRecorder()
	handler.ServeHTTP(answer, request)
	return answer
}

// The answer a stranger reads: the status code and the one word, plain, kept by nothing between, and nothing that asks for a password
func stranger(t *testing.T, answer *httptest.ResponseRecorder, status int, word string) {
	t.Helper()
	if answer.Code != status || answer.Body.String() != word || answer.Header().Get("Content-Type") != "text/plain; charset=utf-8" ||
		answer.Header().Get("Cache-Control") != "no-store" || answer.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("a stranger was answered %d %q with %v, want %d %q", answer.Code, answer.Body.String(), answer.Header(), status, word)
	}
}

// What whoever gives the password reads, decoded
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
		t.Fatalf("the holder of the password was answered %d with %v, want %d", answer.Code, answer.Header(), status)
	}
	var read whole
	if err := json.Unmarshal(answer.Body.Bytes(), &read); err != nil {
		t.Fatalf("the answer %q does not read: %v", answer.Body.String(), err)
	}
	return read
}

func TestHealthTellsAStrangerAWordAndTheHolderOfThePasswordAll(t *testing.T) {
	srv, _ := serving(t)
	kept := &keeping{}
	srv.Register(kept)
	handler := srv.handler(pass)

	// A server that does not serve is not well and not alive
	stranger(t, probed(handler, http.MethodGet, HealthPath, ""), http.StatusServiceUnavailable, "unwell\n")
	stranger(t, probed(handler, http.MethodGet, LivePath, ""), http.StatusServiceUnavailable, "unwell\n")
	if read := keyHolder(t, probed(handler, http.MethodGet, HealthPath, pass), http.StatusServiceUnavailable); read.Well ||
		read.Serving || read.Address != "" || read.Since != "" || len(read.Problems) != 0 {
		t.Fatalf("not serving, the holder of the password read %+v", read)
	}

	// Serving with nothing unwell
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
		t.Fatalf("well, the holder of the password read %+v", read)
	}

	// Serving with a service that is not well: unwell to the first route, alive to the second
	kept.problems = []Problem{{Name: "chatapps", Title: "Chat apps", Why: "Telegram of default did not connect: the token was refused."}}
	for _, given := range []string{"", "a wrong password"} {
		answer := probed(handler, http.MethodGet, HealthPath, given)
		stranger(t, answer, http.StatusServiceUnavailable, "unwell\n")
		for _, secret := range []string{"chatapps", "Chat apps", "Telegram", "token", "127.0.0.1", "7433"} {
			if strings.Contains(answer.Body.String()+strings.Join(answer.Header().Values("Content-Type"), ""), secret) {
				t.Fatalf("a stranger read %q in %q", secret, answer.Body.String())
			}
		}
		stranger(t, probed(handler, http.MethodHead, HealthPath, given), http.StatusServiceUnavailable, "")
		stranger(t, probed(handler, http.MethodGet, LivePath, given), http.StatusOK, "ok\n")
	}
	read := keyHolder(t, probed(handler, http.MethodGet, HealthPath, pass), http.StatusServiceUnavailable)
	if read.Status != "unwell" || read.Well || !read.Serving || len(read.Problems) != 1 || read.Problems[0]["name"] != "chatapps" ||
		read.Problems[0]["title"] != "Chat apps" || read.Problems[0]["why"] != kept.problems[0].Why {
		t.Fatalf("unwell, the holder of the password read %+v", read)
	}
	if answer := probed(handler, http.MethodHead, HealthPath, pass); answer.Code != http.StatusServiceUnavailable || answer.Body.Len() != 0 {
		t.Fatalf("a HEAD of the holder of the password was answered %d %q", answer.Code, answer.Body.String())
	}

	// Asked with another method, the routes say which they take
	for _, path := range []string{HealthPath, LivePath} {
		if answer := probed(handler, http.MethodPost, path, ""); answer.Code != http.StatusMethodNotAllowed || answer.Header().Get("Allow") != "GET, HEAD" {
			t.Fatalf("a POST to %s was answered %d with %v", path, answer.Code, answer.Header())
		}
	}

	// The health of the server says the same
	health := srv.Health(context.Background())
	if health.Well() || health.At != "127.0.0.1:7433" || !health.Since.Equal(since) || len(health.Problems) != 1 {
		t.Fatalf("the health of the server is %+v", health)
	}
	kept.problems = nil
	if !srv.Health(context.Background()).Well() {
		t.Fatal("the server is not well with nothing unwell")
	}
}
