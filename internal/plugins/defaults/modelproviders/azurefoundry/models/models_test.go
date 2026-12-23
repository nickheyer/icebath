package models

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	azurefoundryprovider "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/provider"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

func item(t *testing.T, raw string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestProjectDeploymentParsing(t *testing.T) {
	facts, ok := ProjectDeployment(item(t, `{"type": "ModelDeployment", "name": "deployment-a", "modelName": "model-a",
		"modelVersion": "2026-04-16", "modelPublisher": "Vendor A", "capabilities": {"chat_completion": "true", "responses": "true",
		"maxContextToken": "200000", "maxOutputToken": 32000, "embeddings": "false", "unknown_flag": "true"},
		"sku": {"name": "GlobalStandard", "capacity": 10, "family": "", "size": "", "tier": ""}}`))
	if !ok {
		t.Fatal("expected named deployment to parse")
	}
	if facts.ID != "deployment-a" || facts.Canonical != "model-a" || facts.Vendor != "Vendor A" {
		t.Errorf("unexpected deployment identity: %q / %q by %q", facts.ID, facts.Canonical, facts.Vendor)
	}
	if facts.Kind != "chat" || !slices.Equal(facts.APIs, []provider.APIMode{provider.ModeChatCompletions, provider.ModeCodexResponses}) {
		t.Errorf("unexpected kind and APIs: %q %v", facts.Kind, facts.APIs)
	}
	if facts.Window != 200000 || facts.MaxOutput != 32000 {
		t.Errorf("unexpected token limits: %d and %d", facts.Window, facts.MaxOutput)
	}
	if facts.Extra[azurefoundryprovider.SKUKey] != "GlobalStandard" || facts.Extra[azurefoundryprovider.VersionKey] != "2026-04-16" {
		t.Errorf("unexpected extra facts: %v", facts.Extra)
	}
	if _, ok := ProjectDeployment(item(t, `{"type": "ModelDeployment", "modelName": "model-a"}`)); ok {
		t.Error("unnamed deployment should not parse")
	}
	odd, ok := ProjectDeployment(item(t, `{"name": "deployment-c", "capabilities": ["chat"]}`))
	if !ok || odd.Kind != "" || len(odd.APIs) != 0 {
		t.Errorf("non-object capabilities produced unexpected facts: %+v", odd)
	}
}

func TestOpenAIDeploymentParsing(t *testing.T) {
	facts, ok := OpenAIDeployment(item(t, `{"object": "deployment", "id": "deployment-b", "model": "vendor/model-b", "status": "failed",
		"created_at": 1700000000, "scale_settings": {"scale_type": "standard"}}`))
	if !ok || facts.ID != "deployment-b" || facts.Canonical != "vendor/model-b" || !facts.Hidden {
		t.Fatalf("unexpected deployment facts: %+v, %v", facts, ok)
	}
	if facts.Extra[deployedKey] != time.Unix(1700000000, 0).UTC().Format(time.RFC3339) {
		t.Errorf("unexpected deployment timestamp: %v", facts.Extra[deployedKey])
	}
	ready, _ := OpenAIDeployment(item(t, `{"id": "deployment-a", "model": "model-a", "status": "succeeded"}`))
	if ready.Hidden {
		t.Error("succeeded deployment should not be hidden")
	}
}

func TestBaseModelParsing(t *testing.T) {
	now := time.Unix(1800000000, 0)
	old, ok := BaseModel(item(t, `{"id": "model-a", "created_at": 1600000000, "lifecycle_status": "generally-available",
		"capabilities": {"chat_completion": true, "completion": false, "embeddings": false, "fine_tune": false, "inference": true},
		"deprecation": {"inference": 1700000000}}`), now)
	if !ok || old.Kind != "chat" || !old.Deprecated || !slices.Equal(old.APIs, []provider.APIMode{provider.ModeChatCompletions}) {
		t.Errorf("unexpected deprecated model facts: %+v", old)
	}
	if !old.Released.Equal(time.Unix(1600000000, 0)) {
		t.Errorf("unexpected release date: %v", old.Released)
	}
	current, _ := BaseModel(item(t, `{"id": "vendor/model-b", "capabilities": {"embeddings": true}, "deprecation": {"inference": 1900000000}}`), now)
	if current.Kind != "embedding" || current.Deprecated {
		t.Errorf("unexpected active model facts: %+v", current)
	}
}

func TestProjectEndpointFromBaseURL(t *testing.T) {
	for base, want := range map[string]string{
		"https://resource-a.services.ai.azure.com/api/projects/project-a":           "https://resource-a.services.ai.azure.com/api/projects/project-a",
		"https://resource-a.services.ai.azure.com/api/projects/project-a/openai/v1": "https://resource-a.services.ai.azure.com/api/projects/project-a",
		"https://resource-a.services.ai.azure.com/openai/v1":                        "https://resource-a.services.ai.azure.com/api/projects/_project",
		"https://resource-a.openai.azure.com/openai/v1":                             "",
	} {
		if got := projectEndpoint(base); got != want {
			t.Errorf("projectEndpoint(%s) = %q, want %q", base, got, want)
		}
	}
}

func TestCredentialHeadersByAuthKind(t *testing.T) {
	keyed, _ := credential(provider.Route{APIKey: "key-a", Auth: provider.AuthAPIKey, KeyHeader: provider.KeyAPIKey})
	if keyed["Api-Key"] != "key-a" || keyed["Authorization"] != "" {
		t.Errorf("unexpected API key headers: %v", keyed)
	}
	token, _ := credential(provider.Route{APIKey: "token-a", Auth: provider.AuthOAuth})
	if token["Authorization"] != "Bearer token-a" {
		t.Errorf("unexpected Entra token headers: %v", token)
	}
	if _, ok := credential(provider.Route{}); ok {
		t.Error("unauthenticated route should not produce credential headers")
	}
}

// listRequest records an HTTP request received by a test deployment list server.
type listRequest struct {
	host, path, key, bearer string
}

// listing is a test HTTP server that serves configured deployment list pages and records requests.
type listing struct {
	server *httptest.Server
	mu     sync.Mutex
	pages  map[string]string
	took   []listRequest
}

// newListing starts a test server with no configured pages.
func newListing(t *testing.T) *listing {
	t.Helper()
	l := &listing{pages: map[string]string{}}
	l.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l.mu.Lock()
		l.took = append(l.took, listRequest{host: r.Host, path: r.URL.Path, key: r.Header.Get("api-key"), bearer: r.Header.Get("Authorization")})
		page, ok := l.pages[r.URL.Path]
		l.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, page)
	}))
	t.Cleanup(l.server.Close)
	return l
}

