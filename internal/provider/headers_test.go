package provider_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

// Kinds that carry headers from variables as OpenAI's own API and Claude Code read them: OPENAI_ORG_ID and OPENAI_PROJECT_ID as
// OpenAI-Organization and OpenAI-Project ("-H \"OpenAI-Organization: $ORGANIZATION_ID\" -H \"OpenAI-Project: $PROJECT_ID\"",
// developers.openai.com/api/reference/overview), to OpenAI's own host alone unless the provider's setting names them; and
// ANTHROPIC_CUSTOM_HEADERS, "Custom headers to add to requests (`Name: Value` format, newline-separated for multiple headers)"
// (code.claude.com/docs/en/env-vars)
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

// The headers of a request built from the environment and the settings, and every refusal in words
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
		t.Fatalf("OpenAI's own host got %v", got)
	}
	if added.Headers[1].From != "OPENAI_PROJECT_ID" {
		t.Fatalf("the project is said to come from %q", added.Headers[1].From)
	}
	// A compatible server that is not OpenAI never hears of the variables, and the user is told why
	gateway, err := openai.Spec.Additional(settings("openai-test"), "https://llm.example.com/v1", true, false)
	if err != nil || len(gateway.Headers) != 0 || len(gateway.Unsent) != 2 || !strings.Contains(gateway.Unsent[1], "OPENAI_PROJECT_ID is not sent to llm.example.com") {
		t.Fatalf("a gateway got %v, %q, %v", gateway.Headers, gateway.Unsent, err)
	}
	// The provider's own setting is the user saying so: it goes wherever the provider sends, over the variable
	if err := cfg.Set("providers.openai-test.project", "proj_gateway"); err != nil {
		t.Fatal(err)
	}
	gateway, _ = openai.Spec.Additional(settings("openai-test"), "https://llm.example.com/v1", true, false)
	if got := gateway.Header(); got["OpenAI-Project"] != "proj_gateway" || gateway.Headers[0].From != "the provider's Project setting" {
		t.Fatalf("the provider's project reached the gateway as %v from %q", got, gateway.Headers[0].From)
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
		{"a beta joins the negotiated ones", "anthropic-beta: context-management-2025-06-27", true,
			map[string]string{"anthropic-beta": "context-management-2025-06-27"}, nil, ""},
		{"the key of a keyed request is icebath's", "Authorization: Bearer sk-gateway\nX-Api-Key: other", true, map[string]string{},
			[]string{"Authorization from ANTHROPIC_CUSTOM_HEADERS is left out because it carries the provider account's key",
				"X-Api-Key from ANTHROPIC_CUSTOM_HEADERS is left out because it carries the provider account's key"}, ""},
		{"a request with no key of its own takes the gateway's", "Authorization: Bearer sk-gateway", false,
			map[string]string{"Authorization": "Bearer sk-gateway"}, nil, ""},
		{"the version and the body's type are icebath's", "anthropic-version: 2099-01-01\nContent-Type: text/plain\nHost: evil.example", true,
			map[string]string{}, []string{"anthropic-version from ANTHROPIC_CUSTOM_HEADERS is left out because icebath sets the API version",
				"Content-Type from ANTHROPIC_CUSTOM_HEADERS is left out", "Host from ANTHROPIC_CUSTOM_HEADERS is left out"}, ""},
		{"a line with no colon", "X-One: 1\nX-Two 2\nX-Three: 3", true, nil, nil,
			"Header 2 of 3 in ANTHROPIC_CUSTOM_HEADERS has no colon"},
		{"a name with a space", "X Team: research", true, nil, nil,
			"The name for header 1 of 1 in ANTHROPIC_CUSTOM_HEADERS has an invalid header name character at position 2."},
		{"a curly quote", "X-Note: “quoted”", true, nil, nil,
			"The value for header 1 of 1 in ANTHROPIC_CUSTOM_HEADERS has a character that is not allowed in a header"},
		{"no name", ": value", true, nil, nil, "Header 1 of 1 in ANTHROPIC_CUSTOM_HEADERS has no header name before its colon."},
	}
	for _, c := range cases {
		t.Setenv("ANTHROPIC_CUSTOM_HEADERS", c.lines)
		added, err := anthropic.Spec.Additional(settings("anthropic-test"), "https://api.anthropic.com", c.keyed, false)
		if c.failure != "" {
			if err == nil || !strings.Contains(err.Error(), c.failure) {
				t.Errorf("%s: got %v, want an error with %q", c.name, err, c.failure)
			}
			if err != nil && strings.Contains(err.Error(), "research") {
				t.Errorf("%s: the error repeats a value: %v", c.name, err)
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
				t.Errorf("%s: refusal %q, want it to say %q", c.name, added.Refused[i], want)
			}
		}
	}

	// The provider's own Headers over the variable's, and its Query, refused for a request AWS signs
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
		!strings.Contains(strings.ToLower(added.Refused[0]), "accept from the provider's headers setting is left out") {
		t.Fatalf("the provider's own headers gave %v and %q", got, added.Refused)
	}
	if query := added.Values(); query.Get("api-version") != "2025-04-15" {
		t.Fatalf("the query is %v", query)
	}
	if got := provider.Queried("https://gw.example/v1/messages?beta=true&api-version=old", added.Values()); got !=
		"https://gw.example/v1/messages?api-version=2025-04-15&beta=true" {
		t.Fatalf("queried address %q", got)
	}
	signed, err := anthropic.Spec.Additional(settings("anthropic-test"), "https://bedrock-runtime.us-east-1.amazonaws.com", true, true)
	if err != nil || len(signed.Query) != 0 || !strings.Contains(strings.Join(signed.Refused, " "), "AWS signs each request") {
		t.Fatalf("a signed request got the query %v, refusals %q, %v", signed.Query, signed.Refused, err)
	}
	if err := cfg.Set("providers.anthropic-test.extra_headers", map[string]any{"X-Note": "one\ntwo"}); err != nil {
		t.Fatal(err)
	}
	if _, err := anthropic.Spec.Additional(settings("anthropic-test"), "https://api.anthropic.com", true, false); err == nil ||
		!strings.Contains(strings.ToLower(err.Error()), "the value for the header x-note in the provider's headers setting has a character") ||
		strings.Contains(err.Error(), "two") {
		t.Fatalf("a header value with a line break was taken, or its value said: %v", err)
	}
}

// A kind whose sign-in token is a program of the user's own, as Claude Code's is
type userOwned struct{}

func (userOwned) Specs() []provider.Spec {
	return []provider.Spec{{Name: "owned-test", BaseURL: "https://api.example.com", BaseURLEnv: "OWNED_BASE_URL",
		Mode: provider.ModeAnthropicMessages, Auth: provider.AuthAPIKey, KeyEnv: []string{"OWNED_API_KEY", "OWNED_PROGRAM_TOKEN"},
		UserEnv: []string{"OWNED_PROGRAM_TOKEN"}, HeaderSources: []provider.HeaderSource{{Variable: "OWNED_HEADERS"}}}}
}

// Every key, address and header variable of a kind is kept from commands but the one a program of the user's own keeps its sign-in in
func TestCredentialEnvLeavesTheSignInOfAProgramOfTheUsers(t *testing.T) {
	p := provider.New(config.New(t.TempDir()))
	p.Register(userOwned{})
	if got, want := p.CredentialEnv(), []string{"OWNED_API_KEY", "OWNED_BASE_URL", "OWNED_HEADERS"}; !slices.Equal(got, want) {
		t.Errorf("the variables kept from commands are %q, want %q", got, want)
	}
}
