package provider

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	googleconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/config"
	googlecredentials "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/credentials"
	googlemodels "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/models"
	promptconfig "github.com/lotekrelay/icebath/v2/internal/prompt/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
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
	view := cfg.In("default").View("providers.google")
	if credits {
		if err := view.Set(googleconfig.UseCredits, true); err != nil {
			t.Fatal(err)
		}
	}
	return view
}

// grouped constructs a model Facts entry with effort variants.
func grouped(id string, efforts []string, variants map[string]any) provider.Facts {
	return provider.Facts{ID: id, MaxOutput: 65536, Reasoning: provider.Reasoning{Known: true, Takes: true, Efforts: efforts, Default: "high"},
		Extra: map[string]any{googlemodels.ExtraVariants: variants, googlemodels.ExtraEnums: map[string]any{id + "-xhigh": "MODEL_X"}}}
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
	again := map[string]any{"model": "model-n"}
	shape(call, again, map[string]any{"contents": []map[string]any{}})
	next := strings.Split(again["requestId"].(string), "/")
	first, _ := strconv.ParseInt(parts[2], 10, 64)
	second, _ := strconv.ParseInt(next[2], 10, 64)
	if next[1] != parts[1] || second <= first {
		t.Errorf("unexpected next requestId %q after %q", again["requestId"], id)
	}
}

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
	other := &provider.Call{Model: "model-b", SessionID: "s-2", Settings: settings(t, false), Kind: kind}
	request = map[string]any{"contents": []map[string]any{}}
	shape(other, map[string]any{"model": "model-b"}, request)
	if request["labels"].(map[string]any)["used_claude"] != "true" {
		t.Errorf("used_claude did not stay true across requests: %v", request["labels"])
	}
}

func TestAModelOfAnotherMakerGoesToItsVariantWithTheThinkingOfTheAPI(t *testing.T) {
	facts := provider.Facts{ID: "model-c", Vendor: "maker-c", Reasoning: provider.Reasoning{Known: true},
		Extra: map[string]any{googlemodels.ExtraVariants: map[string]any{"medium": "model-c-medium"}}}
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
}

func system(text string) map[string]any {
	return map[string]any{"contents": []map[string]any{}, "systemInstruction": map[string]any{"role": "user", "parts": []any{map[string]any{"text": text}}}}
}

func TestEveryAntigravityCallGoesAsTheHubsOwn(t *testing.T) {
	spec := specs{}.Specs()[0]
	routed := routeHook(provider.Route{
		Auth:     provider.AuthOAuth,
		BaseURL:  googleconfig.AntigravityBaseURL,
		Resolved: &spec,
	}, config.View{})
	if routed.Resolved.Assist == nil || !routed.Resolved.Assist.Plain || !routed.Resolved.EchoesReasoning || !routed.Resolved.ModelLimits || !routed.Resolved.Included {
		t.Fatalf("unexpected resolved Antigravity spec: %+v", routed.Resolved)
	}
	if client := googlecredentials.Client(); !client.Plain || client.RequestHeaders == nil || len(client.Headers) != 0 {
		t.Errorf("unexpected OAuth client config: %+v", client)
	}
	if api := googlecredentials.API("", ""); !api.Plain || api.RequestHeaders == nil || len(api.Headers) != 0 {
		t.Errorf("unexpected Code Assist API config: %+v", api)
	}
	view := settings(t, false)
	if err := view.Set(providerconfig.ExtraHeaders, map[string]any{"user-agent": "generic/1"}); err != nil {
		t.Fatal(err)
	}
	call := &provider.Call{
		Context:  context.Background(),
		Settings: view,
		Route:    provider.Route{Auth: provider.AuthOAuth, BaseURL: googleconfig.AntigravityBaseURL},
	}
	if got := spec.RequestHeaders(call)["User-Agent"]; got != "generic/1" {
		t.Fatalf("explicit User-Agent header was overwritten: %q", got)
	}
	if err := view.Set(googleconfig.UserAgent, " dedicated/2 "); err != nil {
		t.Fatal(err)
	}
	if got := spec.RequestHeaders(call)["User-Agent"]; got != "dedicated/2" {
		t.Fatalf("User-Agent setting did not take precedence: %q", got)
	}
}

