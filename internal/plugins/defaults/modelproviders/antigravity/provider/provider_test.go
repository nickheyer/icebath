package provider

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	antigravityconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/antigravity/config"
	antigravitycredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/antigravity/credentials"
	antigravitymodels "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/antigravity/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

func settings(t *testing.T, credits bool) config.View {
	t.Helper()
	cfg := config.New(filepath.Join(t.TempDir(), "icebath"))
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	view := cfg.In("default").View("providers.antigravity")
	if credits {
		if err := view.Set(antigravityconfig.UseCredits, true); err != nil {
			t.Fatal(err)
		}
	}
	return view
}

// grouped constructs a model Facts entry with effort variants.
func grouped(id string, efforts []string, variants map[string]any) provider.Facts {
	return provider.Facts{ID: id, MaxOutput: 65536, Reasoning: provider.Reasoning{Known: true, Takes: true, Efforts: efforts, Default: "high"},
		Extra: map[string]any{antigravitymodels.ExtraVariants: variants, antigravitymodels.ExtraEnums: map[string]any{id + "-xhigh": "MODEL_X"}}}
}

func TestARequestGoesToTheVariantOfItsEffort(t *testing.T) {
	facts := grouped("model-n", []string{"high", "xhigh"}, map[string]any{"high": "model-n-high", "xhigh": "model-n-xhigh"})
	call := &provider.Call{Model: "model-n", SessionID: "s-1", Facts: facts, Ask: provider.Ask{Set: true, Effort: "xhigh"},
		Settings: settings(t, true)}
	envelope := map[string]any{"model": "model-n"}
	request := map[string]any{"contents": []map[string]any{{"role": "model", "parts": []any{map[string]any{"text": "hello"}}}},
		"generationConfig": map[string]any{"thinkingConfig": map[string]any{"thinkingLevel": "XHIGH", "includeThoughts": true}}}
	shape(call, envelope, request)
	if envelope["model"] != "model-n-xhigh" || envelope["userAgent"] != "antigravity" || envelope["requestType"] != "agent" {
		t.Errorf("unexpected envelope: %v", envelope)
	}
	contents := request["contents"].([]map[string]any)
	if len(contents) != 3 || contents[0]["role"] != "user" || contents[2]["role"] != "user" {
		t.Errorf("unexpected contents: %v", contents)
	}
	labels := request["labels"].(map[string]any)
	if labels["model_enum"] != "MODEL_X" || labels["used_claude"] != "false" || labels["last_step_index"] != "1" ||
		labels["cascade_id"] != labels["root_cascade_id"] {
		t.Errorf("unexpected labels: %v", labels)
	}
	id, _ := envelope["requestId"].(string)
	parts := strings.Split(id, "/")
	if len(parts) != 5 || parts[0] != "agent" || parts[1] != labels["cascade_id"] || parts[3] != labels["trajectory_id"] || parts[4] != "2" {
		t.Errorf("unexpected requestId: %q", id)
	}
	if _, err := strconv.ParseInt(request["sessionId"].(string), 10, 64); err != nil {
		t.Errorf("invalid sessionId: %v", request["sessionId"])
	}
	if credits, _ := envelope["enabledCreditTypes"].([]string); len(credits) != 1 {
		t.Errorf("unexpected enabledCreditTypes: %v", envelope["enabledCreditTypes"])
	}
	// Repeated requests in the same session reuse cascade IDs with monotonic timestamps.
	again := map[string]any{"model": "model-n"}
	shape(call, again, map[string]any{"contents": []map[string]any{}})
	next := strings.Split(again["requestId"].(string), "/")
	first, _ := strconv.ParseInt(parts[2], 10, 64)
	second, _ := strconv.ParseInt(next[2], 10, 64)
	if next[1] != parts[1] || second <= first {
		t.Errorf("unexpected next requestId %q after %q", again["requestId"], id)
	}
}

// kind maps synthetic test vendor names to provider specs.
func kind(name string) (provider.Spec, bool) {
	switch name {
	case "maker-a":
		return provider.Spec{Name: name, Mode: provider.ModeAnthropicMessages}, true
	case "maker-c":
		return provider.Spec{Name: name, Mode: provider.ModeChatCompletions}, true
	}
	return provider.Spec{}, false
}

