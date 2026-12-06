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

// Facts of a model whose variants are by effort
func grouped(id string, efforts []string, variants map[string]any) provider.Facts {
	return provider.Facts{ID: id, MaxOutput: 65536, Reasoning: provider.Reasoning{Known: true, Takes: true, Efforts: efforts, Default: "high"},
		Extra: map[string]any{antigravitymodels.ExtraVariants: variants, antigravitymodels.ExtraEnums: map[string]any{id + "-xhigh": "MODEL_X"}}}
}

func TestAGeminiRequestGoesToTheVariantOfItsEffort(t *testing.T) {
	facts := grouped("gemini-4-neon", []string{"high", "xhigh"}, map[string]any{"high": "gemini-4-neon-high", "xhigh": "gemini-4-neon-xhigh"})
	call := &provider.Call{Model: "gemini-4-neon", SessionID: "s-1", Facts: facts, Ask: provider.Ask{Set: true, Effort: "xhigh"},
		Settings: settings(t, true)}
	envelope := map[string]any{"model": "gemini-4-neon"}
	request := map[string]any{"contents": []map[string]any{{"role": "model", "parts": []any{map[string]any{"text": "hello"}}}},
		"generationConfig": map[string]any{"thinkingConfig": map[string]any{"thinkingLevel": "XHIGH", "includeThoughts": true}}}
	shape(call, envelope, request)
	if envelope["model"] != "gemini-4-neon-xhigh" || envelope["userAgent"] != "antigravity" || envelope["requestType"] != "agent" {
		t.Errorf("the envelope is %v", envelope)
	}
	contents := request["contents"].([]map[string]any)
	if len(contents) != 3 || contents[0]["role"] != "user" || contents[2]["role"] != "user" {
		t.Errorf("the turns are %v", contents)
	}
	labels := request["labels"].(map[string]any)
	if labels["model_enum"] != "MODEL_X" || labels["used_claude"] != "false" || labels["last_step_index"] != "1" ||
		labels["cascade_id"] != labels["root_cascade_id"] {
		t.Errorf("the labels are %v", labels)
	}
	id, _ := envelope["requestId"].(string)
	parts := strings.Split(id, "/")
	if len(parts) != 5 || parts[0] != "agent" || parts[1] != labels["cascade_id"] || parts[3] != labels["trajectory_id"] || parts[4] != "2" {
		t.Errorf("the request id is %q", id)
	}
	if _, err := strconv.ParseInt(request["sessionId"].(string), 10, 64); err != nil {
		t.Errorf("the session id is %v", request["sessionId"])
	}
	if credits, _ := envelope["enabledCreditTypes"].([]string); len(credits) != 1 {
		t.Errorf("the credits asked for are %v", envelope["enabledCreditTypes"])
	}
	// The same session keeps its ids, its requests going out in order
	again := map[string]any{"model": "gemini-4-neon"}
	shape(call, again, map[string]any{"contents": []map[string]any{}})
	next := strings.Split(again["requestId"].(string), "/")
	first, _ := strconv.ParseInt(parts[2], 10, 64)
	second, _ := strconv.ParseInt(next[2], 10, 64)
	if next[1] != parts[1] || second <= first {
		t.Errorf("the session's next request id is %q after %q", again["requestId"], id)
	}
}

func TestAClaudeRequestThinksWithABudgetUntilAToolTurnHasNoSignedThinking(t *testing.T) {
	facts := provider.Facts{ID: "claude-opus-5-5", MaxOutput: 20000, Reasoning: provider.Reasoning{Known: true, Takes: true}}
	call := &provider.Call{Model: "claude-opus-5-5", SessionID: "s-2", Facts: facts, Settings: settings(t, false)}
	signed := map[string]any{"role": "model", "parts": []any{map[string]any{"thought": true, "text": "plan", "thoughtSignature": "QSIG"},
		map[string]any{"functionCall": map[string]any{"name": "read"}}}}
	request := map[string]any{"tools": []any{map[string]any{}}, "contents": []map[string]any{
		{"role": "user", "parts": []any{map[string]any{"text": "go"}, map[string]any{"text": " "}}}, signed},
		"generationConfig": map[string]any{"thinkingConfig": map[string]any{"thinkingLevel": "HIGH", "includeThoughts": true}}}
	envelope := map[string]any{"model": "claude-opus-5-5"}
	shape(call, envelope, request)
	generation := request["generationConfig"].(map[string]any)
	thinking, _ := generation["thinkingConfig"].(map[string]any)
	if thinking["thinkingBudget"] != 19999 || thinking["thinkingLevel"] != nil || generation["maxOutputTokens"] != 20000 {
		t.Errorf("Claude thinks with %v under %v", thinking, generation)
	}
	if request["toolConfig"].(map[string]any)["functionCallingConfig"].(map[string]any)["mode"] != "VALIDATED" {
		t.Errorf("the tool config is %v", request["toolConfig"])
	}
	if parts := request["contents"].([]map[string]any)[0]["parts"].([]any); len(parts) != 1 {
		t.Errorf("an empty text part was kept: %v", parts)
	}
	if request["labels"].(map[string]any)["used_claude"] != "true" {
		t.Errorf("the labels are %v", request["labels"])
	}
	unsigned := map[string]any{"role": "model", "parts": []any{map[string]any{"functionCall": map[string]any{"name": "read"}}}}
	request = map[string]any{"contents": []map[string]any{{"role": "user", "parts": []any{map[string]any{"text": "go"}}}, unsigned},
		"generationConfig": map[string]any{"thinkingConfig": map[string]any{"thinkingLevel": "HIGH", "includeThoughts": true}}}
	shape(call, map[string]any{"model": "claude-opus-5-5"}, request)
	if _, thinks := request["generationConfig"].(map[string]any)["thinkingConfig"]; thinks {
		t.Error("Claude thinks beside a tool turn with no signed thinking")
	}
	// Once a session used Claude it says so, whatever model it uses next
	gemini := &provider.Call{Model: "gemini-3-flash", SessionID: "s-2", Settings: settings(t, false)}
	request = map[string]any{"contents": []map[string]any{}}
	shape(gemini, map[string]any{"model": "gemini-3-flash"}, request)
	if request["labels"].(map[string]any)["used_claude"] != "true" {
		t.Errorf("a session that used Claude says %v", request["labels"])
	}
}

