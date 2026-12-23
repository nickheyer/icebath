package tools

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	mcpconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
)

// toolServer serves MCP over Streamable HTTP at a test address, through icebath's own MCP server side, with the tools named. With a
// token, it answers 401 to every request that does not send it as a bearer token.
func toolServer(t *testing.T, token string, names ...string) string {
	t.Helper()
	var serving mcp.Serving
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token != "" && r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		serving.Serve(w, r, "test", func() (*mcp.Server, error) {
			return &mcp.Server{Name: "stub", Version: "1", Tools: func(context.Context) ([]mcp.ServerTool, error) {
				tools := make([]mcp.ServerTool, len(names))
				for i, name := range names {
					tools[i] = mcp.ServerTool{Name: name, Description: "Tool " + name + ".", InputSchema: map[string]any{"type": "object"},
						Handler: func(context.Context, map[string]any) (string, error) { return name, nil }}
				}
				return tools, nil
			}}, nil
		})
	}))
	t.Cleanup(web.Close)
	t.Cleanup(serving.Close)
	return web.URL + "/mcp"
}

// listing is a catalog with one entry that runs a command and asks for a secret key and a region.
type listing struct{ command string }

func (l listing) Catalog(*config.Config) []mcp.Entry {
	return []mcp.Entry{{Name: "notes", Description: "Notes.", Launch: mcp.Launch{Type: "stdio", Command: l.command,
		Env: map[string]string{"NOTES_KEY": "${NOTES_KEY}", "NOTES_REGION": "${NOTES_REGION}"}},
		Auth: mcp.Auth{Type: "api_key", Env: []mcp.EnvSpec{{Name: "NOTES_KEY", Required: true, Secret: true},
			{Name: "NOTES_REGION", Required: true}}}}}
}

// cataloged initializes a test Servers whose catalog holds the notes entry run by command, as managed does.
func cataloged(t *testing.T, command string) (*Servers, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("NOTES_KEY", "")
	t.Setenv("NOTES_REGION", "")
	cfg := config.New(dir)
	toolsconfig.Register(cfg, func() []config.Option { return nil }, nil, nil)
	mcpconfig.Register(cfg)
	catalog := &mcp.Registry{}
	catalog.Register(listing{command: command})
	m := newServers(cfg, catalog, Helpers{}, nil)
	t.Cleanup(func() { m.Close() })
	cfg.Register(sections{m: m})
	guard(cfg, m)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	return m, cfg
}

// TestAddAsksForATokenAndSavesIt verifies that adding an address that refuses requests without a token is refused with the class that
// asks for one, saving nothing, and that adding it again with the token saves the token as the server's key, sends it as a bearer
// header, and turns the server on with the tools it offers.
func TestAddAsksForATokenAndSavesIt(t *testing.T) {
	m, cfg, _ := managed(t, "")
	url := toolServer(t, "secret-token", "search", "fetch")
	refused := m.Add(t.Context(), cfg, Adding{Name: "web", URL: url, ConnectTimeout: 10 * time.Second}, nil)
	if refused.Added || refused.Class != "auth_required" || refused.Error == "" || m.Stored(cfg, "web") != nil {
		t.Fatalf("Add without a token = %+v, want auth_required and nothing saved", refused)
	}
	added := m.Add(t.Context(), cfg, Adding{Name: "web", URL: url, Token: "Bearer secret-token", ConnectTimeout: 10 * time.Second}, nil)
	if !added.Added || !added.Enabled || added.Tools != 2 {
		t.Fatalf("Add with a token = %+v, want added and on with 2 tools", added)
	}
	stored := m.Stored(cfg, "web")
	if stored[mcpconfig.URL] != url || !reflect.DeepEqual(table(stored[mcpconfig.Headers]), BearerHeaders("web")) {
		t.Errorf("stored server = %v, want its address and the bearer header", stored)
	}
	if got := m.Value(cfg, mcp.KeyEnv("web")); got != "secret-token" {
		t.Errorf("saved key = %q, want the token without Bearer", got)
	}
	if again := m.Add(t.Context(), cfg, Adding{Name: "web", URL: url}, nil); again.Added || again.Error == "" {
		t.Errorf("adding a name that exists without replace = %+v, want it refused", again)
	}
}

// TestAddFromTheCatalogSavesItsSecretValues verifies that a catalog entry with required values missing is answered with the values it
// needs, and that installing it with them saves the secret one with the profile's values, writes the other into the settings, and
// keeps the secret referenced, never written out.
func TestAddFromTheCatalogSavesItsSecretValues(t *testing.T) {
	m, cfg := cataloged(t, "notes-server")
	needs := m.Add(t.Context(), cfg, Adding{Entry: "notes"}, nil)
	var missing []string
	for _, spec := range needs.Missing {
		missing = append(missing, spec.Name)
	}
	if needs.Added || needs.Class != "values_required" || !slices.Equal(missing, []string{"NOTES_KEY", "NOTES_REGION"}) {
		t.Fatalf("Add without its values = %+v, want values_required naming both", needs)
	}
	added := m.Add(t.Context(), cfg, Adding{Entry: "notes", Values: map[string]string{"NOTES_KEY": "key-123", "NOTES_REGION": "eu"}}, nil)
	if !added.Added || added.Name != "notes" {
		t.Fatalf("Add with its values = %+v, want it added", added)
	}
	if got := m.Value(cfg, "NOTES_KEY"); got != "key-123" {
		t.Errorf("saved NOTES_KEY = %q, want key-123", got)
	}
	env := table(m.Stored(cfg, "notes")[mcpconfig.Env])
	if env["NOTES_KEY"] != "${NOTES_KEY}" || env["NOTES_REGION"] != "eu" {
		t.Errorf("stored variables = %v, want the key referenced and the region written", env)
	}
}

