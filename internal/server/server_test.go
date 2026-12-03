package server

import (
	"context"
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

// Routes that tell which profile each request reached them for, one of them open to anyone
type telling struct{}

func (telling) Mount(*connect.Server) {}

func (telling) Routes(mux *http.ServeMux, keyed func(http.Handler) http.Handler) {
	tell := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "for "+Routed(r.Context()).Profile()) })
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "well") })
	mux.Handle("GET /v1/thing", keyed(tell))
	mux.Handle("GET /p/{profile}/v1/thing", keyed(tell))
}

// A server over the settings of a home of the test's own, with the profiles default and other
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

// Asks the server for the path with the key, and gives the status and what came back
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

// The code of a refusal in the shape an OpenAI client reads
func code(t *testing.T, body string) string {
	t.Helper()
	var refused struct {
		Error struct {
			Message, Type, Code string
		}
	}
	if err := json.Unmarshal([]byte(body), &refused); err != nil || refused.Error.Message == "" || refused.Error.Type != "invalid_request_error" {
		t.Fatalf("a refusal reads %q: %v", body, err)
	}
	return refused.Error.Code
}

func TestRoutesAreServedUnderTheKeyOfTheirProfile(t *testing.T) {
	srv, cfg := serving(t)
	srv.Register(telling{})
	web := httptest.NewServer(srv.handler("password"))
	defer web.Close()
	// The server made a key for the profile it runs on and keeps it in the profile's .env
	key := cfg.Getenv(serverconfig.APIKeyVariable)
	kept, _ := os.ReadFile(cfg.EnvPath())
	if len(key) != 64 || !strings.Contains(string(kept), serverconfig.APIKeyVariable+"=") || !strings.Contains(string(kept), key) {
		t.Fatalf("the key %q is kept as %q", key, kept)
	}
	if info, err := os.Stat(cfg.EnvPath()); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the .env that holds the key is open to others: %v, %v", info, err)
	}
	// A route that asks for no key answers anyone, and one that asks for it answers the key alone
	if status, body := ask(t, web.URL, "/health", ""); status != http.StatusOK || body != "well" {
		t.Errorf("the open route gave %d %q", status, body)
	}
	if status, body := ask(t, web.URL, "/v1/thing", key); status != http.StatusOK || body != "for default" {
		t.Errorf("the key gave %d %q", status, body)
	}
	for what, wrong := range map[string]string{"no key": "", "another key": strings.Repeat("x", 64), "the start of the key": key[:40]} {
		if status, body := ask(t, web.URL, "/v1/thing", wrong); status != http.StatusUnauthorized || code(t, body) != "invalid_api_key" {
			t.Errorf("%s gave %d %q", what, status, body)
		}
	}
	// A profile named in the path is reached with its own key, made the first time the API is asked for it, never with the key of another
	// profile
	if status, body := ask(t, web.URL, "/p/other/v1/thing", key); status != http.StatusUnauthorized || code(t, body) != "invalid_api_key" ||
		len(cfg.In("other").Getenv(serverconfig.APIKeyVariable)) != 64 {
		t.Errorf("a profile asked for the first time gave %d %q", status, body)
	}
	if err := cfg.In("other").SaveEnv(serverconfig.APIKeyVariable, "short"); err != nil {
		t.Fatal(err)
	}
	if status, body := ask(t, web.URL, "/p/other/v1/thing", "short"); status != http.StatusUnauthorized || code(t, body) != "api_key_unset" {
		t.Errorf("a key too short to guard anything gave %d %q", status, body)
	}
	own := strings.Repeat("o", 32)
	if err := cfg.In("other").SaveEnv(serverconfig.APIKeyVariable, own); err != nil {
		t.Fatal(err)
	}
	if status, body := ask(t, web.URL, "/p/other/v1/thing", own); status != http.StatusOK || body != "for other" {
		t.Errorf("the key of the other profile gave %d %q", status, body)
	}
	if status, _ := ask(t, web.URL, "/p/other/v1/thing", key); status != http.StatusUnauthorized {
		t.Errorf("the key of one profile reached another: %d", status)
	}
	if status, _ := ask(t, web.URL, "/v1/thing", own); status != http.StatusUnauthorized {
		t.Errorf("the key of the other profile reached the one the server runs on: %d", status)
	}
	if status, body := ask(t, web.URL, "/p/nobody/v1/thing", key); status != http.StatusNotFound || code(t, body) != "profile_not_found" {
		t.Errorf("a profile that is not there gave %d %q", status, body)
	}
	// Everything else is the services, which ask for the password of the server
	response, err := http.Post(web.URL+"/icebath.app.v1.AppService/Anything", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized || !strings.HasPrefix(response.Header.Get("WWW-Authenticate"), "Basic") {
		t.Errorf("a service asked for without the password gave %d", response.StatusCode)
	}
}

func TestTheEnvironmentSuppliesTheKey(t *testing.T) {
	srv, cfg := serving(t)
	t.Setenv(serverconfig.APIKeyVariable, "a-key-from-the-environment")
	srv.Register(telling{})
	web := httptest.NewServer(srv.handler("password"))
	defer web.Close()
	// A key the environment supplies is the key, and none is made or kept
	if _, err := os.Stat(cfg.EnvPath()); !os.IsNotExist(err) {
		t.Errorf("a key was kept though the environment supplies one: %v", err)
	}
	if status, body := ask(t, web.URL, "/v1/thing", "a-key-from-the-environment"); status != http.StatusOK || body != "for default" {
		t.Errorf("the key of the environment gave %d %q", status, body)
	}
	// A server with no routes keeps no key
	bare, plain := serving(t)
	bare.handler("password")
	if plain.Getenv(serverconfig.APIKeyVariable) != "" {
		t.Error("a server that serves no routes made a key")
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
	if err := cfg.Set(serverconfig.Token, "a-password-never-told"); err != nil {
		t.Fatal(err)
	}
	// The server listens at the address the variable names, and an address in use is said as it is written, never as the variable's value
	err = srv.Serve(context.Background())
	if err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_ADDRESS}") || strings.Contains(err.Error(), at) ||
		!strings.Contains(err.Error(), "in use") {
		t.Fatalf("serving at an address in use says %v", err)
	}
	// The log says the address as it is written and where the password is found, never the password
	told := fmt.Sprint(srv.told(taken.Addr()))
	if !strings.Contains(told, "${ICEBATH_TEST_ADDRESS}") || strings.Contains(told, at) || strings.Contains(told, "a-password-never-told") ||
		!strings.Contains(told, "/server") {
		t.Fatalf("the log says %s", told)
	}
	// An address written as it is is said as the server listens at it, the port it was given in place of 0
	if err := cfg.Set(serverconfig.Address, "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	if told := fmt.Sprint(srv.told(taken.Addr())); !strings.Contains(told, at) || strings.Contains(told, "a-password-never-told") {
		t.Fatalf("the log says %s", told)
	}
}