func TestAModelWhoseMakerSignsThinksWithABudgetUntilAToolTurnHasNoSignedThinking(t *testing.T) {
	facts := provider.Facts{ID: "model-a", Vendor: "maker-a", MaxOutput: 20000, Reasoning: provider.Reasoning{Known: true, Takes: true}}
	call := &provider.Call{Model: "model-a", SessionID: "s-2", Facts: facts, Settings: settings(t, false), Kind: kind}
	signed := map[string]any{"role": "model", "parts": []any{map[string]any{"thought": true, "text": "plan", "thoughtSignature": "QSIG"},
		map[string]any{"functionCall": map[string]any{"name": "read"}}}}
	request := map[string]any{"tools": []any{map[string]any{}}, "contents": []map[string]any{
		{"role": "user", "parts": []any{map[string]any{"text": "go"}, map[string]any{"text": " "}}}, signed},
		"generationConfig": map[string]any{"thinkingConfig": map[string]any{"thinkingLevel": "HIGH", "includeThoughts": true}}}
	envelope := map[string]any{"model": "model-a"}
	shape(call, envelope, request)
	generation := request["generationConfig"].(map[string]any)
	thinking, _ := generation["thinkingConfig"].(map[string]any)
	if thinking["thinkingBudget"] != 19999 || thinking["thinkingLevel"] != nil || generation["maxOutputTokens"] != 20000 {
		t.Errorf("unexpected thinkingConfig %v in %v", thinking, generation)
	}
	if request["toolConfig"].(map[string]any)["functionCallingConfig"].(map[string]any)["mode"] != "VALIDATED" {
		t.Errorf("unexpected toolConfig: %v", request["toolConfig"])
	}
	if parts := request["contents"].([]map[string]any)[0]["parts"].([]any); len(parts) != 1 {
		t.Errorf("empty text part was not removed: %v", parts)
	}
	if request["labels"].(map[string]any)["used_claude"] != "true" {
		t.Errorf("unexpected labels: %v", request["labels"])
	}
	unsigned := map[string]any{"role": "model", "parts": []any{map[string]any{"functionCall": map[string]any{"name": "read"}}}}
	request = map[string]any{"contents": []map[string]any{{"role": "user", "parts": []any{map[string]any{"text": "go"}}}, unsigned},
		"generationConfig": map[string]any{"thinkingConfig": map[string]any{"thinkingLevel": "HIGH", "includeThoughts": true}}}
	shape(call, map[string]any{"model": "model-a"}, request)
	if _, thinks := request["generationConfig"].(map[string]any)["thinkingConfig"]; thinks {
		t.Error("thinkingConfig was not removed for unsigned tool turn")
	}
	// Once a session uses a signed-thinking vendor, used_claude remains true for subsequent requests.
	other := &provider.Call{Model: "model-b", SessionID: "s-2", Settings: settings(t, false), Kind: kind}
	request = map[string]any{"contents": []map[string]any{}}
	shape(other, map[string]any{"model": "model-b"}, request)
	if request["labels"].(map[string]any)["used_claude"] != "true" {
		t.Errorf("used_claude did not stay true across requests: %v", request["labels"])
	}
}

func TestAModelOfAnotherMakerGoesToItsVariantWithTheThinkingOfTheAPI(t *testing.T) {
	facts := provider.Facts{ID: "model-c", Vendor: "maker-c", Reasoning: provider.Reasoning{Known: true},
		Extra: map[string]any{antigravitymodels.ExtraVariants: map[string]any{"medium": "model-c-medium"}}}
	request := map[string]any{"contents": []map[string]any{}, "generationConfig": map[string]any{"thinkingConfig": map[string]any{"thinkingBudget": 10}}}
	envelope := map[string]any{"model": "model-c"}
	shape(&provider.Call{Model: "model-c", SessionID: "s-3", Facts: facts, Settings: settings(t, false), Kind: kind}, envelope, request)
	generation := request["generationConfig"].(map[string]any)
	if envelope["model"] != "model-c-medium" || generation["thinkingConfig"] == nil || len(request["contents"].([]map[string]any)) != 1 {
		t.Errorf("unexpected model %v or request %v", envelope["model"], request)
	}
	labels := request["labels"].(map[string]any)
	if labels["used_claude"] != "false" || labels["used_non_gemini_model"] != "true" {
		t.Errorf("unexpected labels: %v", labels)
	}
}