func TestRouteHookSelectsServiceByAccountType(t *testing.T) {
	base := resolve(specs{}.Specs()[0], config.View{})
	view := settings(t, false)

	// AI Studio API key -> ModeGeminiNative + GeminiStudio.
	studio := routeHook(provider.Route{Auth: provider.AuthAPIKey, Mode: base.Mode, BaseURL: googleconfig.BaseURL, Resolved: &base}, view)
	if studio.Mode != provider.ModeGeminiNative || studio.Resolved.GeminiService != provider.GeminiStudio || studio.Resolved.Assist != nil {
		t.Fatalf("studio route = (%q, %+v)", studio.Mode, studio.Resolved)
	}

	// Code Assist OAuth -> ModeGeminiNative + plain Code Assist config.
	ca := routeHook(provider.Route{Auth: provider.AuthOAuth, Mode: base.Mode, BaseURL: googleconfig.CodeAssistBaseURL, Resolved: &base}, view)
	if ca.Mode != provider.ModeGeminiNative || ca.Resolved.Assist == nil || ca.Resolved.Assist.Shape != nil || !ca.Resolved.Included {
		t.Fatalf("codeassist route = (%q, %+v)", ca.Mode, ca.Resolved)
	}

	// Vertex AI IAM -> ModeChatCompletions + GeminiVertex + PlatformVertex.
	vxURL := "https://aiplatform.googleapis.com/v1beta1/projects/p/locations/global/endpoints/openapi"
	vx := routeHook(provider.Route{Auth: provider.AuthGCPOAuth, Mode: base.Mode, BaseURL: vxURL, Resolved: &base}, view)
	if vx.Mode != provider.ModeChatCompletions || vx.Resolved.GeminiService != provider.GeminiVertex ||
		vx.Resolved.MessagesPlatform != provider.PlatformVertex || vx.Resolved.ModelsDevID != "google-vertex" || vx.Resolved.Assist != nil {
		t.Fatalf("vertex route = (%q, %+v)", vx.Mode, vx.Resolved)
	}
}

// Verify that only an Antigravity route goes without icebath's identity, receiving every other part of the prompt, and that a route of
// another account type gets the identity back when the spec it is resolved from was last resolved for Antigravity.
func TestOnlyAnAntigravityRouteGoesWithoutIcebathsIdentity(t *testing.T) {
	base := resolve(specs{}.Specs()[0], config.View{})
	view := settings(t, false)
	antigravity := routeHook(provider.Route{Auth: provider.AuthOAuth, BaseURL: googleconfig.AntigravityBaseURL, Resolved: &base}, view)
	rest := []string{promptconfig.Stable, promptconfig.Project, promptconfig.Kept, promptconfig.Turn}
	if got := provider.PromptParts(nil, antigravity); !slices.Equal(got, rest) {
		t.Fatalf("an Antigravity route receives %v, want every part but the identity", got)
	}
	vertex := "https://aiplatform.googleapis.com/v1beta1/projects/p/locations/global/endpoints/openapi"
	for name, route := range map[string]provider.Route{
		"AI Studio":   {Auth: provider.AuthAPIKey, BaseURL: googleconfig.BaseURL},
		"Code Assist": {Auth: provider.AuthOAuth, BaseURL: googleconfig.CodeAssistBaseURL},
		"Vertex AI":   {Auth: provider.AuthGCPOAuth, BaseURL: vertex},
	} {
		for from, resolved := range map[string]*provider.Spec{"the provider's spec": &base, "an Antigravity route's spec": antigravity.Resolved} {
			route.Resolved = resolved
			if got := provider.PromptParts(nil, routeHook(route, view)); !slices.Equal(got, promptconfig.Parts()) {
				t.Errorf("a %s route resolved from %s receives %v, want every part", name, from, got)
			}
		}
	}
}

