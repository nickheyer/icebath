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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	azurefoundryprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/provider"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

func item(t *testing.T, raw string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestAProjectDeploymentStatesItsModelAndAbilities(t *testing.T) {
	facts, ok := ProjectDeployment(item(t, `{"type": "ModelDeployment", "name": "deployment-a", "modelName": "model-a",
		"modelVersion": "2026-04-16", "modelPublisher": "Vendor A", "capabilities": {"chat_completion": "true", "responses": "true",
		"maxContextToken": "200000", "maxOutputToken": 32000, "embeddings": "false", "unknown_flag": "true"},
		"sku": {"name": "GlobalStandard", "capacity": 10, "family": "", "size": "", "tier": ""}}`))
	if !ok {
		t.Fatal("a deployment with a name was not read")
	}
	if facts.ID != "deployment-a" || facts.Canonical != "model-a" || facts.Vendor != "Vendor A" {
		t.Errorf("the deployment reads as %q of %q by %q", facts.ID, facts.Canonical, facts.Vendor)
	}
	if facts.Kind != "chat" || !slices.Equal(facts.APIs, []provider.APIMode{provider.ModeChatCompletions, provider.ModeCodexResponses}) {
		t.Errorf("the deployment's kind and APIs are %q %v", facts.Kind, facts.APIs)
	}
	if facts.Window != 200000 || facts.MaxOutput != 32000 {
		t.Errorf("the deployment's sizes are %d and %d", facts.Window, facts.MaxOutput)
	}
	if facts.Extra[azurefoundryprovider.SKUKey] != "GlobalStandard" || facts.Extra[azurefoundryprovider.VersionKey] != "2026-04-16" {
		t.Errorf("the deployment's extra facts are %v", facts.Extra)
	}
	if _, ok := ProjectDeployment(item(t, `{"type": "ModelDeployment", "modelName": "model-a"}`)); ok {
		t.Error("a deployment without a name was read")
	}
	odd, ok := ProjectDeployment(item(t, `{"name": "deployment-c", "capabilities": ["chat"]}`))
	if !ok || odd.Kind != "" || len(odd.APIs) != 0 {
		t.Errorf("unknown capabilities gave facts: %+v", odd)
	}
}

func TestAnOpenAIDeploymentStatesItsModelAndStatus(t *testing.T) {
	facts, ok := OpenAIDeployment(item(t, `{"object": "deployment", "id": "deployment-b", "model": "vendor/model-b", "status": "failed",
		"created_at": 1700000000, "scale_settings": {"scale_type": "standard"}}`))
	if !ok || facts.ID != "deployment-b" || facts.Canonical != "vendor/model-b" || !facts.Hidden {
		t.Fatalf("the deployment reads as %+v, %v", facts, ok)
	}
	if facts.Extra[deployedKey] != time.Unix(1700000000, 0).UTC().Format(time.RFC3339) {
		t.Errorf("the deployment was made at %v", facts.Extra[deployedKey])
	}
	ready, _ := OpenAIDeployment(item(t, `{"id": "deployment-a", "model": "model-a", "status": "succeeded"}`))
	if ready.Hidden {
		t.Error("a deployment that succeeded is hidden")
	}
}

func TestABaseModelStatesItsKindAndDeprecation(t *testing.T) {
	now := time.Unix(1800000000, 0)
	old, ok := BaseModel(item(t, `{"id": "model-a", "created_at": 1600000000, "lifecycle_status": "generally-available",
		"capabilities": {"chat_completion": true, "completion": false, "embeddings": false, "fine_tune": false, "inference": true},
		"deprecation": {"inference": 1700000000}}`), now)
	if !ok || old.Kind != "chat" || !old.Deprecated || !slices.Equal(old.APIs, []provider.APIMode{provider.ModeChatCompletions}) {
		t.Errorf("a model past its inference end reads as %+v", old)
	}
	if !old.Released.Equal(time.Unix(1600000000, 0)) {
		t.Errorf("the model was released %v", old.Released)
	}
	current, _ := BaseModel(item(t, `{"id": "vendor/model-b", "capabilities": {"embeddings": true}, "deprecation": {"inference": 1900000000}}`), now)
	if current.Kind != "embedding" || current.Deprecated {
		t.Errorf("a model before its inference end reads as %+v", current)
	}
}

func TestTheProjectEndpointComesFromTheBaseURL(t *testing.T) {
	for base, want := range map[string]string{
		"https://resource-a.services.ai.azure.com/api/projects/project-a":           "https://resource-a.services.ai.azure.com/api/projects/project-a",
		"https://resource-a.services.ai.azure.com/api/projects/project-a/openai/v1": "https://resource-a.services.ai.azure.com/api/projects/project-a",
		"https://resource-a.services.ai.azure.com/openai/v1":                        "https://resource-a.services.ai.azure.com/api/projects/_project",
		"https://resource-a.openai.azure.com/openai/v1":                             "",
	} {
		if got := projectEndpoint(base); got != want {
			t.Errorf("%s gives the project endpoint %q, want %q", base, got, want)
		}
	}
}

func TestTheCredentialGoesInTheHeaderItsKindTakes(t *testing.T) {
	keyed, _ := credential(provider.Route{APIKey: "key-a", Auth: provider.AuthAPIKey, KeyHeader: provider.KeyAPIKey})
	if keyed["Api-Key"] != "key-a" || keyed["Authorization"] != "" {
		t.Errorf("an API key is sent as %v", keyed)
	}
	token, _ := credential(provider.Route{APIKey: "token-a", Auth: provider.AuthOAuth})
	if token["Authorization"] != "Bearer token-a" {
		t.Errorf("an Entra token is sent as %v", token)
	}
	if _, ok := credential(provider.Route{}); ok {
		t.Error("a route without a credential lists deployments")
	}
}

// listRequest is one request that a loopback deployment list took: the host it was sent to, its path and its two credential headers
type listRequest struct {
	host, path, key, bearer string
}

// listing is a loopback deployment list. It records every request and answers a path it serves with the page for that path, and every
// other path with 404
type listing struct {
	server *httptest.Server
	mu     sync.Mutex
	pages  map[string]string
	took   []listRequest
}

// newListing starts a listing that serves no page yet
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

// serve sets the page that the listing answers for the path
func (l *listing) serve(path, page string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pages[path] = page
}

// take returns the requests that the listing took and forgets them
func (l *listing) take() []listRequest {
	l.mu.Lock()
	defer l.mu.Unlock()
	taken := l.took
	l.took = nil
	return taken
}

// TestNextLinksGetTheCredentialOnlyOnTheFirstOrigin checks that paged follows an absolute and a relative nextLink on the origin of the
// first address with the route's credential, and that a nextLink on another port, on another host with the same port, or written
// without a scheme for another host gets no request, so the key or the Entra token never leaves the first origin
func TestNextLinksGetTheCredentialOnlyOnTheFirstOrigin(t *testing.T) {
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
			t.Fatalf("the route %+v has no credential", route)
		}
		for name, stray := range map[string]string{
			"another port":                  away.server.URL + "/stray?$skiptoken=d",
			"another host on the same port": "http://[::ffff:127.0.0.1]:" + port + "/stray?$skiptoken=d",
			"another host without a scheme": "//" + awayHost + "/stray?$skiptoken=d",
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
				t.Errorf("%s, %s: the list read %v", route.Auth, name, ids)
			}
			if strayed := away.take(); len(strayed) != 0 {
				t.Errorf("%s, %s: the server on the other port took %+v", route.Auth, name, strayed)
			}
			asked := home.take()
			if len(asked) != 3 {
				t.Fatalf("%s, %s: the first server took %+v", route.Auth, name, asked)
			}
			for i, hop := range asked {
				if hop.host != homeHost || hop.path == "/stray" || hop.key != headers["api-key"] || hop.bearer != headers["Authorization"] {
					t.Errorf("%s, %s: request %d went as %+v", route.Auth, name, i, hop)
				}
			}
		}
	}
}
