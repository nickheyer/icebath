package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
)

// telling mounts test routes for open health checks, keyed profile routing, and key ID inspection.
type telling struct{}

func (telling) Mount(*connect.Server) {}

func (telling) Routes(mux *http.ServeMux, keyed func(http.Handler) http.Handler) {
	tell := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "for "+Routed(r.Context()).Profile()) })
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") })
	mux.Handle("GET /v1/thing", keyed(tell))
	mux.Handle("GET /p/{profile}/v1/thing", keyed(tell))
	who := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, KeyID(r.Context())) })
	mux.Handle("GET /v1/key", keyed(who))
	mux.Handle("GET /p/{profile}/v1/key", keyed(who))
}

// serving creates a test Server with default and other profiles in a temp home directory.
func serving(t *testing.T) (*Server, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(serverconfig.APIKeyVariable, "")
	os.Unsetenv(serverconfig.APIKeyVariable)
	cfg := config.New(dir)
	srv := New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, profile := range []string{"default", "other"} {
		if err := os.MkdirAll(cfg.ProfileDir(profile), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return srv, cfg
}

// ask sends an authenticated GET request to the test server and returns the status code and body.
func ask(t *testing.T, at, path, key string) (int, string) {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, at+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if key != "" {
		request.Header.Set("Authorization", "Bearer "+key)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(body)
}

// code extracts the error code from an OpenAI-formatted error response.
func code(t *testing.T, body string) string {
	t.Helper()
	var refused struct {
		Error struct {
			Message, Type, Code string
		}
	}
	if err := json.Unmarshal([]byte(body), &refused); err != nil || refused.Error.Message == "" || refused.Error.Type != "invalid_request_error" {
		t.Fatalf("unexpected error payload %q: %v", body, err)
	}
	return refused.Error.Code
}

func TestRoutesAreServedUnderTheKeyOfTheirProfile(t *testing.T) {
	srv, cfg := serving(t)
	srv.Register(telling{})
	web := httptest.NewServer(srv.handler("password"))
	defer web.Close()
	// The server generates and saves an API key for the active profile in its .env file.
	key := cfg.Getenv(serverconfig.APIKeyVariable)
	kept, _ := os.ReadFile(cfg.EnvPath())
	if len(key) != 64 || !strings.Contains(string(kept), serverconfig.APIKeyVariable+"=") || !strings.Contains(string(kept), key) {
		t.Fatalf("API key = %q, .env contents = %q", key, kept)
	}
	if info, err := os.Stat(cfg.EnvPath()); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf(".env permissions = %v, err = %v; want 0600", info, err)
	}
	// Open routes require no key; keyed routes require the profile API key.
	if status, body := ask(t, web.URL, "/health", ""); status != http.StatusOK || body != "ok" {
		t.Errorf("open route returned %d %q", status, body)
	}
	if status, body := ask(t, web.URL, "/v1/thing", key); status != http.StatusOK || body != "for default" {
		t.Errorf("keyed route returned %d %q", status, body)
	}
	for what, wrong := range map[string]string{"missing key": "", "wrong key": strings.Repeat("x", 64), "truncated key": key[:40]} {
		if status, body := ask(t, web.URL, "/v1/thing", wrong); status != http.StatusUnauthorized || code(t, body) != "invalid_api_key" {
			t.Errorf("%s returned %d %q", what, status, body)
		}
	}
	// Profile routes initialize and require that profile's own API key.
	if status, body := ask(t, web.URL, "/p/other/v1/thing", key); status != http.StatusUnauthorized || code(t, body) != "invalid_api_key" ||
		len(cfg.In("other").Getenv(serverconfig.APIKeyVariable)) != 64 {
		t.Errorf("first request to other profile returned %d %q", status, body)
	}
	if err := cfg.In("other").SaveEnv(serverconfig.APIKeyVariable, "short"); err != nil {
		t.Fatal(err)
	}
	if status, body := ask(t, web.URL, "/p/other/v1/thing", "short"); status != http.StatusUnauthorized || code(t, body) != "api_key_unset" {
		t.Errorf("short key returned %d %q", status, body)
	}
	own := strings.Repeat("o", 32)
	if err := cfg.In("other").SaveEnv(serverconfig.APIKeyVariable, own); err != nil {
		t.Fatal(err)
	}
	if status, body := ask(t, web.URL, "/p/other/v1/thing", own); status != http.StatusOK || body != "for other" {
		t.Errorf("other profile key returned %d %q", status, body)
	}
	if status, _ := ask(t, web.URL, "/p/other/v1/thing", key); status != http.StatusUnauthorized {
		t.Errorf("default key accepted for other profile: %d", status)
	}
	if status, _ := ask(t, web.URL, "/v1/thing", own); status != http.StatusUnauthorized {
		t.Errorf("other key accepted for default profile: %d", status)
	}
	if status, body := ask(t, web.URL, "/p/nobody/v1/thing", key); status != http.StatusNotFound || code(t, body) != "profile_not_found" {
		t.Errorf("missing profile returned %d %q", status, body)
	}
	// Connect services require the server password.
	response, err := http.Post(web.URL+"/icebath.app.v1.AppService/Anything", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized || !strings.HasPrefix(response.Header.Get("WWW-Authenticate"), "Basic") {
		t.Errorf("unauthenticated Connect request returned %d", response.StatusCode)
	}
}

func TestTheEnvironmentSuppliesTheKey(t *testing.T) {
	srv, cfg := serving(t)
	t.Setenv(serverconfig.APIKeyVariable, "a-key-from-the-environment")
	srv.Register(telling{})
	web := httptest.NewServer(srv.handler("password"))
	defer web.Close()
	// Environment-supplied keys are used without writing a .env file.
	if _, err := os.Stat(cfg.EnvPath()); !os.IsNotExist(err) {
		t.Errorf("unexpected .env file created when env key is set: %v", err)
	}
	if status, body := ask(t, web.URL, "/v1/thing", "a-key-from-the-environment"); status != http.StatusOK || body != "for default" {
		t.Errorf("env key returned %d %q", status, body)
	}
	// A server without HTTP routes does not generate an API key.
	bare, plain := serving(t)
	bare.handler("password")
	if plain.Getenv(serverconfig.APIKeyVariable) != "" {
		t.Error("server without HTTP routes generated an API key")
	}
}

// TestKeyedNamesTheClientByTheIdOfItsKey verifies that KeyID hashes the profile and key consistently and isolates profiles and rotations.
func TestKeyedNamesTheClientByTheIdOfItsKey(t *testing.T) {
	srv, cfg := serving(t)
	srv.Register(telling{})
	web := httptest.NewServer(srv.handler("password"))
	defer web.Close()
	key := cfg.Getenv(serverconfig.APIKeyVariable)
	sum := sha256.Sum256([]byte("default\x00" + key))
	status, first := ask(t, web.URL, "/v1/key", key)
	if status != http.StatusOK || first != hex.EncodeToString(sum[:16]) || strings.Contains(first, key) {
		t.Fatalf("KeyID returned %d %q", status, first)
	}
	if _, again := ask(t, web.URL, "/v1/key", key); again != first {
		t.Errorf("KeyID changed across requests: %q vs %q", first, again)
	}
	if err := cfg.In("other").SaveEnv(serverconfig.APIKeyVariable, key); err != nil {
		t.Fatal(err)
	}
	if status, other := ask(t, web.URL, "/p/other/v1/key", key); status != http.StatusOK || other == first || len(other) != 32 {
		t.Errorf("other profile KeyID = %d %q, want distinct from %q", status, other, first)
	}
	rotated := strings.Repeat("r", 32)
	if err := cfg.SaveEnv(serverconfig.APIKeyVariable, rotated); err != nil {
		t.Fatal(err)
	}
	if status, now := ask(t, web.URL, "/v1/key", rotated); status != http.StatusOK || now == first || len(now) != 32 {
		t.Errorf("rotated KeyID = %d %q, want distinct from %q", status, now, first)
	}
}

func TestTheAddressIsToldAsWritten(t *testing.T) {
	srv, cfg := serving(t)
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	at := taken.Addr().String()
	t.Setenv("ICEBATH_TEST_ADDRESS", at)
	if err := cfg.Set(serverconfig.Address, "${ICEBATH_TEST_ADDRESS}"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(serverconfig.Token, "hidden-test-password"); err != nil {
		t.Fatal(err)
	}
	// Listening failure reports the unexpanded Address setting rather than the resolved env value.
	err = srv.Serve(context.Background())
	if err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_ADDRESS}") || strings.Contains(err.Error(), at) ||
		!strings.Contains(err.Error(), "in use") {
		t.Fatalf("Serve error = %v; want unexpanded address and 'in use'", err)
	}
	// Startup output reports the unexpanded Address and /server hint without the password.
	told := fmt.Sprint(srv.told(taken.Addr()))
	if !strings.Contains(told, "${ICEBATH_TEST_ADDRESS}") || strings.Contains(told, at) || strings.Contains(told, "hidden-test-password") ||
		!strings.Contains(told, "/server") {
		t.Fatalf("told = %s", told)
	}
	// Literal addresses report the actual bound port.
	if err := cfg.Set(serverconfig.Address, "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	if told := fmt.Sprint(srv.told(taken.Addr())); !strings.Contains(told, at) || strings.Contains(told, "hidden-test-password") {
		t.Fatalf("told = %s", told)
	}
}

func TestYieldCarriesReplacementCapabilities(t *testing.T) {
	s := &Server{}
	h := &Hosted{s: s, yielded: make(chan struct{})}
	s.hosted.Store(h)
	if h.SuccessorOffers("sessions_only") {
		t.Fatal("a publication has no successor before yield")
	}
	h.yield([]string{"sessions_only"}, 0)
	<-h.Yielded()
	if s.Hosting() != nil || !h.SuccessorOffers("sessions_only") || h.SuccessorOffers("other") {
		t.Fatal("yield did not transfer control with the replacement's features")
	}
}