// Verify that an Antigravity request opens with Antigravity's own identity section, in one text part with whatever instructions it
// carries, and that a request set to carry icebath's identity keeps that identity and gets no second one.
func TestAnAntigravityRequestWithoutIcebathsIdentityCarriesAntigravitys(t *testing.T) {
	base := resolve(specs{}.Specs()[0], config.View{})
	view := settings(t, false)
	route := routeHook(provider.Route{Provider: googleconfig.Name, Auth: provider.AuthOAuth, BaseURL: googleconfig.AntigravityBaseURL,
		Resolved: &base}, view)
	call := func() *provider.Call {
		return &provider.Call{Model: "model-f", Route: route, Settings: view, Config: view.Config()}
	}
	texts := func(request map[string]any) []string {
		t.Helper()
		instruction, _ := request["systemInstruction"].(map[string]any)
		if instruction["role"] != "user" {
			t.Fatalf("system instruction role = %v, want user", instruction["role"])
		}
		var out []string
		parts, _ := instruction["parts"].([]any)
		for _, raw := range parts {
			part, _ := raw.(map[string]any)
			text, _ := part["text"].(string)
			out = append(out, text)
		}
		return out
	}
	// The section is the client's own, line for line.
	if want := "<identity>\nYou are Antigravity, a powerful agentic AI assistant designed by the Google Deepmind team.\n" +
		"You are working with a USER to solve their task.\nThe USER will send you requests, which you must always prioritize addressing. " +
		"User requests are enclosed within <USER_REQUEST> tags.\n</identity>"; identity != want {
		t.Errorf("identity section = %q, want %q", identity, want)
	}
	// With no instructions at all the request still says who it is.
	bare := map[string]any{"contents": []map[string]any{}}
	shape(call(), map[string]any{"model": "model-f"}, bare)
	if got := texts(bare); !slices.Equal(got, []string{identity}) {
		t.Errorf("system instruction of a request with none = %q, want Antigravity's identity", got)
	}
	// What the request does carry follows the identity after one newline, in the same part. A part that says nothing adds nothing.
	told := system("# Working rules\nBe brief.")
	instruction := told["systemInstruction"].(map[string]any)
	instruction["parts"] = append(instruction["parts"].([]any), map[string]any{"text": " \n"}, map[string]any{"text": "Answer in French."})
	shape(call(), map[string]any{"model": "model-f"}, told)
	if got := texts(told); !slices.Equal(got, []string{identity + "\n# Working rules\nBe brief.\nAnswer in French."}) {
		t.Errorf("system instruction = %q, want Antigravity's identity ahead of the instructions in one part", got)
	}
	// Naming the identity part sends icebath's identity as it is, and no other.
	if err := view.Set(providerconfig.PromptParts, []string{promptconfig.Identity}); err != nil {
		t.Fatal(err)
	}
	own := system(provider.Persona)
	shape(call(), map[string]any{"model": "model-f"}, own)
	if got := texts(own); !slices.Equal(got, []string{provider.Persona}) {
		t.Errorf("system instruction with the identity part named = %q, want only icebath's identity, untouched", got)
	}
	// A request that does not go through Antigravity is given no identity.
	plain := system("Answer in French.")
	shape(&provider.Call{Model: "model-f", Settings: view}, map[string]any{"model": "model-f"}, plain)
	if got := texts(plain); !slices.Equal(got, []string{"Answer in French."}) {
		t.Errorf("system instruction of a request off Antigravity = %q, want it untouched", got)
	}
}

