package codeassist

import (
	"context"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// seen records the protocol, ALPN, and headers observed by the TLS test server.
type seen struct {
	proto, alpn string
	header      http.Header
}

func TestOAuthAndAPICallsResolveHeadersWhenSent(t *testing.T) {
	type sent struct{ path, agent string }
	calls := make(chan sent, 20)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls <- sent{r.URL.Path, r.Header.Get("User-Agent")}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			w.Write([]byte(`{"access_token":"token","refresh_token":"refresh","expires_in":3600}`))
		case "/userinfo":
			w.Write([]byte(`{"email":"me@example.com"}`))
		default:
			w.Write([]byte(`{"currentTier":{"id":"standard-tier"},"cloudaicompanionProject":"project"}`))
		}
	}))
	defer server.Close()
	signinAt(t, server)
	version := "hub/first"
	env := func(name string) string {
		if name == "TEST_HEADER_ENV" {
			return "profile"
		}
		return ""
	}
	dynamic := func(ctx context.Context, getenv httpx.Env) map[string]string {
		if ctx == nil || getenv("TEST_HEADER_ENV") != "profile" {
			t.Error("header resolution lost the request context or profile environment")
		}
		return map[string]string{"User-Agent": version}
	}
	client := Client{ID: "client", Secret: "secret", Plain: true, RequestHeaders: dynamic}
	api := API{Base: server.URL, Plain: true, RequestHeaders: dynamic}
	for _, want := range []string{"hub/first", "hub/second", "explicit/override"} {
		version = want
		if want == "explicit/override" {
			version = "must-not-win"
			client.Headers = map[string]string{"user-agent": want}
			api.Headers = map[string]string{"user-agent": want}
		}
		ctx := context.Background()
		if _, err := Exchange(ctx, env, client, "code", "http://localhost", "verifier"); err != nil {
			t.Fatal(err)
		}
		if _, err := Refresh(ctx, env, client, "refresh", time.Second); err != nil {
			t.Fatal(err)
		}
		if _, err := api.LoadCodeAssist(ctx, env, "token", ""); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{"/token", "/userinfo", "/token", "/v1internal:loadCodeAssist"} {
			got := <-calls
			if got.path != path || got.agent != want {
				t.Fatalf("%s sent %+v; wanted %q", path, got, want)
			}
		}
	}
}

func TestAccountRenewalUsesItsConfiguredOAuthClient(t *testing.T) {
	agents := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agents <- r.Header.Get("User-Agent")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"access_token":"renewed","refresh_token":"refresh","expires_in":3600}`))
	}))
	defer server.Close()
	signinAt(t, server)
	providers, settings := profile(t, server)
	acc := account(t, providers, settings, map[string]any{AccessToken: "old", RefreshToken: "refresh", Project: "project",
		Expiry: time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)})
	kind := kindAt(server)
	kind.AccountClient = func(got credentials.Account) Client {
		if got.Name != acc.Name {
			t.Fatal("OAuth client was configured for the wrong account")
		}
		configured := kind.Client
		configured.Headers = map[string]string{"User-Agent": "account/override"}
		return configured
	}
	if renewed, err := (Source{Kind: kind}).Renew(context.Background(), acc); err != nil || !renewed {
		t.Fatalf("renewal: %v, %v", renewed, err)
	}
	if got := <-agents; got != "account/override" {
		t.Fatalf("account renewal used %q", got)
	}
}

func TestAPlainCallGoesAsItsProgramsOwnClientSendsIt(t *testing.T) {
	var mu sync.Mutex
	calls := map[string]seen{}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls[r.URL.Path] = seen{proto: r.Proto, alpn: r.TLS.NegotiatedProtocol, header: r.Header.Clone()}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			_, _ = w.Write([]byte(`{"access_token":"renewed","expires_in":3599}`))
		case "/userinfo":
			_, _ = w.Write([]byte(`{"email":"me@example.com"}`))
		default:
			_, _ = w.Write([]byte(`{"currentTier":{"id":"standard-tier"},"cloudaicompanionProject":"p"}`))
		}
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	certificate := filepath.Join(t.TempDir(), "server.pem")
	if err := os.WriteFile(certificate, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	env := func(name string) string {
		if name == "SSL_CERT_FILE" {
			return certificate
		}
		return ""
	}
	signinAt(t, server)
	agent := map[string]string{"User-Agent": "antigravity/hub/2.37.0 (test)"}
	plain := API{Base: server.URL, Headers: agent, Plain: true}
	if _, err := plain.LoadCodeAssist(context.Background(), env, "token", ""); err != nil {
		t.Fatal(err)
	}
	signedIn := Client{ID: "client", Secret: "secret", Plain: true, Headers: agent}
	if _, err := signedIn.Identify(context.Background(), env, "token"); err != nil {
		t.Fatal(err)
	}
	if _, err := Refresh(context.Background(), env, signedIn, "refresh", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	// Go's HTTP transport adds these headers automatically.
	own := []string{"Accept-Encoding", "Content-Length"}
	expect := map[string][]string{
		"/v1internal:loadCodeAssist": {"Authorization", "Content-Type", "User-Agent"},
		"/userinfo":                  {"Authorization", "User-Agent"},
		"/token":                     {"Content-Type", "User-Agent"},
	}
	for path, want := range expect {
		call, ok := calls[path]
		if !ok {
			t.Fatalf("%s was never called", path)
		}
		if call.proto != "HTTP/1.1" || call.alpn != "" {
			t.Errorf("%s used %s with ALPN %q; want HTTP/1.1 with empty ALPN", path, call.proto, call.alpn)
		}
		var names []string
		for name := range call.header {
			if !slices.Contains(own, name) {
				names = append(names, name)
			}
		}
		slices.Sort(names)
		if strings.Join(names, ",") != strings.Join(want, ",") {
			t.Errorf("%s headers = %v; want %v", path, names, want)
		}
	}
	if got := calls["/v1internal:loadCodeAssist"].header.Get("User-Agent"); got != agent["User-Agent"] {
		t.Errorf("loadCodeAssist User-Agent = %q; want %q", got, agent["User-Agent"])
	}
	if got := calls["/token"].header.Get("User-Agent"); got != agent["User-Agent"] {
		t.Errorf("token refresh User-Agent = %q; want %q", got, agent["User-Agent"])
	}
	// Non-plain requests default Accept to application/json.
	if _, err := (API{Base: server.URL}).LoadCodeAssist(context.Background(), env, "token", ""); err != nil {
		t.Fatal(err)
	}
	if got := calls["/v1internal:loadCodeAssist"].header.Get("Accept"); got != "application/json" {
		t.Errorf("non-plain Accept header = %q; want application/json", got)
	}
}
