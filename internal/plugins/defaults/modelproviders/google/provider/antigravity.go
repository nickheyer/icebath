package provider

import (
	"cmp"
	"context"
	"fmt"
	"hash/fnv"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/codeassist"
	googleconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/config"
	googlecredentials "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/credentials"
	googlemodels "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/models"
	promptconfig "github.com/lotekrelay/icebath/v2/internal/prompt/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

// identity is the section Antigravity's own client opens its system prompt with, as worded under the generic-system-prompt experiment
// Google's server switches on. The client's template marks these lines as mirrored in the abuse configuration of the service that
// answers the request, so they go out whole and unchanged.
const identity = "<identity>\n" +
	"You are Antigravity, a powerful agentic AI assistant designed by the Google Deepmind team.\n" +
	"You are working with a USER to solve their task.\n" +
	"The USER will send you requests, which you must always prioritize addressing. User requests are enclosed within " + requestOpen + " tags.\n" +
	"</identity>"

// The tags Antigravity's client encloses a user request in, as its identity section tells the model.
const (
	requestOpen  = "<USER_REQUEST>"
	requestClose = "</USER_REQUEST>"
)

// native reports whether the request goes as Antigravity's own client would send it: with Antigravity's identity in place of
// icebath's, which the service refuses. It does not once the provider's System prompt setting names icebath's identity.
func native(call *provider.Call) bool {
	return !slices.Contains(provider.PromptParts(call.Config, call.Route), promptconfig.Identity)
}

// identify opens the system prompt with Antigravity's identity section. The parts of icebath's prompt the route receives follow it
// after the single newline the client puts between its own sections, in the one text part the client sends.
func identify(request map[string]any) {
	system, _ := request["systemInstruction"].(map[string]any)
	if system == nil {
		system = map[string]any{"role": "user"}
		request["systemInstruction"] = system
	}
	texts := []string{identity}
	var others []any
	parts, _ := system["parts"].([]any)
	for _, raw := range parts {
		if text, ok := plain(raw); !ok {
			others = append(others, raw)
		} else if strings.TrimSpace(text) != "" {
			texts = append(texts, text)
		}
	}
	system["parts"] = append([]any{map[string]any{"text": strings.Join(texts, "\n")}}, others...)
}

// plain returns the text of a part that holds nothing but text.
func plain(raw any) (string, bool) {
	part, _ := raw.(map[string]any)
	text, ok := part["text"].(string)
	return text, ok && len(part) == 1
}

// enclose wraps what the user says in each turn in the tags the identity section names, as Antigravity's client does. A turn's text
// parts become one enclosed part where the first of them stood, joined by newlines, and its other parts stay where they are. A turn
// of tool results, or one that says nothing, is left as it is.
func enclose(request map[string]any) {
	contents, _ := request["contents"].([]map[string]any)
	for _, content := range contents {
		if content["role"] != "user" {
			continue
		}
		parts, _ := content["parts"].([]any)
		var texts []string
		kept := make([]any, 0, len(parts))
		at, results := -1, false
		for _, raw := range parts {
			part, _ := raw.(map[string]any)
			results = results || part["functionResponse"] != nil
			text, ok := plain(raw)
			if !ok {
				kept = append(kept, raw)
				continue
			}
			if strings.TrimSpace(text) == "" {
				continue
			}
			if at < 0 {
				at = len(kept)
				kept = append(kept, nil)
			}
			texts = append(texts, text)
		}
		if at < 0 || results {
			continue
		}
		kept[at] = map[string]any{"text": requestOpen + "\n" + strings.Join(texts, "\n") + "\n" + requestClose}
		content["parts"] = kept
	}
}

// own is the vendor name for Google's own models.
const own = "google"

// signs reports whether the model requires signed thinking blocks.
func signs(call *provider.Call) bool {
	return googlemodels.Signs(call.Facts.Vendor, call.Kind)
}

// foreign reports whether the model comes from a third-party vendor.
func foreign(call *provider.Call) bool {
	maker := strings.TrimSpace(call.Facts.Vendor)
	return maker != "" && !strings.EqualFold(maker, own)
}

// tools configures strict schema validation, flattening, and placeholders for signed-thinking models.
func tools(call *provider.Call) provider.Schemas {
	signed := signs(call)
	return provider.Schemas{Strict: true, Flatten: signed, Placeholders: signed}
}

// budgets returns the thinking token budget of an effort level for signed-thinking models, or 0 for an unknown level.
func budgets(level string) int {
	switch level {
	case "minimal":
		return 1024
	case "low":
		return 4096
	case "medium":
		return 16384
	case "high":
		return 32768
	case "xhigh":
		return 49152
	case "max":
		return 63999
	}
	return 0
}

// leastBudget is the minimum thinking budget allowed. Lower values disable thinking.
const leastBudget = 1024

// shape adapts a Code Assist request for Antigravity, selecting the model variant, thinking config, tool validation, and session metadata.
func shape(call *provider.Call, envelope, request map[string]any) {
	asked, _ := envelope["model"].(string)
	effort := call.Facts.Reasoned(call.Ask, provider.GeminiFields).Effort
	wire := googlemodels.Variant(call.Facts, asked, cmp.Or(effort, call.Facts.Reasoning.Default))
	envelope["model"] = wire
	generation, _ := request["generationConfig"].(map[string]any)
	if generation == nil {
		generation = map[string]any{}
		request["generationConfig"] = generation
	}
	if native(call) {
		identify(request)
		enclose(request)
	}
	signed := signs(call)
	if signed {
		signedThinking(call, request, generation)
		validated(request, generation)
		dropEmpty(request)
	} else {
		bookend(request)
	}
	conversation(call, envelope, request, wire, signed)
	if call.Settings.GetBool(googleconfig.UseCredits) {
		envelope["enabledCreditTypes"] = []string{codeassist.OneCredits}
	}
}

// signedThinking converts thinkingLevel to a capped thinkingBudget, or omits it when below leastBudget or when tool turns lack signatures.
func signedThinking(call *provider.Call, request, generation map[string]any) {
	thinking, ok := generation["thinkingConfig"].(map[string]any)
	if !ok {
		return
	}
	most := call.Facts.MaxOutput
	if cap, ok := generation["maxOutputTokens"].(int); ok && cap > 0 {
		most = cap
	} else if most > 0 {
		generation["maxOutputTokens"] = most
	}
	if include, _ := thinking["includeThoughts"].(bool); !include && thinking["thinkingBudget"] == 0 {
		delete(generation, "thinkingConfig")
		return
	}
	budget, _ := thinking["thinkingBudget"].(int)
	if level, ok := thinking["thinkingLevel"].(string); ok {
		budget = budgets(strings.ToLower(level))
		delete(thinking, "thinkingLevel")
	}
	if budget == 0 {
		budget = budgets("high")
	}
	if most > 0 {
		budget = min(budget, most-1)
	}
	if budget < leastBudget || unsignedCalls(request) {
		delete(generation, "thinkingConfig")
		return
	}
	thinking["thinkingBudget"], thinking["includeThoughts"] = budget, true
}

// unsignedCalls reports whether any model turn contains a functionCall without a signed thought.
func unsignedCalls(request map[string]any) bool {
	contents, _ := request["contents"].([]map[string]any)
	for _, content := range contents {
		if content["role"] != "model" {
			continue
		}
		parts, _ := content["parts"].([]any)
		calls, signed := false, false
		for _, raw := range parts {
			part, _ := raw.(map[string]any)
			if part["functionCall"] != nil {
				calls = true
			}
			if thought, _ := part["thought"].(bool); thought && part["thoughtSignature"] != nil {
				signed = true
			}
		}
		if calls && !signed {
			return true
		}
	}
	return false
}

// validated enables VALIDATED function calling mode unless tools are absent or JSON output is requested.
func validated(request, generation map[string]any) {
	if request["tools"] == nil || generation["responseMimeType"] != nil {
		return
	}
	config, _ := request["toolConfig"].(map[string]any)
	calling, _ := config["functionCallingConfig"].(map[string]any)
	if calling["mode"] == "NONE" {
		return
	}
	request["toolConfig"] = map[string]any{"functionCallingConfig": map[string]any{"mode": "VALIDATED"}}
}

// dropEmpty removes blank text parts and any turns left empty, which signed-thinking models reject.
func dropEmpty(request map[string]any) {
	contents, _ := request["contents"].([]map[string]any)
	kept := contents[:0]
	for _, content := range contents {
		parts, _ := content["parts"].([]any)
		parts = slices.DeleteFunc(slices.Clone(parts), func(raw any) bool {
			part, _ := raw.(map[string]any)
			text, isText := part["text"].(string)
			return isText && strings.TrimSpace(text) == "" && len(part) == 1
		})
		if len(parts) > 0 {
			content["parts"] = parts
			kept = append(kept, content)
		}
	}
	request["contents"] = kept
}

// bookend ensures non-signed models start and end contents with user turns.
func bookend(request map[string]any) {
	contents, _ := request["contents"].([]map[string]any)
	pad := func() map[string]any {
		return map[string]any{"role": "user", "parts": []any{map[string]any{"text": " "}}}
	}
	if len(contents) == 0 || contents[0]["role"] != "user" {
		contents = append([]map[string]any{pad()}, contents...)
	}
	if contents[len(contents)-1]["role"] != "user" {
		contents = append(contents, pad())
	}
	request["contents"] = contents
}

// UUID v5 namespace for deriving deterministic cascade and trajectory IDs: 4f0c3f86-9a5e-4c84-9a4b-5d1ad5a7e0c2.
var conversations = uuid.UUID{0x4f, 0x0c, 0x3f, 0x86, 0x9a, 0x5e, 0x4c, 0x84, 0x9a, 0x4b, 0x5d, 0x1a, 0xd5, 0xa7, 0xe0, 0xc2}

// Per-session request tracking state.
type kept struct {
	last           int64
	signed, others bool
}

// held tracks request state per session under keptMu. The map is made on the first request.
var (
	keptMu sync.Mutex
	held   map[string]*kept
)

// heldMost caps the in-memory session cache size.
const heldMost = 4096

// conversation attaches Antigravity cascade, trajectory, session, and label metadata to the request.
func conversation(call *provider.Call, envelope, request map[string]any, wire string, signed bool) {
	session := strings.TrimSpace(call.SessionID)
	if session == "" {
		session = uuid.NewString()
	}
	cascade := uuid.NewSHA1(conversations, []byte("cascade:"+session)).String()
	trajectory := uuid.NewSHA1(conversations, []byte("trajectory:"+session)).String()
	step := steps(request)
	keptMu.Lock()
	state := held[session]
	if state == nil {
		if held == nil {
			held = map[string]*kept{}
		}
		if len(held) >= heldMost {
			clear(held)
		}
		state = &kept{}
		held[session] = state
	}
	at := max(time.Now().UnixMilli(), state.last+1)
	state.last = at
	state.signed = state.signed || signed
	state.others = state.others || signed || foreign(call)
	usedSigned, usedOthers := state.signed, state.others
	keptMu.Unlock()
	hash := fnv.New64a()
	hash.Write([]byte(cascade))
	turns := 0
	contents, _ := request["contents"].([]map[string]any)
	for _, content := range contents {
		if content["role"] == "user" {
			turns++
		}
	}
	requestType := "agent"
	if slices.Contains(call.Facts.Outputs, "image") {
		requestType = "image_gen"
		envelope["requestId"] = fmt.Sprintf("image_gen/%d/%s/0", at, uuid.NewString())
	} else {
		envelope["requestId"] = fmt.Sprintf("agent/%s/%d/%s/%d", cascade, at, trajectory, step+1)
	}
	envelope["userAgent"], envelope["requestType"] = "antigravity", requestType
	request["sessionId"] = strconv.FormatInt(int64(hash.Sum64()), 10)
	labels := map[string]any{
		"cascade_id":               cascade,
		"root_cascade_id":          cascade,
		"trajectory_id":            trajectory,
		"last_step_index":          strconv.Itoa(step),
		"request_id":               fmt.Sprintf("%s-%d", trajectory, turns),
		"used_claude":              strconv.FormatBool(usedSigned),
		"used_claude_conservative": strconv.FormatBool(usedSigned),
		"used_non_gemini_model":    strconv.FormatBool(usedOthers),
	}
	if enum := googlemodels.Enum(call.Facts, wire); enum != "" {
		labels["model_enum"] = enum
	}
	request["labels"] = labels
}

// steps counts non-empty model turns and function responses in the conversation.
func steps(request map[string]any) int {
	contents, _ := request["contents"].([]map[string]any)
	n := 0
	for _, content := range contents {
		parts, _ := content["parts"].([]any)
		if content["role"] == "model" && len(parts) > 0 {
			n++
		}
		for _, raw := range parts {
			if part, _ := raw.(map[string]any); part["functionResponse"] != nil {
				n++
			}
		}
	}
	return n
}

// accountUsage fetches per-model quota fractions and plan details for Code Assist and Antigravity OAuth routes.
func accountUsage(ctx context.Context, cfg *config.Config, route provider.Route) (*provider.AccountUsage, error) {
	if route.Auth != provider.AuthOAuth || strings.TrimSpace(route.APIKey) == "" {
		return nil, nil
	}
	if googlecredentials.IsAntigravityRoute(cfg.View(providerconfig.Key).View(route.Provider), route) {
		api := googlecredentials.API(route.BaseURL, googlecredentials.Agent(route.Headers))
		payload, err := api.AvailableModels(ctx, cfg.Getenv, route.APIKey, route.Project)
		if err != nil {
			return nil, err
		}
		var limits []codeassist.Limit
		for _, facts := range googlemodels.Catalog(payload, nil) {
			if left, resets, ok := googlemodels.Remaining(facts); ok {
				limits = append(limits, codeassist.Limit{Label: cmp.Or(facts.Title, facts.ID), Remaining: left, Resets: resets, Model: true})
			}
		}
		plan, credits := api.Plan(ctx, cfg, route)
		return codeassist.Usage(route.Provider, plan, limits, credits), nil
	}
	api := googlecredentials.CodeAssistAPI(route.BaseURL)
	buckets, err := api.Quota(ctx, cfg.Getenv, route.APIKey, route.Project)
	if err != nil {
		return nil, err
	}
	plan, credits := api.Plan(ctx, cfg, route)
	return codeassist.Usage(route.Provider, plan, codeassist.BucketLimits(buckets), credits), nil
}