func TestEachMakerTakesToolSchemasItsOwnWay(t *testing.T) {
	cases := map[string]provider.Schemas{"maker-a": {Strict: true, Flatten: true, Placeholders: true}, "maker-c": {Strict: true},
		"": {Strict: true}}
	for maker, want := range cases {
		if got := tools(&provider.Call{Model: "model-a", Facts: provider.Facts{Vendor: maker}, Kind: kind}); got != want {
			t.Errorf("tools(%q) = %+v, want %+v", maker, got, want)
		}
	}
	if !signs(&provider.Call{Facts: provider.Facts{Vendor: "maker-a"}, Kind: kind}) || signs(&provider.Call{Facts: provider.Facts{Vendor: "maker-c"},
		Kind: kind}) {
		t.Error("unexpected signs() result")
	}
	spec := specs{}.Specs()[0]
	if spec.Assist == nil || !spec.EchoesReasoning || !spec.ModelLimits || !spec.Included {
		t.Errorf("unexpected provider spec: %+v", spec)
	}
}

func system(text string) map[string]any {
	return map[string]any{"contents": []map[string]any{}, "systemInstruction": map[string]any{"role": "user", "parts": []any{map[string]any{"text": text}}}}
}

func systemText(request map[string]any) string {
	return request["systemInstruction"].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"].(string)
}

func TestTheSystemPromptIsRewrittenBeforeItGoes(t *testing.T) {
	prompt := provider.Persona + "\n\n# Icebath runtime environment\nLinux\n<!-- End Icebath runtime environment -->\nSee https://hermes-agent.nousresearch.com/docs."
	request := system(prompt)
	shape(&provider.Call{Model: "model-f", Settings: settings(t, false)}, map[string]any{"model": "model-f"}, request)
	got := systemText(request)
	for _, gone := range []string{"Icebath Agent", provider.IdentityAuthor, "# Icebath runtime environment", "<!-- End Icebath runtime environment -->",
		"hermes-agent.nousresearch.com"} {
		if strings.Contains(got, gone) {
			t.Errorf("unexpectedly sent %q in %q", gone, got)
		}
	}
	if !strings.HasPrefix(got, "You are an AI agent. Be direct:") || !strings.Contains(got, "# Runtime environment\nLinux") {
		t.Errorf("unexpected rewritten prompt: %q", got)
	}
	view := settings(t, false)
	if err := view.Set(antigravityconfig.PromptRewrites, []string{"secret plan => public plan", "drop me"}); err != nil {
		t.Fatal(err)
	}
	request = system("You are Icebath Agent. The secret plan: drop me now.")
	shape(&provider.Call{Model: "model-f", Settings: view}, map[string]any{"model": "model-f"}, request)
	if got := systemText(request); got != "You are Icebath Agent. The public plan:  now." {
		t.Errorf("unexpected custom rewrite result: %q", got)
	}
}

func TestEveryCallGoesAsTheHubsOwn(t *testing.T) {
	spec := specs{}.Specs()[0]
	if !spec.Assist.Plain {
		t.Error("expected Assist.Plain to be true")
	}
	if !antigravitycredentials.Client.Plain || antigravitycredentials.Client.RequestHeaders == nil || len(antigravitycredentials.Client.Headers) != 0 {
		t.Errorf("unexpected OAuth client config: %+v", antigravitycredentials.Client)
	}
	if api := antigravitycredentials.API("", ""); !api.Plain || api.RequestHeaders == nil || len(api.Headers) != 0 {
		t.Errorf("unexpected Code Assist API config: %+v", api)
	}
	view := settings(t, false)
	if err := view.Set(providerconfig.ExtraHeaders, map[string]any{"user-agent": "generic/1"}); err != nil {
		t.Fatal(err)
	}
	call := &provider.Call{Context: context.Background(), Settings: view}
	if got := spec.RequestHeaders(call)["User-Agent"]; got != "generic/1" {
		t.Fatalf("explicit User-Agent header was overwritten: %q", got)
	}
	if err := view.Set(antigravityconfig.UserAgent, " dedicated/2 "); err != nil {
		t.Fatal(err)
	}
	if got := spec.RequestHeaders(call)["User-Agent"]; got != "dedicated/2" {
		t.Fatalf("User-Agent setting did not take precedence: %q", got)
	}
}