// Verify that what the user says goes out inside the tags Antigravity's identity section names, one enclosed part a turn, and that
// tool results, turns that say nothing and the model's own turns are left alone, as is every turn once icebath's identity is sent.
func TestAnAntigravityRequestEnclosesWhatTheUserSays(t *testing.T) {
	base := resolve(specs{}.Specs()[0], config.View{})
	view := settings(t, false)
	route := routeHook(provider.Route{Provider: googleconfig.Name, Auth: provider.AuthOAuth, BaseURL: googleconfig.AntigravityBaseURL,
		Resolved: &base}, view)
	text := func(said string) map[string]any { return map[string]any{"text": said} }
	picture := map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": "AAAA"}}
	result := map[string]any{"functionResponse": map[string]any{"name": "tool_a", "response": map[string]any{"output": "done"}}}
	conversation := func() map[string]any {
		return map[string]any{"contents": []map[string]any{
			{"role": "user", "parts": []any{text("First line."), picture, text("  "), text("Second line.")}},
			{"role": "model", "parts": []any{text("On it."), map[string]any{"functionCall": map[string]any{"name": "tool_a"}}}},
			{"role": "user", "parts": []any{result, text("Left as it is.")}},
			{"role": "model", "parts": []any{text("Done.")}},
			{"role": "user", "parts": []any{picture}},
			{"role": "user", "parts": []any{text(" ")}},
			{"role": "user", "parts": []any{text("Thanks.")}},
		}}
	}
	parts := func(request map[string]any, turn int) []any {
		t.Helper()
		contents, _ := request["contents"].([]map[string]any)
		if turn >= len(contents) {
			t.Fatalf("request has %d turns, want more than %d", len(contents), turn)
		}
		list, _ := contents[turn]["parts"].([]any)
		return list
	}
	request := conversation()
	shape(&provider.Call{Model: "model-f", Route: route, Settings: view, Config: view.Config()}, map[string]any{"model": "model-f"}, request)
	for turn, want := range map[int][]any{
		0: {text("<USER_REQUEST>\nFirst line.\nSecond line.\n</USER_REQUEST>"), picture},
		1: {text("On it."), map[string]any{"functionCall": map[string]any{"name": "tool_a"}}},
		2: {result, text("Left as it is.")},
		3: {text("Done.")},
		4: {picture},
		5: {text(" ")},
		6: {text("<USER_REQUEST>\nThanks.\n</USER_REQUEST>")},
	} {
		if got := parts(request, turn); !reflect.DeepEqual(got, want) {
			t.Errorf("turn %d = %v, want %v", turn, got, want)
		}
	}
	// A request carrying icebath's own identity does not tell the model of the tags, so nothing is enclosed in them.
	if err := view.Set(providerconfig.PromptParts, []string{promptconfig.Identity, promptconfig.Stable}); err != nil {
		t.Fatal(err)
	}
	request = conversation()
	shape(&provider.Call{Model: "model-f", Route: route, Settings: view, Config: view.Config()}, map[string]any{"model": "model-f"}, request)
	if got, want := parts(request, 0), parts(conversation(), 0); !reflect.DeepEqual(got, want) {
		t.Errorf("first turn with icebath's identity sent = %v, want %v", got, want)
	}
	if got := parts(request, 6); !reflect.DeepEqual(got, []any{text("Thanks.")}) {
		t.Errorf("last turn with icebath's identity sent = %v, want it untouched", got)
	}
}

// Verify that the Google kind owns the hosts its accounts send requests to, every Vertex AI host included, and no address that names one
// of them only in its path or under another domain.
func TestTheGoogleKindOwnsTheHostsItsAccountsUse(t *testing.T) {
	registry := &provider.Registry{}
	Register(registry)
	spec := specs{}.Specs()[0]
	for address, want := range map[string]bool{
		googleconfig.BaseURL:            true,
		googleconfig.CodeAssistBaseURL:  true,
		googleconfig.AntigravityBaseURL: true,
		googleconfig.VertexBaseURL:      true,
		"https://us-central1-aiplatform.googleapis.com/v1beta1/projects/p/locations/us-central1/publishers/google": true,
		"https://aiplatform.eu.rep.googleapis.com/v1beta1/projects/p/locations/eu/endpoints/openapi":               true,
		"https://proxy.example.test/aiplatform.googleapis.com/v1":                                                  false,
		"https://aiplatform.googleapis.com.example.test/v1":                                                        false,
		"https://cloudcode-pa.googleapis.com.example.test":                                                         false,
		"https://proxy.example.test/daily-cloudcode-pa.googleapis.com":                                             false,
	} {
		if got := spec.Owns(address); got != want {
			t.Errorf("Owns(%q) = %v, want %v", address, got, want)
		}
		claimed, ok := registry.ByHost(address)
		if got := ok && claimed.Name == googleconfig.Name; got != want {
			t.Errorf("ByHost(%q) = %q (found %v), want the Google kind %v", address, claimed.Name, ok, want)
		}
	}
}

