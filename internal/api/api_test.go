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

	apiconfig "github.com/nickheyer/icebath/v2/internal/api/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// The API over the settings of a home of the test's own, served with every request let through as one that carried the key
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

// Asks the API and gives the status, the headers and the JSON that came back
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
			t.Fatalf("%s %s answered %q: %v", method, address, data, err)
		}
	}
	return response.StatusCode, response.Header, out
}

func TestWhatTheAPITellsOfItself(t *testing.T) {
	_, cfg, web := served(t)
	status, headers, told := call(t, http.MethodGet, web.URL+"/health", nil, nil)
	if status != http.StatusOK || told["status"] != "ok" || told["platform"] != "icebath-agent" || told["version"] == "" ||
		headers.Get("X-Content-Type-Options") != "nosniff" || headers.Get("Content-Security-Policy") == "" {
		t.Fatalf("health gave %d %v with %v", status, told, headers)
	}
	// The agent goes by the name every icebath has, by the name of a profile that is not the first, and by the name its settings give
	names := func(prefix string) []string {
		t.Helper()
		status, _, listed := call(t, http.MethodGet, web.URL+prefix+"/v1/models", nil, nil)
		if status != http.StatusOK || listed["object"] != "list" {
			t.Fatalf("models gave %d %v", status, listed)
		}
		var out []string
		for _, one := range listed["data"].([]any) {
			model := one.(map[string]any)
			parent, _ := model["parent"].(string)
			out = append(out, model["id"].(string)+" root "+model["root"].(string)+" of "+parent)
			if model["object"] != "model" || model["owned_by"] != "icebath" {
				t.Errorf("a model is told as %v", model)
			}
		}
		return out
	}
	if got := names(""); len(got) != 1 || got[0] != "icebath-agent root icebath-agent of " {
		t.Errorf("the first profile lists %q", got)
	}
	if got := names("/p/work"); len(got) != 1 || got[0] != "work root work of " {
		t.Errorf("another profile lists %q", got)
	}
	if err := cfg.Set(apiconfig.ModelName, "helper"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(apiconfig.ModelRoutes, map[string]any{"fast": map[string]any{"provider": "openai", "model": "gpt-small"},
		"deep": map[string]any{"model": ""}}); err != nil {
		t.Fatal(err)
	}
	if got := names(""); len(got) != 3 || got[0] != "helper root helper of " || got[1] != "deep root deep of helper" ||
		got[2] != "fast root gpt-small of helper" {
		t.Errorf("a profile with names of its own lists %q", got)
	}
	status, _, told = call(t, http.MethodGet, web.URL+"/v1/capabilities", nil, nil)
	endpoints, _ := told["endpoints"].(map[string]any)
	if status != http.StatusOK || told["model"] != "helper" || told["profile"] != "default" || endpoints["models"] == nil {
		t.Errorf("capabilities gave %d %v", status, told)
	}
	// A profile that is not there is not found, and one that answers no programs says how to have it answer
	if status, _, told := call(t, http.MethodGet, web.URL+"/p/nobody/v1/models", nil, nil); status != http.StatusNotFound ||
		told["error"].(map[string]any)["code"] != "profile_not_found" {
		t.Errorf("a profile that is not there gave %d %v", status, told)
	}
	if err := cfg.In("work").Set(apiconfig.Enabled, false); err != nil {
		t.Fatal(err)
	}
	if status, _, told := call(t, http.MethodGet, web.URL+"/p/work/v1/models", nil, nil); status != http.StatusNotFound ||
		told["error"].(map[string]any)["code"] != "api_disabled" {
		t.Errorf("a profile that answers no programs gave %d %v", status, told)
	}
	if status, _, _ := call(t, http.MethodGet, web.URL+"/v1/models", nil, nil); status != http.StatusOK {
		t.Errorf("turning one profile off turned another off: %d", status)
	}
}

func TestPagesOfAllowedWebsitesMayCall(t *testing.T) {
	_, cfg, web := served(t)
	asked := map[string]string{"Origin": "https://app.example.com"}
	// No website may call until the profile names some
	if _, headers, _ := call(t, http.MethodGet, web.URL+"/v1/models", nil, asked); headers.Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("a website nobody allowed was let in: %v", headers)
	}
	if err := cfg.Set(apiconfig.CORSOrigins, []string{"https://app.example.com"}); err != nil {
		t.Fatal(err)
	}
	status, headers, _ := call(t, http.MethodOptions, web.URL+"/v1/chat/completions", nil, asked)
	if status != http.StatusNoContent || headers.Get("Access-Control-Allow-Origin") != "https://app.example.com" || headers.Get("Vary") != "Origin" ||
		!strings.Contains(headers.Get("Access-Control-Allow-Headers"), "Authorization") || !strings.Contains(headers.Get("Access-Control-Allow-Methods"), "PATCH") {
		t.Errorf("a page asking whether it may call got %d %v", status, headers)
	}
	if _, headers, _ := call(t, http.MethodGet, web.URL+"/v1/models", nil, map[string]string{"Origin": "https://other.example.com"}); headers.Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("another website was let in: %v", headers)
	}
	if err := cfg.Set(apiconfig.CORSOrigins, []string{"*"}); err != nil {
		t.Fatal(err)
	}
	if _, headers, _ := call(t, http.MethodGet, web.URL+"/v1/models", nil, map[string]string{"Origin": "https://other.example.com"}); headers.Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("the * origin did not allow another website: %v", headers)
	}
}