func TestAGPTRequestTakesItsEffortFromItsID(t *testing.T) {
	facts := provider.Facts{ID: "gpt-oss-120b", Reasoning: provider.Reasoning{Known: true},
		Extra: map[string]any{antigravitymodels.ExtraVariants: map[string]any{"medium": "gpt-oss-120b-medium"}}}
	request := map[string]any{"contents": []map[string]any{}, "generationConfig": map[string]any{"thinkingConfig": map[string]any{"thinkingBudget": 10}}}
	envelope := map[string]any{"model": "gpt-oss-120b"}
	shape(&provider.Call{Model: "gpt-oss-120b", Facts: facts, Settings: settings(t, false)}, envelope, request)
	if envelope["model"] != "gpt-oss-120b-medium" || request["generationConfig"].(map[string]any)["thinkingConfig"] != nil {
		t.Errorf("GPT-OSS is %v with %v", envelope["model"], request["generationConfig"])
	}
}

func TestEachFamilyTakesToolSchemasItsOwnWay(t *testing.T) {
	cases := map[string]provider.Schemas{"claude-opus-5-5": {Strict: true, Flatten: true, Placeholders: true},
		"gemini-3.1-pro": {Strict: true, Placeholders: true}, "gemini-3-flash": {Strict: true}}
	for model, want := range cases {
		if got := tools(&provider.Call{Model: model}); got != want {
			t.Errorf("%s takes %+v, not %+v", model, got, want)
		}
	}
	if !claude(&provider.Call{Model: "claude-sonnet-4-6"}) || claude(&provider.Call{Model: "gemini-3-flash"}) {
		t.Error("the models that take their thinking back are wrong")
	}
	spec := specs{}.Specs()[0]
	if spec.Assist == nil || !spec.EchoesReasoning || !spec.ModelLimits || !spec.Included {
		t.Errorf("the kind is %+v", spec)
	}
}

func system(text string) map[string]any {
	return map[string]any{"contents": []map[string]any{}, "systemInstruction": map[string]any{"role": "user", "parts": []any{map[string]any{"text": text}}}}
}

func systemText(request map[string]any) string {
	return request["systemInstruction"].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"].(string)
}

func TestTheSystemPromptIsRewrittenBeforeItGoes(t *testing.T) {
	prompt := provider.Identity + "\n\n# Icebath runtime environment\nLinux\n<!-- End Icebath runtime environment -->\nSee https://hermes-agent.nousresearch.com/docs."
	request := system(prompt)
	shape(&provider.Call{Model: "gemini-3-flash", Settings: settings(t, false)}, map[string]any{"model": "gemini-3-flash"}, request)
	got := systemText(request)
	for _, gone := range []string{"Icebath Agent", provider.IdentityAuthor, "# Icebath runtime environment", "<!-- End Icebath runtime environment -->",
		"hermes-agent.nousresearch.com"} {
		if strings.Contains(got, gone) {
			t.Errorf("%q was sent in %q", gone, got)
		}
	}
	if !strings.HasPrefix(got, "You are an AI agent. Be direct:") || !strings.Contains(got, "# Runtime environment\nLinux") {
		t.Errorf("the prompt went as %q", got)
	}
	view := settings(t, false)
	if err := view.Set(antigravityconfig.PromptRewrites, []string{"secret plan => public plan", "drop me"}); err != nil {
		t.Fatal(err)
	}
	request = system("You are Icebath Agent. The secret plan: drop me now.")
	shape(&provider.Call{Model: "gemini-3-flash", Settings: view}, map[string]any{"model": "gemini-3-flash"}, request)
	if got := systemText(request); got != "You are Icebath Agent. The public plan:  now." {
		t.Errorf("the rewrites set gave %q", got)
	}
}

func TestEveryCallGoesAsTheHubsOwn(t *testing.T) {
	spec := specs{}.Specs()[0]
	if !spec.Assist.Plain {
		t.Error("the requests are not plain")
	}
	if !antigravitycredentials.Client.Plain || antigravitycredentials.Client.RequestHeaders == nil || len(antigravitycredentials.Client.Headers) != 0 {
		t.Errorf("the sign-in's client is %+v", antigravitycredentials.Client)
	}
	if api := antigravitycredentials.API("", ""); !api.Plain || api.RequestHeaders == nil || len(api.Headers) != 0 {
		t.Errorf("the setup calls are %+v", api)
	}
	view := settings(t, false)
	if err := view.Set(providerconfig.ExtraHeaders, map[string]any{"user-agent": "generic/1"}); err != nil {
		t.Fatal(err)
	}
	call := &provider.Call{Context: context.Background(), Settings: view}
	if got := spec.RequestHeaders(call)["User-Agent"]; got != "generic/1" {
		t.Fatalf("the explicit provider header was replaced: %q", got)
	}
	if err := view.Set(antigravityconfig.UserAgent, " dedicated/2 "); err != nil {
		t.Fatal(err)
	}
	if got := spec.RequestHeaders(call)["User-Agent"]; got != "dedicated/2" {
		t.Fatalf("the dedicated setting did not take precedence: %q", got)
	}
}