// Verify that the account a Google OAuth route was resolved for decides whether its requests go as Antigravity's or as Code Assist's,
// whatever address the route was given, that only a route without a stored account goes by the Antigravity host, and that the decision
// never carries over from the spec the route was last resolved with.
func TestAnAccountKeepsItsKindOfRequestsOnAnyAddress(t *testing.T) {
	view := settings(t, false)
	for name, kind := range map[string]string{"account-a": googleconfig.TypeAntigravity, "account-c": googleconfig.TypeCodeAssist} {
		if err := view.View(providerconfig.Accounts).View(name).Set(googleconfig.AccountType, kind); err != nil {
			t.Fatal(err)
		}
	}
	if err := view.Set(googleconfig.UserAgent, "agent-a/1"); err != nil {
		t.Fatal(err)
	}
	spec := specs{}.Specs()[0]
	base := resolve(spec, view)
	last := routeHook(provider.Route{Provider: googleconfig.Name, Account: "account-a", Auth: provider.AuthOAuth,
		BaseURL: googleconfig.AntigravityBaseURL, Resolved: &base}, view)
	for _, test := range []struct {
		account, address string
		want             bool
	}{
		{"account-a", "https://proxy.example.test", true},
		{"account-a", googleconfig.CodeAssistBaseURL, true},
		{"account-c", googleconfig.AntigravityBaseURL, false},
		{"account-c", "https://proxy.example.test", false},
		{"", googleconfig.AntigravityBaseURL, true},
		{"", "https://proxy.example.test", false},
		{"account-gone", googleconfig.CodeAssistBaseURL, false},
	} {
		for from, resolved := range map[string]*provider.Spec{"the provider's spec": &base, "an Antigravity route's spec": last.Resolved} {
			route := routeHook(provider.Route{Provider: googleconfig.Name, Account: test.account, Auth: provider.AuthOAuth,
				BaseURL: test.address, Resolved: resolved}, view)
			if route.Resolved == nil || route.Resolved.Assist == nil {
				t.Fatalf("account %q at %s resolved from %s has no Code Assist settings", test.account, test.address, from)
			}
			if got := route.Resolved.Assist == antigravityAssist; got != test.want {
				t.Errorf("account %q at %s resolved from %s goes as Antigravity's: %v, want %v", test.account, test.address, from, got,
					test.want)
			}
			if got := slices.Contains(route.Resolved.PromptRefused, promptconfig.Identity); got != test.want {
				t.Errorf("account %q at %s resolved from %s leaves out icebath's identity: %v, want %v", test.account, test.address,
					from, got, test.want)
			}
			call := &provider.Call{Context: context.Background(), Config: view.Config(), Settings: view, Route: route}
			agent, sent := spec.RequestHeaders(call)["User-Agent"]
			if sent != test.want || test.want && agent != "agent-a/1" {
				t.Errorf("account %q at %s resolved from %s sends User-Agent %q (%v), want Antigravity's only on its routes", test.account,
					test.address, from, agent, sent)
			}
		}
	}
}

// Verify that every Vertex AI address the Google kind resolves for speaks Vertex AI's variant of the Messages format, native addresses
// included, and that an AI Studio address speaks the plain one.
func TestVertexAddressesSpeakVertexMessages(t *testing.T) {
	spec := specs{}.Specs()[0]
	view := settings(t, false)
	for address, want := range map[string]string{
		googleconfig.BaseURL: "",
		"https://us-east5-aiplatform.googleapis.com/v1/projects/p/locations/us-east5":                           provider.PlatformVertex,
		"https://aiplatform.us.rep.googleapis.com/v1/projects/p/locations/us/publishers/google":                 provider.PlatformVertex,
		"https://aiplatform.googleapis.com/v1beta1/projects/p/locations/global/endpoints/openapi":               provider.PlatformVertex,
		"https://europe-west4-aiplatform.googleapis.com/v1/projects/p/locations/europe-west4/publishers/google": provider.PlatformVertex,
	} {
		spec.BaseURL = address
		resolved := resolve(spec, view)
		if resolved.MessagesPlatform != want {
			t.Errorf("resolve(%q) speaks Messages platform %q, want %q", address, resolved.MessagesPlatform, want)
		}
		keyed := routeHook(provider.Route{Auth: provider.AuthAPIKey, Mode: resolved.Mode, BaseURL: address, Resolved: &resolved}, view)
		if keyed.Resolved.MessagesPlatform != want {
			t.Errorf("an API key route to %q speaks Messages platform %q, want %q", address, keyed.Resolved.MessagesPlatform, want)
		}
	}
}
