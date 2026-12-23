package provider_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

// Test provider specs with header sources from OPENAI_ORG_ID, OPENAI_PROJECT_ID, and ANTHROPIC_CUSTOM_HEADERS.
type carrying struct{}

func (carrying) Specs() []provider.Spec {
	return []provider.Spec{
		{Name: "openai-test", BaseURL: "https://api.openai.com/v1", Mode: provider.ModeCodexResponses, Auth: provider.AuthAPIKey,
			Settings: []config.Setting{{Key: "organization", Title: "Organization", Default: ""}, {Key: "project", Title: "Project", Default: ""}},
			HeaderSources: []provider.HeaderSource{
				{Header: "OpenAI-Organization", Variable: "OPENAI_ORG_ID", Setting: "organization", Hosts: []string{"api.openai.com"}},
				{Header: "OpenAI-Project", Variable: "OPENAI_PROJECT_ID", Setting: "project", Hosts: []string{"api.openai.com"}}}},
		{Name: "anthropic-test", BaseURL: "https://api.anthropic.com", Mode: provider.ModeAnthropicMessages, Auth: provider.AuthAPIKey,
			HeaderSources: []provider.HeaderSource{{Variable: "ANTHROPIC_CUSTOM_HEADERS"}}},
	}
}

func carried(t *testing.T) (*config.Config, *provider.Provider) {
	t.Helper()
	cfg := config.New(t.TempDir())
	p := provider.New(cfg)
	p.Register(carrying{})
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"openai-test", "anthropic-test"} {
		if _, err := p.Add(cfg, kind, "", "", ""); err != nil {
			t.Fatal(err)
		}
	}
	return cfg, p
}

