package generate

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/generation"
	openaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/openai/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/openai/shaping"
	openaiprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

type stubSpecs struct{ specs []provider.Spec }

func (s stubSpecs) Specs() []provider.Spec { return s.specs }

type stubOAuthSource struct{ spec string }

func (s stubOAuthSource) Credential(a credentials.Account) (credentials.Credential, bool) {
	if a.Spec() != s.spec || a.Name == "" {
		return credentials.Credential{}, false
	}
	return credentials.Credential{Auth: provider.AuthOAuth, APIKey: "tok-" + s.spec}, true
}

func TestUsingOAuthOnlyRoutesOpenAISpecToCodex(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	cfg := config.New(filepath.Join(dir, "icebath"))
	cfg.Register(config.Sections{
		{Key: "image_gen", Title: "Images"},
		{Key: openaiconfig.Key, Parent: "image_gen", Title: "OpenAI", Settings: []config.Setting{
			{Key: openaiconfig.Provider, Title: "Provider", Default: ""},
			{Key: openaiconfig.Model, Title: "Model", Default: ""},
			{Key: openaiconfig.Quality, Title: "Quality", Default: ""},
		}},
	})
	providers := provider.New(cfg)
	providers.Register(stubSpecs{specs: []provider.Spec{
		{Name: openaiprovider.Name, DisplayName: "OpenAI", Auth: provider.AuthOAuth, SignIn: true, BaseURL: "https://api.openai.com/v1", Account: []config.Setting{{Key: "auth", Title: "Auth"}}},
		{Name: "custom-oauth", DisplayName: "Custom OAuth", Auth: provider.AuthOAuth, SignIn: true, BaseURL: "https://custom.invalid/v1", Account: []config.Setting{{Key: "auth", Title: "Auth"}}},
	}})
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	settings := cfg.In("default")
	if _, err := providers.Add(settings, openaiprovider.Name, "", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := providers.Connect(settings, openaiprovider.Name, "", "oai", "", map[string]any{"auth": "oauth"}); err != nil {
		t.Fatal(err)
	}
	if _, err := providers.Add(settings, "custom-oauth", "", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := providers.Connect(settings, "custom-oauth", "", "cust", "", map[string]any{"auth": "oauth"}); err != nil {
		t.Fatal(err)
	}
	creds := credentials.New()
	creds.Keep(cfg)
	creds.Register(stubOAuthSource{spec: openaiprovider.Name})
	creds.Register(stubOAuthSource{spec: "custom-oauth"})
	svc := &Services{providers: &providers.Registry, creds: &creds.Registry}

	if err := settings.Set(openaiconfig.Provider, "custom-oauth"); err != nil {
		t.Fatal(err)
	}
	if svc.usingOAuth(settings) {
		t.Fatal("non-OpenAI OAuth provider was routed to ChatGPT/Codex backend")
	}
	if _, ok := svc.codex(t.Context(), settings); ok {
		t.Fatal("codex() accepted a non-OpenAI OAuth provider")
	}
	if got := svc.backend(settings); got != openaiconfig.Name {
		t.Errorf("backend() for non-OpenAI provider = %q, want %q", got, openaiconfig.Name)
	}

	if err := settings.Set(openaiconfig.Provider, openaiprovider.Name); err != nil {
		t.Fatal(err)
	}
	if !svc.usingOAuth(settings) {
		t.Fatal("OpenAI OAuth provider was not routed to ChatGPT/Codex backend")
	}
	if got := svc.backend(settings); got != openaiconfig.CodexAlias {
		t.Errorf("backend() for OpenAI OAuth = %q, want %q", got, openaiconfig.CodexAlias)
	}
	if got := codexList().Service; got != openaiconfig.CodexAlias {
		t.Errorf("codexList().Service = %q, want %q", got, openaiconfig.CodexAlias)
	}

	// Verify learned refusals on Codex do not affect the public OpenAI API backend.
	if err := settings.Set(openaiconfig.Model, "gpt-image-1"); err != nil {
		t.Fatal(err)
	}
	generation.Refuse(settings, openaiconfig.CodexAlias, "gpt-image-1", shaping.Edits, "")
	if svc.takes(settings).Edits {
		t.Error("Codex backend should see refusal learned on CodexAlias")
	}
	if err := settings.Set(openaiconfig.Provider, "custom-oauth"); err != nil {
		t.Fatal(err)
	}
	if !svc.takes(settings).Edits {
		t.Error("public OpenAI API backend was polluted by a refusal learned on CodexAlias")
	}
}
