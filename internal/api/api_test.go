package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	apiconfig "github.com/lotekrelay/icebath/v2/internal/api/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// served starts a test HTTP API server using a temporary profile directory and pass-through auth.
func served(t *testing.T) (*API, *config.Config, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	a := New(cfg, nil, nil, &provider.New(cfg).Registry, nil, nil, nil, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, profile := range []string{"default", "work"} {
		if err := os.MkdirAll(cfg.ProfileDir(profile), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	a.Mount(mux, func(next http.Handler) http.Handler { return next })
	web := httptest.NewServer(mux)
	t.Cleanup(func() {
		web.Close()
		cfg.Close()
	})
	return a, cfg, web
}

// call sends a JSON request to the test API server and returns status, headers, and decoded body.
func call(t *testing.T, method, address string, body any, headers map[string]string) (int, http.Header, map[string]any) {
	t.Helper()
	var sent io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		sent = strings.NewReader(string(data))
	}
	request, err := http.NewRequest(method, address, sent)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(response.Body)
	var out map[string]any
	if len(data) > 0 {
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatalf("%s %s returned invalid JSON %q: %v", method, address, data, err)
		}
	}
	return response.StatusCode, response.Header, out
}

func TestWhatTheAPITellsOfItself(t *testing.T) {
	_, cfg, web := served(t)
	status, headers, told := call(t, http.MethodGet, web.URL+"/health", nil, nil)
	if status != http.StatusOK || told["status"] != "ok" || told["platform"] != "icebath-agent" || told["version"] == "" ||
		headers.Get("X-Content-Type-Options") != "nosniff" || headers.Get("Content-Security-Policy") == "" {
		t.Fatalf("health returned %d %v with %v", status, told, headers)
	}
	// Verify default, profile-derived, and explicitly configured model names.
	names := func(prefix string) []string {
		t.Helper()
		status, _, listed := call(t, http.MethodGet, web.URL+prefix+"/v1/models", nil, nil)
		if status != http.StatusOK || listed["object"] != "list" {
			t.Fatalf("models returned %d %v", status, listed)
		}
		var out []string
		for _, one := range listed["data"].([]any) {
			model := one.(map[string]any)
			parent, _ := model["parent"].(string)
			out = append(out, model["id"].(string)+" root="+model["root"].(string)+" parent="+parent)
			if model["object"] != "model" || model["owned_by"] != "icebath" {
				t.Errorf("unexpected model entry: %v", model)
			}
		}
		return out
	}
	if got := names(""); len(got) != 1 || got[0] != "icebath-agent root=icebath-agent parent=" {
		t.Errorf("default profile models = %q", got)
	}
	if got := names("/p/work"); len(got) != 1 || got[0] != "work root=work parent=" {
		t.Errorf("work profile models = %q", got)
	}
	if err := cfg.Set(apiconfig.ModelName, "helper"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(apiconfig.ModelRoutes, map[string]any{"fast": map[string]any{"provider": "openai", "model": "model-a"},
		"deep": map[string]any{"model": ""}}); err != nil {
		t.Fatal(err)
	}
	if got := names(""); len(got) != 3 || got[0] != "helper root=helper parent=" || got[1] != "deep root=deep parent=helper" ||
		got[2] != "fast root=model-a parent=helper" {
		t.Errorf("configured profile models = %q", got)
	}
	status, _, told = call(t, http.MethodGet, web.URL+"/v1/capabilities", nil, nil)
	endpoints, _ := told["endpoints"].(map[string]any)
	if status != http.StatusOK || told["model"] != "helper" || told["profile"] != "default" || endpoints["models"] == nil {
		t.Errorf("capabilities returned %d %v", status, told)
	}
	// Missing profiles return 404 profile_not_found, and disabled profiles return 404 api_disabled.
	if status, _, told := call(t, http.MethodGet, web.URL+"/p/nobody/v1/models", nil, nil); status != http.StatusNotFound ||
		told["error"].(map[string]any)["code"] != "profile_not_found" {
		t.Errorf("missing profile returned %d %v", status, told)
	}
	if err := cfg.In("work").Set(apiconfig.Enabled, false); err != nil {
		t.Fatal(err)
	}
	if status, _, told := call(t, http.MethodGet, web.URL+"/p/work/v1/models", nil, nil); status != http.StatusNotFound ||
		told["error"].(map[string]any)["code"] != "api_disabled" {
		t.Errorf("disabled profile returned %d %v", status, told)
	}
	if status, _, _ := call(t, http.MethodGet, web.URL+"/v1/models", nil, nil); status != http.StatusOK {
		t.Errorf("disabling work profile affected default profile: %d", status)
	}
}

func TestPagesOfAllowedWebsitesMayCall(t *testing.T) {
	_, cfg, web := served(t)
	asked := map[string]string{"Origin": "https://app.example.com"}
	// Disallow CORS origins until explicitly configured.
	if _, headers, _ := call(t, http.MethodGet, web.URL+"/v1/models", nil, asked); headers.Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("unconfigured origin was allowed: %v", headers)
	}
	if err := cfg.Set(apiconfig.CORSOrigins, []string{"https://app.example.com"}); err != nil {
		t.Fatal(err)
	}
	status, headers, _ := call(t, http.MethodOptions, web.URL+"/v1/chat/completions", nil, asked)
	if status != http.StatusNoContent || headers.Get("Access-Control-Allow-Origin") != "https://app.example.com" || headers.Get("Vary") != "Origin" ||
		!strings.Contains(headers.Get("Access-Control-Allow-Headers"), "Authorization") || !strings.Contains(headers.Get("Access-Control-Allow-Methods"), "PATCH") {
		t.Errorf("CORS preflight returned %d %v", status, headers)
	}
	if _, headers, _ := call(t, http.MethodGet, web.URL+"/v1/models", nil, map[string]string{"Origin": "https://other.example.com"}); headers.Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("unlisted origin was allowed: %v", headers)
	}
	if err := cfg.Set(apiconfig.CORSOrigins, []string{"*"}); err != nil {
		t.Fatal(err)
	}
	if _, headers, _ := call(t, http.MethodGet, web.URL+"/v1/models", nil, map[string]string{"Origin": "https://other.example.com"}); headers.Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("wildcard origin did not allow origin: %v", headers)
	}
}