// TestAdditional checks custom header resolution, host scoping, omissions, and validation errors.
func TestAdditional(t *testing.T) {
	cfg, p := carried(t)
	openai, _ := p.Instance(cfg, "openai-test")
	anthropic, _ := p.Instance(cfg, "anthropic-test")
	settings := func(id string) config.View { return cfg.View(providerconfig.Key).View(id) }

	t.Setenv("OPENAI_ORG_ID", "org-123")
	t.Setenv("OPENAI_PROJECT_ID", "proj_abc")
	added, err := openai.Spec.Additional(settings("openai-test"), "https://api.openai.com/v1", true, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := added.Header(); got["OpenAI-Organization"] != "org-123" || got["OpenAI-Project"] != "proj_abc" {
		t.Fatalf("OpenAI host headers = %v", got)
	}
	if added.Headers[1].From != "OPENAI_PROJECT_ID" {
		t.Fatalf("project header source = %q", added.Headers[1].From)
	}
	// Non-OpenAI servers do not receive OpenAI env headers, and Unsent explains why.
	gateway, err := openai.Spec.Additional(settings("openai-test"), "https://llm.example.com/v1", true, false)
	if err != nil || len(gateway.Headers) != 0 || len(gateway.Unsent) != 2 || !strings.Contains(gateway.Unsent[1], "OPENAI_PROJECT_ID is not sent to llm.example.com") {
		t.Fatalf("gateway got %v, %q, %v", gateway.Headers, gateway.Unsent, err)
	}
	// Provider settings override env vars and apply to any endpoint.
	if err := cfg.Set("providers.openai-test.project", "proj_gateway"); err != nil {
		t.Fatal(err)
	}
	gateway, _ = openai.Spec.Additional(settings("openai-test"), "https://llm.example.com/v1", true, false)
	if got := gateway.Header(); got["OpenAI-Project"] != "proj_gateway" || gateway.Headers[0].From != "the provider's Project setting" {
		t.Fatalf("gateway project header = %v from %q", got, gateway.Headers[0].From)
	}

	cases := []struct {
		name, lines string
		keyed       bool
		headers     map[string]string
		refused     []string
		failure     string
	}{
		{"two lines", "X-Gateway-Team: research\nX-Trace-Id: abc:def\n", true,
			map[string]string{"X-Gateway-Team": "research", "X-Trace-Id": "abc:def"}, nil, ""},
		{"blank lines and CRLF", "\r\nX-One: 1\r\n\r\nX-Two:2\r\n", true, map[string]string{"X-One": "1", "X-Two": "2"}, nil, ""},
		{"beta joins negotiated betas", "anthropic-beta: context-management-2025-06-27", true,
			map[string]string{"anthropic-beta": "context-management-2025-06-27"}, nil, ""},
		{"keyed request omits custom auth headers", "Authorization: Bearer sk-gateway\nX-Api-Key: other", true, map[string]string{},
			[]string{"Authorization from ANTHROPIC_CUSTOM_HEADERS is omitted because it duplicates the provider account's key",
				"X-Api-Key from ANTHROPIC_CUSTOM_HEADERS is omitted because it duplicates the provider account's key"}, ""},
		{"unkeyed request accepts gateway auth header", "Authorization: Bearer sk-gateway", false,
			map[string]string{"Authorization": "Bearer sk-gateway"}, nil, ""},
		{"controlled headers are omitted", "anthropic-version: 2099-01-01\nContent-Type: text/plain\nHost: evil.example", true,
			map[string]string{}, []string{"anthropic-version from ANTHROPIC_CUSTOM_HEADERS is omitted because icebath sets the API version",
				"Content-Type from ANTHROPIC_CUSTOM_HEADERS is omitted", "Host from ANTHROPIC_CUSTOM_HEADERS is omitted"}, ""},
		{"line missing colon", "X-One: 1\nX-Two 2\nX-Three: 3", true, nil, nil,
			"Header 2 of 3 in ANTHROPIC_CUSTOM_HEADERS is missing a colon"},
		{"name with space", "X Team: research", true, nil, nil,
			"Header name for header 1 of 1 in ANTHROPIC_CUSTOM_HEADERS has an invalid character at position 2."},
		{"curly quote", "X-Note: “quoted”", true, nil, nil,
			"Header value for header 1 of 1 in ANTHROPIC_CUSTOM_HEADERS has a disallowed character"},
		{"missing name", ": value", true, nil, nil, "Header 1 of 1 in ANTHROPIC_CUSTOM_HEADERS is missing a header name before the colon."},
	}
	for _, c := range cases {
		t.Setenv("ANTHROPIC_CUSTOM_HEADERS", c.lines)
		added, err := anthropic.Spec.Additional(settings("anthropic-test"), "https://api.anthropic.com", c.keyed, false)
		if c.failure != "" {
			if err == nil || !strings.Contains(err.Error(), c.failure) {
				t.Errorf("%s: got %v, want error containing %q", c.name, err, c.failure)
			}
			if err != nil && strings.Contains(err.Error(), "research") {
				t.Errorf("%s: error leaks header value: %v", c.name, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		got := added.Header()
		if len(got) != len(c.headers) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.headers)
		}
		for name, value := range c.headers {
			if got[name] != value {
				t.Errorf("%s: %s is %q, want %q", c.name, name, got[name], value)
			}
		}
		if len(added.Refused) != len(c.refused) {
			t.Errorf("%s: refused %q, want %d refusals", c.name, added.Refused, len(c.refused))
			continue
		}
		for i, want := range c.refused {
			if !strings.Contains(added.Refused[i], want) {
				t.Errorf("%s: refusal %q, want substring %q", c.name, added.Refused[i], want)
			}
		}
	}

	// Provider Headers override env headers, and Query is omitted on AWS-signed requests.
	t.Setenv("ANTHROPIC_CUSTOM_HEADERS", "X-Gateway-Team: research")
	if err := cfg.Set("providers.anthropic-test.extra_headers", map[string]any{"x-gateway-team": "ops", "Accept": "text/html"}); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("providers.anthropic-test.extra_query", map[string]any{"api-version": "2025-04-15"}); err != nil {
		t.Fatal(err)
	}
	added, err = anthropic.Spec.Additional(settings("anthropic-test"), "https://api.anthropic.com", true, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := added.Header(); len(got) != 1 || got["x-gateway-team"] != "ops" || len(added.Refused) != 1 ||
		!strings.Contains(strings.ToLower(added.Refused[0]), "accept from the provider's headers setting is omitted") {
		t.Fatalf("provider headers = %v, refused = %q", got, added.Refused)
	}
	if query := added.Values(); query.Get("api-version") != "2025-04-15" {
		t.Fatalf("query = %v", query)
	}
	if got := provider.Queried("https://gw.example/v1/messages?beta=true&api-version=old", added.Values()); got !=
		"https://gw.example/v1/messages?api-version=2025-04-15&beta=true" {
		t.Fatalf("queried address %q", got)
	}
	signed, err := anthropic.Spec.Additional(settings("anthropic-test"), "https://bedrock-runtime.us-east-1.amazonaws.com", true, true)
	if err != nil || len(signed.Query) != 0 || !strings.Contains(strings.Join(signed.Refused, " "), "AWS signs each request") {
		t.Fatalf("signed request query = %v, refused = %q, err = %v", signed.Query, signed.Refused, err)
	}
	if err := cfg.Set("providers.anthropic-test.extra_headers", map[string]any{"X-Note": "one\ntwo"}); err != nil {
		t.Fatal(err)
	}
	if _, err := anthropic.Spec.Additional(settings("anthropic-test"), "https://api.anthropic.com", true, false); err == nil ||
		!strings.Contains(strings.ToLower(err.Error()), "header value for the header x-note in the provider's headers setting has a disallowed character") ||
		strings.Contains(err.Error(), "two") {
		t.Fatalf("expected header validation error without value leak, got: %v", err)
	}
}

// Test spec with a credential token from an external user CLI.
type userOwned struct{}

func (userOwned) Specs() []provider.Spec {
	return []provider.Spec{{Name: "owned-test", BaseURL: "https://api.example.com", BaseURLEnv: "OWNED_BASE_URL",
		Mode: provider.ModeAnthropicMessages, Auth: provider.AuthAPIKey, KeyEnv: []string{"OWNED_API_KEY", "OWNED_PROGRAM_TOKEN"},
		UserEnv: []string{"OWNED_PROGRAM_TOKEN"}, HeaderSources: []provider.HeaderSource{{Variable: "OWNED_HEADERS"}}}}
}

// CredentialEnv includes key, base URL, and header env vars while excluding UserEnv variables.
func TestCredentialEnvLeavesTheSignInOfAProgramOfTheUsers(t *testing.T) {
	p := provider.New(config.New(t.TempDir()))
	p.Register(userOwned{})
	if got, want := p.CredentialEnv(), []string{"OWNED_API_KEY", "OWNED_BASE_URL", "OWNED_HEADERS"}; !slices.Equal(got, want) {
		t.Errorf("CredentialEnv() = %q, want %q", got, want)
	}
}
