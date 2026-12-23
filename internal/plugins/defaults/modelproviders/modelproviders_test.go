package modelproviders

import (
	"cmp"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	actualprovider "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/actual/provider"
	alibabaconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/alibaba/config"
	alibabacredentials "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/alibaba/credentials"
	alibabaprovider "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/alibaba/provider"
	anthropiccredentials "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/anthropic/credentials"
	anthropicprovider "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/anthropic/provider"
	azurefoundrycredentials "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/credentials"
	bedrockcredentials "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/credentials"
	githubcopilotcredentials "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/githubcopilot/credentials"
	githubcopilotprovider "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/githubcopilot/provider"
	googlecredentials "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/credentials"
	googleprovider "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/provider"
	kimicodingprovider "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/kimicoding/provider"
	metaaiprovider "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/metaai/provider"
	minimaxcredentials "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/minimax/credentials"
	openaicredentials "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/openai/credentials"
	openaiprovider "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/openai/provider"
	openroutercredentials "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/openrouter/credentials"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/router"
	xaicredentials "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/xai/credentials"
	xaiprovider "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/xai/provider"
	"github.com/lotekrelay/icebath/v2/internal/provider"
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

// TestEverySignInSaysWhatItNeeds verifies what every sign-in of the provider plugins says it needs of the computer icebath runs on:
// Local when it signs in with what that computer has (another program's sign-in, a program it runs there, credentials it finds there),
// Loopback when it may end with the browser coming back to a loopback listener it opens, File when it asks for a file, Key when it asks
// for a key the user types, and Attended when a person answers it. A sign-in the table leaves out fails, so a new one says what it
// needs, and no two sign-ins of one kind share the name a client starts them by.
func TestEverySignInSaysWhatItNeeds(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	registry := &credentials.Registry{}
	alibabacredentials.Register(registry)
	anthropiccredentials.Register(registry)
	azurefoundrycredentials.Register(registry, cfg, &packages.Registry{})
	bedrockcredentials.Register(registry)
	githubcopilotcredentials.Register(registry, cfg)
	googlecredentials.Register(registry)
	minimaxcredentials.Register(registry)
	openaicredentials.Register(registry)
	openroutercredentials.Register(registry)
	xaicredentials.Register(registry)
	type needs struct{ local, loopback, file, key, attended bool }
	want := map[string]needs{
		"alibaba/coding-plan":                               {key: true, attended: true},
		"alibaba/token-plan":                                {key: true, attended: true},
		"alibaba/qwen-oauth":                                {},
		"alibaba/" + alibabaconfig.TypeQwenCLI:              {local: true},
		"anthropic/oauth":                                   {attended: true},
		"anthropic/setup-token":                             {local: true, attended: true},
		"anthropic/setup-token-paste":                       {attended: true},
		"anthropic/" + anthropiccredentials.ClaudeCode.Type: {local: true},
		"azure-foundry/oauth":                               {local: true, loopback: true, file: true, attended: true},
		"bedrock/" + bedrockcredentials.ScanAWSType:         {local: true, attended: true},
		"bedrock/credentials-file":                          {file: true, attended: true},
		"copilot/oauth":                                     {attended: true},
		"copilot/program":                                   {local: true},
		"google/codeassist":                                 {loopback: true, attended: true},
		"google/antigravity":                                {loopback: true, attended: true},
		"google/antigravity-local":                          {local: true},
		"google/service-account":                            {file: true, attended: true},
		"google/vertex-iam":                                 {local: true, attended: true},
		"minimax-oauth/oauth":                               {},
		"minimax-oauth/oauth-cn":                            {},
		"openai/oauth":                                      {loopback: true},
		"openai/codex-cli":                                  {local: true},
		"openrouter/oauth":                                  {loopback: true, attended: true},
		"xai/oauth":                                         {},
	}
	seen := map[string]bool{}
	for _, way := range registry.SignIns() {
		name := strings.ToLower(way.Spec + "/" + cmp.Or(strings.TrimSpace(way.Name), strings.TrimSpace(way.Type), strings.TrimSpace(way.Title)))
		if seen[name] {
			t.Errorf("two sign-ins are started as %s", name)
		}
		seen[name] = true
		need, ok := want[name]
		switch {
		case !ok:
			t.Errorf("sign-in %s (%q) is missing from the table of what each sign-in needs", name, way.Title)
		case way.Local != need.local || way.Loopback != need.loopback || way.File != need.file || way.Key != need.key ||
			way.Attended != need.attended:
			t.Errorf("sign-in %s has Local %t, Loopback %t, File %t, Key %t, Attended %t, want %t, %t, %t, %t, %t", name, way.Local,
				way.Loopback, way.File, way.Key, way.Attended, need.local, need.loopback, need.file, need.key, need.attended)
		}
	}
	for name := range want {
		if !seen[name] {
			t.Errorf("no plugin registers the sign-in %s", name)
		}
	}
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