// serve configures the JSON body returned for path.
func (l *listing) serve(path, page string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pages[path] = page
}

// take returns and clears all recorded requests.
func (l *listing) take() []listRequest {
	l.mu.Lock()
	defer l.mu.Unlock()
	taken := l.took
	l.took = nil
	return taken
}

// TestPagedNextLinkOriginCheck verifies paged follows same-origin nextLinks and stops before cross-origin links.
func TestPagedNextLinkOriginCheck(t *testing.T) {
	cfg := config.New(t.TempDir())
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	env := &models.Env{Config: cfg}
	home, away := newListing(t), newListing(t)
	homeHost, awayHost := strings.TrimPrefix(home.server.URL, "http://"), strings.TrimPrefix(away.server.URL, "http://")
	_, port, err := net.SplitHostPort(homeHost)
	if err != nil {
		t.Fatal(err)
	}
	away.serve("/stray", `{"value": [{"name": "deployment-d"}]}`)
	home.serve("/stray", `{"value": [{"name": "deployment-d"}]}`)
	for _, route := range []provider.Route{{APIKey: "key-a", Auth: provider.AuthAPIKey}, {APIKey: "token-a", Auth: provider.AuthOAuth}} {
		headers, ok := credential(route)
		if !ok {
			t.Fatalf("expected credentials for route %+v", route)
		}
		for name, stray := range map[string]string{
			"different port":               away.server.URL + "/stray?$skiptoken=d",
			"different host on same port":  "http://[::ffff:127.0.0.1]:" + port + "/stray?$skiptoken=d",
			"protocol-relative other host": "//" + awayHost + "/stray?$skiptoken=d",
		} {
			home.serve("/deployments", `{"value": [{"name": "deployment-a"}], "nextLink": "`+home.server.URL+`/page-2?$skiptoken=b"}`)
			home.serve("/page-2", `{"value": [{"name": "deployment-b"}], "nextLink": "/page-3?$skiptoken=c"}`)
			home.serve("/page-3", `{"value": [{"name": "deployment-c"}], "nextLink": "`+stray+`"}`)
			rows := paged(context.Background(), env, home.server.URL+"/deployments?api-version=v1", headers, "value", ProjectDeployment)
			var ids []string
			for _, row := range rows {
				ids = append(ids, row.ID)
			}
			if !slices.Equal(ids, []string{"deployment-a", "deployment-b", "deployment-c"}) {
				t.Errorf("%s, %s: got deployments %v", route.Auth, name, ids)
			}
			if strayed := away.take(); len(strayed) != 0 {
				t.Errorf("%s, %s: cross-origin server received unexpected requests: %+v", route.Auth, name, strayed)
			}
			asked := home.take()
			if len(asked) != 3 {
				t.Fatalf("%s, %s: expected 3 requests to origin, got %+v", route.Auth, name, asked)
			}
			for i, hop := range asked {
				if hop.host != homeHost || hop.path == "/stray" || hop.key != headers["api-key"] || hop.bearer != headers["Authorization"] {
					t.Errorf("%s, %s: request %d mismatch: %+v", route.Auth, name, i, hop)
				}
			}
		}
	}
}
