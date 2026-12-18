package modelproviders

import (
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/plugins"
	actualprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/actual/provider"
	alibabaprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/alibaba/provider"
	anthropicprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/anthropic/provider"
	githubcopilotprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/githubcopilot/provider"
	googleprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/google/provider"
	kimicodingprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/kimicoding/provider"
	metaaiprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/metaai/provider"
	openaiprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/router"
	xaiprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/xai/provider"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// TestDeclaredFormats verifies the request format the provider plugins declare for their addresses, folded in registration order,
// including spoofed lookalike hosts and paths that no plugin claims.
func TestDeclaredFormats(t *testing.T) {
	registry, reversed := declaring(false), declaring(true)
	for address, want := range map[string]provider.APIMode{
		"https://api.openai.com/v1":                           provider.ModeCodexResponses,
		"https://us.api.openai.com/v1":                        provider.ModeCodexResponses,
		"https://eu.api.openai.com/v1":                        provider.ModeCodexResponses,
		"api.openai.com/v1":                                   provider.ModeCodexResponses,
		"https://API.OpenAI.com./v1":                          provider.ModeCodexResponses,
		"https://api.x.ai/v1":                                 provider.ModeCodexResponses,
		"https://api.x.ai/anthropic":                          provider.ModeCodexResponses,
		"https://api.meta.ai/v1":                              provider.ModeCodexResponses,
		"https://api.router.com/v1":                           provider.ModeCodexResponses,
		"https://api.actual.inc/v1":                           provider.ModeChatCompletions,
		"https://api.anthropic.com":                           provider.ModeAnthropicMessages,
		"https://gateway.example.test/anthropic":              provider.ModeAnthropicMessages,
		"https://gateway.example.test/Anthropic/v1/":          provider.ModeAnthropicMessages,
		"https://gateway.example.test/anthropic;v=1":          provider.ModeAnthropicMessages,
		"https://gateway.example.test/anthropic?x=1/":         provider.ModeAnthropicMessages,
		"https://api.kimi.com/coding/v1":                      provider.ModeAnthropicMessages,
		"https://generativelanguage.googleapis.com/v1":        provider.ModeGeminiNative,
		"https://generativelanguage.googleapis.com/anthropic": provider.ModeAnthropicMessages,
		"https://aiplatform.googleapis.com":                   provider.ModeGeminiNative,
		// Ports, case, user info and trailing slashes and dots do not change the host.
		"https://api.x.ai:443/v1":        provider.ModeCodexResponses,
		"https://API.ANTHROPIC.COM./v1/": provider.ModeAnthropicMessages,
		"https://user@api.meta.ai/v1":    provider.ModeCodexResponses,
		"api.actual.inc:8443":            provider.ModeChatCompletions,
		"https://us-central1-aiplatform.googleapis.com/v1/projects/p/locations/l/publishers/google": provider.ModeGeminiNative,
		// A host outranks a domain, a domain outranks a path ending, and a path ending outranks a bare match.
		"https://api.actual.inc/anthropic":                   provider.ModeChatCompletions,
		"https://api.openai.com/anthropic/v1":                provider.ModeCodexResponses,
		"https://api.kimi.com/coding/anthropic":              provider.ModeAnthropicMessages,
		"https://api.kimi.com/v1?next=/coding":               provider.ModeAnthropicMessages,
		"https://api.x.ai/generativelanguage.googleapis.com": provider.ModeCodexResponses,
		"https://aiplatform.googleapis.com/v1/anthropic":     provider.ModeAnthropicMessages,
		// The native Gemini hosts match anywhere in the address, as they always have, so a proxy that names one in its path is native.
		"https://proxy.example.test/generativelanguage.googleapis.com/v1beta": provider.ModeGeminiNative,
	} {
		for _, folded := range []*provider.Registry{registry, reversed} {
			if claim := folded.Claim(address); !claim.Claimed || claim.Mode != want {
				t.Errorf("Claim(%q) = %q (claimed %v), want %q", address, claim.Mode, claim.Claimed, want)
			}
		}
	}
	for address, want := range map[string]string{"https://api.openai.com/v1": "openai", "https://api.x.ai/anthropic": "xai",
		"https://gateway.example.test/anthropic": "anthropic", "https://api.kimi.com/coding/v1": "kimi-coding",
		"https://generativelanguage.googleapis.com/v1beta": "google", "https://aiplatform.googleapis.com/v1beta1": "google"} {
		for _, folded := range []*provider.Registry{registry, reversed} {
			if kind := folded.Claim(address).Kind.Name; kind != want {
				t.Errorf("Claim(%q) names kind %q, want %q", address, kind, want)
			}
		}
	}
	for _, address := range []string{"https://api.anthropic.com.attacker.test/v1", "https://api.openai.com.attacker.test/v1",
		"https://proxy.example.test/api.anthropic.com/v1", "https://proxy.example.test/api.openai.com/v1",
		"https://gateway.example.test/anthropic-compat/v1", "https://gateway.example.test/anthrop\u0130c", "https://api.kimi.com/v1",
		"https://other.example.test/coding", "https://generativelanguage.googleapis.com/v1beta/openai",
		"https://aiplatform.googleapis.com/v1/projects/p/locations/l/endpoints/openapi", "https://chatgpt.com/backend-api/codex",
		"http://localhost:11434/v1", "https://my-openai-proxy.example.test/v1", "https://openai.example.test/v1", "https://x.ai/v1",
		"https://api.anthropic.com.example.test/v1", "https://kimi.example.test/coding", "https://api.kimi.com.example.test/coding", ""} {
		for _, folded := range []*provider.Registry{registry, reversed} {
			if claim := folded.Claim(address); claim.Claimed || claim.Mode != provider.ModeChatCompletions {
				t.Errorf("Claim(%q) = %q (claimed %v), want the unclaimed chat completions answer", address, claim.Mode, claim.Claimed)
			}
		}
	}
	if !registry.Claim("https://chatgpt.com/backend-api/codex").SignIn || registry.Claim("https://api.openai.com/v1").SignIn {
		t.Error("Claim reports the Codex backend wrongly")
	}
	for address, want := range map[string]string{
		"https://aiplatform.googleapis.com/v1/projects/p/locations/l/endpoints/openapi": "https://aiplatform.googleapis.com/v1/projects/p/locations/l/publishers/google",
		"https://aiplatform.googleapis.com/v1beta1":                                     "https://aiplatform.googleapis.com/v1beta1/publishers/google",
	} {
		if base := registry.Claim(address).Base; base == nil || base(address) != want {
			t.Errorf("Claim(%q) does not rewrite the address to %q", address, want)
		}
	}
	if registry.Claim("https://generativelanguage.googleapis.com/v1beta").Base != nil {
		t.Error("Claim rewrites an AI Studio address")
	}
}

// declaring registers the provider plugins that declare endpoints, in the order the defaults register them or in reverse.
func declaring(reverse bool) *provider.Registry {
	registry := &provider.Registry{}
	steps := []func(){
		func() { openaiprovider.Register(registry) },
		func() { xaiprovider.Register(registry) },
		func() { googleprovider.Register(registry) },
		func() { kimicodingprovider.Register(registry) },
		func() { actualprovider.Register(registry) },
		func() { anthropicprovider.Register(registry) },
		func() {
			router.Register(&plugins.Registries{Provider: registry, Credentials: &credentials.Registry{}, Models: &models.Registry{}})
		},
		func() { metaaiprovider.Register(registry) },
	}
	if reverse {
		slices.Reverse(steps)
	}
	for _, step := range steps {
		step()
	}
	return registry
}

// TestOneProviderPerMergedVendor verifies Alibaba, Copilot, and Google each register exactly one provider type.
func TestOneProviderPerMergedVendor(t *testing.T) {
	registry := &provider.Registry{}
	alibabaprovider.Register(registry)
	githubcopilotprovider.Register(registry)
	googleprovider.Register(registry)

	specs := registry.Specs()
	got := make([]string, 0, len(specs))
	for _, spec := range specs {
		got = append(got, spec.Name)
	}
	slices.Sort(got)
	want := []string{"alibaba", "copilot", "google"}
	if !slices.Equal(got, want) {
		t.Fatalf("merged provider specs = %v, want %v", got, want)
	}
	for _, retired := range []string{
		"alibaba-cn", "alibaba-coding-plan", "alibaba-coding-plan-cn", "alibaba-token-plan", "alibaba-token-plan-cn",
		"qwen-oauth", "copilot-acp", "gemini", "codeassist", "antigravity", "vertex",
	} {
		if _, ok := registry.Spec(retired); ok {
			t.Errorf("retired provider type %q is still registered", retired)
		}
	}
}
