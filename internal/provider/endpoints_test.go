package provider_test

import (
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// declared registers synthetic kinds whose Endpoints cover every declaration shape: exact hosts, domains, path endings, a host narrowed by
// Match, and a bare Match.
type declared struct{}

func (declared) Specs() []provider.Spec {
	return []provider.Spec{
		{Name: "responses-host", Endpoints: []provider.Endpoint{{Domains: []string{"api.responses.test"}, Mode: provider.ModeCodexResponses},
			{Match: func(address string) bool { return strings.HasPrefix(address, "https://signin.responses.test/backend") }, SignIn: true}}},
		{Name: "chat-host", Endpoints: []provider.Endpoint{{Hosts: []string{"api.chat.test"}, Mode: provider.ModeChatCompletions}}},
		{Name: "messages", Endpoints: []provider.Endpoint{{Hosts: []string{"api.messages.test"}, Mode: provider.ModeAnthropicMessages},
			{Paths: []string{"/compatible", "/compatible/v1"}, Mode: provider.ModeAnthropicMessages}}},
		{Name: "coding", Endpoints: []provider.Endpoint{{Hosts: []string{"api.coding.test"}, Mode: provider.ModeAnthropicMessages,
			Match: func(address string) bool { return strings.Contains(address, "/coding") }}}},
		{Name: "native", Endpoints: []provider.Endpoint{{Mode: provider.ModeGeminiNative, Only: true,
			Match: func(address string) bool { return strings.Contains(address, "native.example.test") }},
			{Match: func(address string) bool { return strings.Contains(address, "native.example.test") },
				Base: func(address string) string { return strings.TrimRight(address, "/") + "/v1beta" }}}},
	}
}

// TestClaim verifies the fold of declared endpoints: hosts, domains, path endings and matches, their precedence, lookalike hosts and paths,
// and the neutral answer for an address nobody declares.
func TestClaim(t *testing.T) {
	var registry provider.Registry
	registry.Register(declared{})
	for address, want := range map[string]provider.APIMode{
		"https://api.responses.test/v1":                provider.ModeCodexResponses,
		"https://us.api.responses.test/v1":             provider.ModeCodexResponses,
		"api.responses.test/v1":                        provider.ModeCodexResponses,
		"https://API.Responses.test./v1":               provider.ModeCodexResponses,
		"https://api.chat.test/v1":                     provider.ModeChatCompletions,
		"https://api.chat.test/compatible":             provider.ModeChatCompletions,
		"https://api.messages.test":                    provider.ModeAnthropicMessages,
		"https://gateway.example.test/compatible":      provider.ModeAnthropicMessages,
		"https://gateway.example.test/Compatible/v1/":  provider.ModeAnthropicMessages,
		"https://gateway.example.test/compatible;v=1":  provider.ModeAnthropicMessages,
		"https://gateway.example.test/compatible?x=1/": provider.ModeAnthropicMessages,
		"https://api.coding.test/coding/v1":            provider.ModeAnthropicMessages,
		"https://native.example.test/v1":               provider.ModeGeminiNative,
		"https://native.example.test/compatible":       provider.ModeAnthropicMessages,
		"https://api.responses.test:8443/v1":           provider.ModeCodexResponses,
		"https://API.CHAT.TEST:443/v1/":                provider.ModeChatCompletions,
		"https://user@api.messages.test/v1":            provider.ModeAnthropicMessages,
		"https://api.responses.test/compatible":        provider.ModeCodexResponses,
		"https://api.chat.test/native.example.test":    provider.ModeChatCompletions,
		"https://api.coding.test/coding/compatible":    provider.ModeAnthropicMessages,
		"https://api.coding.test/v1?next=/coding":      provider.ModeAnthropicMessages,
		"https://gateway.example.test/v1/compatible/":  provider.ModeAnthropicMessages,
	} {
		claim := registry.Claim(address)
		if !claim.Claimed || claim.Mode != want {
			t.Errorf("Claim(%q) = %q (claimed %v), want %q", address, claim.Mode, claim.Claimed, want)
		}
	}
	for _, address := range []string{"https://api.messages.test.attacker.test/v1", "https://api.responses.test.attacker.test/v1",
		"https://proxy.example.test/api.messages.test/v1", "https://proxy.example.test/api.responses.test/v1",
		"https://gateway.example.test/compatible-extra/v1", "https://gateway.example.test/compat\u0130ble", "https://api.coding.test/v1",
		"https://other.example.test/coding", "http://localhost:11434/v1", "https://my-api.chat.test.example/v1",
		"https://chat.test/v1", "https://api-chat.test/v1", "https://gateway.example.test/compatible/v2", "  ", ""} {
		if claim := registry.Claim(address); claim.Claimed || claim.Mode != provider.ModeChatCompletions {
			t.Errorf("Claim(%q) = %q (claimed %v), want the unclaimed chat completions answer", address, claim.Mode, claim.Claimed)
		}
	}
	if claim := registry.Claim("https://api.messages.test/v1"); claim.Kind.Name != "messages" {
		t.Errorf("Claim names kind %q, want messages", claim.Kind.Name)
	}
	if !registry.Claim("https://signin.responses.test/backend").SignIn || registry.Claim("https://api.responses.test/v1").SignIn {
		t.Error("Claim reports the sign-in backend wrongly")
	}
	if claim := registry.Claim("https://native.example.test/"); claim.Base == nil || claim.Base("https://native.example.test/") !=
		"https://native.example.test/v1beta" {
		t.Error("Claim does not carry the declared base rewrite")
	}
	if registry.Claim("https://api.chat.test/v1").Base != nil {
		t.Error("Claim carries a base rewrite nobody declared")
	}
}

// TestModeAt verifies that only declarations marked Only switch a kind's routes.
func TestModeAt(t *testing.T) {
	specs := declared{}.Specs()
	native, messages := specs[4], specs[2]
	if got := provider.ModeAt("https://native.example.test/v1", messages, native); got != provider.ModeGeminiNative {
		t.Errorf("ModeAt = %q, want %q", got, provider.ModeGeminiNative)
	}
	if got := provider.ModeAt("https://api.messages.test", messages); got != "" {
		t.Errorf("ModeAt = %q for a declaration that is not Only, want empty", got)
	}
}

// TestClaimIgnoresRegistrationOrder verifies that equally specific declarations of two kinds resolve by kind name, so registering the
// plugins in the other order gives every address the same answer.
func TestClaimIgnoresRegistrationOrder(t *testing.T) {
	both := func(address string) bool { return strings.Contains(address, "shared.example.test") }
	first := provider.Spec{Name: "kind-a", Endpoints: []provider.Endpoint{{Match: both, Mode: provider.ModeGeminiNative},
		{Match: both, Base: func(string) string { return "a" }}}}
	second := provider.Spec{Name: "kind-b", Endpoints: []provider.Endpoint{{Match: both, Mode: provider.ModeAnthropicMessages},
		{Match: both, Base: func(string) string { return "b" }}}}
	for _, order := range [][]provider.Spec{{first, second}, {second, first}} {
		var registry provider.Registry
		for _, spec := range order {
			registry.Register(kinds{spec})
		}
		claim := registry.Claim("https://shared.example.test/v1")
		if claim.Kind.Name != "kind-a" || claim.Mode != provider.ModeGeminiNative || claim.Base == nil || claim.Base("") != "a" {
			t.Errorf("registering %s first gave %s (%q), want kind-a's answer", order[0].Name, claim.Kind.Name, claim.Mode)
		}
	}
}

// TestClaimRefusesSharedAddresses verifies that two kinds claiming the same host, domain or path ending is a registration error, while a
// kind repeating its own and private declarations are not.
func TestClaimRefusesSharedAddresses(t *testing.T) {
	for _, shared := range []provider.Endpoint{{Hosts: []string{"API.Shared.test."}, Mode: provider.ModeCodexResponses},
		{Domains: []string{"shared.test"}, Base: func(address string) string { return address }},
		{Paths: []string{"/shared"}, Mode: provider.ModeAnthropicMessages}} {
		var registry provider.Registry
		registry.Register(kinds{{Name: "kind-a", Endpoints: []provider.Endpoint{{Hosts: []string{"api.shared.test"}, Mode: provider.ModeChatCompletions},
			{Domains: []string{"Shared.test"}, Mode: provider.ModeChatCompletions}, {Paths: []string{"/shared"}, Mode: provider.ModeChatCompletions}}}})
		registry.Register(kinds{{Name: "kind-b", Endpoints: []provider.Endpoint{shared}}})
		if !panics(func() { registry.Claim("https://api.shared.test/v1") }) {
			t.Errorf("two kinds claiming %v registered without an error", shared)
		}
	}
	var registry provider.Registry
	registry.Register(kinds{{Name: "kind-a", Endpoints: []provider.Endpoint{{Hosts: []string{"api.shared.test"}, Mode: provider.ModeChatCompletions},
		{Hosts: []string{"api.shared.test"}, Match: func(address string) bool { return strings.HasSuffix(address, "/x") },
			Mode: provider.ModeAnthropicMessages}}}})
	registry.Register(kinds{{Name: "kind-b", Endpoints: []provider.Endpoint{{Hosts: []string{"api.shared.test"}, Mode: provider.ModeGeminiNative,
		Only: true, Private: true}, {Hosts: []string{"api.shared.test"}, SignIn: true}}}})
	if panics(func() { registry.Claim("https://api.shared.test/v1") }) {
		t.Fatal("a kind's own repeated host, or another kind's private or sign-in declaration, was refused")
	}
	if claim := registry.Claim("https://api.shared.test/x"); claim.Kind.Name != "kind-a" || claim.Mode != provider.ModeAnthropicMessages ||
		!claim.SignIn {
		t.Errorf("Claim = %s (%q, sign-in %v), want kind-a's narrower declaration and kind-b's sign-in", claim.Kind.Name, claim.Mode, claim.SignIn)
	}
	if spec, _ := registry.Spec("kind-b"); provider.ModeAt("https://api.shared.test/v1", spec) != provider.ModeGeminiNative {
		t.Error("a private declaration does not switch the kind's own routes")
	}
}

// kinds registers fixed provider specs.
type kinds []provider.Spec

func (k kinds) Specs() []provider.Spec {
	return k
}

// panics reports whether run panics.
func panics(run func()) (panicked bool) {
	defer func() { panicked = recover() != nil }()
	run()
	return false
}