// TestAddUndoesItsValuesWhenTheServerIsRefused verifies the rollback: an entry whose settings are refused after its secret value was
// saved leaves no server and no value behind.
func TestAddUndoesItsValuesWhenTheServerIsRefused(t *testing.T) {
	m, cfg := cataloged(t, "")
	failed := m.Add(t.Context(), cfg, Adding{Entry: "notes", Values: map[string]string{"NOTES_KEY": "key-123", "NOTES_REGION": "eu"}}, nil)
	if failed.Added || failed.Error == "" {
		t.Fatalf("Add of an entry with no command = %+v, want it refused", failed)
	}
	if got := m.Value(cfg, "NOTES_KEY"); got != "" {
		t.Errorf("NOTES_KEY = %q after the add was undone, want it cleared", got)
	}
	if stored := m.Stored(cfg, "notes"); stored != nil {
		t.Errorf("stored server = %v after the add was undone, want none", stored)
	}
}

// TestSetToolsRewritesTheFilterTheServersWay verifies keepGlobs in include and exclude mode, that a glob covering only tools that stay on
// its side survives, and SetTools against a running server: turning a tool off in include mode keeps include mode and names the tools.
func TestSetToolsRewritesTheFilterTheServersWay(t *testing.T) {
	for _, c := range []struct {
		filter, named, others, want []string
	}{
		{[]string{"b_*"}, []string{"b_read"}, []string{"a", "b_write"}, []string{"b_read"}},
		{[]string{"b_*"}, []string{"b_write"}, []string{"a", "b_read"}, []string{"b_write"}},
		{[]string{"b_*"}, []string{"a", "b_read", "b_write"}, []string{"c"}, []string{"b_*", "a"}},
		{nil, []string{"a"}, []string{"b"}, []string{"a"}},
	} {
		if got := keepGlobs(c.filter, c.named, c.others); !slices.Equal(got, c.want) {
			t.Errorf("keepGlobs(%v, %v, %v) = %v, want %v", c.filter, c.named, c.others, got, c.want)
		}
	}
	url := toolServer(t, "", "a", "b_read", "b_write")
	m, cfg, _ := managed(t, "tools:\n  mcp:\n    servers:\n      kit:\n        url: "+url+"\n        skip_preflight: true\n"+
		"        tools:\n          include:\n            - b_*\n")
	listed, err := m.SetTools(t.Context(), cfg, "kit", map[string]bool{"b_write": false})
	if err != nil {
		t.Fatal(err)
	}
	var on []string
	for _, tool := range listed {
		if tool.On {
			on = append(on, tool.Name)
		}
	}
	if !slices.Equal(on, []string{"b_read"}) {
		t.Errorf("tools on after SetTools = %v, want b_read", on)
	}
	filter := table(m.Stored(cfg, "kit")[mcpconfig.Filter])
	if include := stringList(filter[mcpconfig.Include]); !slices.Equal(include, []string{"b_read"}) || filter[mcpconfig.Exclude] != nil {
		t.Errorf("filter = %v, want include b_read", filter)
	}
	if _, err := m.SetTools(t.Context(), cfg, "kit", map[string]bool{"nothing": true}); err == nil {
		t.Error("SetTools of a tool the server does not offer succeeded, want it refused")
	}
}

// TestReconnectDropsTheFieldsOfTheOtherWay verifies that moving a local server to an address drops its command, arguments, variables
// and folder, that moving a remote server to a command drops its address, headers and sign-in settings, and that the fields both ways
// use stay.
func TestReconnectDropsTheFieldsOfTheOtherWay(t *testing.T) {
	m, cfg, _ := managed(t, servers)
	if issues, err := m.Reconnect(cfg, "one", Reconnecting{Way: ByAddress, URL: "https://tools.example.test/mcp"}); err != nil || len(issues) > 0 {
		t.Fatalf("Reconnect to an address = %v, %v", issues, err)
	}
	one := m.Stored(cfg, "one")
	for _, gone := range []string{mcpconfig.Command, mcpconfig.Args, mcpconfig.Env, "cwd"} {
		if one[gone] != nil {
			t.Errorf("%s = %v after moving to an address, want it dropped", gone, one[gone])
		}
	}
	if one[mcpconfig.URL] != "https://tools.example.test/mcp" || one["trust"] != "full" || table(one[mcpconfig.Filter]) == nil {
		t.Errorf("server after moving to an address = %v, want the address, its trust and its tool filter", one)
	}
	if issues, err := m.Reconnect(cfg, "two", Reconnecting{Way: ByCommand, Command: "serve-two", Args: []string{"--quiet"}}); err != nil ||
		len(issues) > 0 {
		t.Fatalf("Reconnect to a command = %v, %v", issues, err)
	}
	two := m.Stored(cfg, "two")
	for _, gone := range []string{mcpconfig.URL, mcpconfig.Headers, mcpconfig.OAuth, "client_key_passphrase"} {
		if two[gone] != nil {
			t.Errorf("%s = %v after moving to a command, want it dropped", gone, two[gone])
		}
	}
	if two[mcpconfig.Command] != "serve-two" {
		t.Errorf("server after moving to a command = %v, want its command", two)
	}
	if _, err := m.Reconnect(cfg, "two", Reconnecting{Way: ByAddress, URL: "ftp://example.test"}); err == nil {
		t.Error("Reconnect to an address that is not http or https succeeded, want it refused")
	}
	if _, err := m.Reconnect(cfg, "nobody", Reconnecting{Way: ByCommand, Command: "x"}); err == nil {
		t.Error("Reconnect of a server that does not exist succeeded, want it refused")
	}
}
