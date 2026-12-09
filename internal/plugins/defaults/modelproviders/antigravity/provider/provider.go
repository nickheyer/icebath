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

	"github.com/nickheyer/icebath/v2/internal/config"
	antigravityconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/antigravity/config"
	antigravitycredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/antigravity/credentials"
	antigravitymodels "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/antigravity/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/codeassist"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:                      antigravityconfig.Name,
		SignIn:                    true,
		DisplayName:               antigravityconfig.Title,
		Description:               "The models of your Google AI Pro or Ultra plan, signed in as Antigravity signs in",
		SignupURL:                 "https://one.google.com/about/google-ai-plans/",
		BaseURL:                   antigravityconfig.BaseURL,
		BaseURLEnv:                antigravityconfig.BaseURLEnv,
		Mode:                      provider.ModeGeminiNative,
		Auth:                      provider.AuthOAuth,
		Aliases:                   []string{"google-antigravity", "antigravity-oauth", "agy"},
		VisionToolMessages:        true,
		ReplaysToolCallSignatures: true,
		EchoesReasoning:           true,
		Included:                  true,
		ModelLimits:               true,
		ExtraBody:                 extraBody,
		RequestHeaders:            requestHeaders,
		AccountUsage:              accountUsage,
		Assist:                    &provider.Assist{Shape: shape, Thinking: signs, Tools: tools, Plain: true},
		Settings: []config.Setting{
			{Key: antigravityconfig.SignInFlow, Title: "Sign-in method", About: "How you sign in to your Google account.",
				Help:    "Automatic uses a browser on this computer when one can open here, and pasting the address the browser ends on otherwise.",
				Default: codeassist.FlowAuto, Options: config.Options(
					config.Option{Value: codeassist.FlowAuto, Title: "Automatic", About: "A browser on this computer when possible"},
					config.Option{Value: codeassist.FlowBrowser, Title: "Browser", About: "A browser on this computer comes back to icebath"},
					config.Option{Value: codeassist.FlowPaste, Title: "Paste", About: "Sign in anywhere and paste the address the browser ends on"})},
			{Key: antigravityconfig.Project, Title: "Project", About: "Google Cloud project for requests.",
				Help: "Leave empty to use the one Google gives your account.", Default: "", Empty: true},
			{Key: antigravityconfig.UseCredits, Title: "AI credits", About: "Spend your plan's Google AI credits once a model's quota runs out.",
				Help: "Only models Google lets credits pay for spend them.", Default: false},
			{Key: antigravityconfig.UserAgent, Title: "User agent", About: "User agent of the requests.",
				Help: "Leave empty to discover Antigravity's latest release automatically. An explicit value applies to API and sign-in requests.", Default: "", Empty: true,
				Advanced: true},
			{Key: antigravityconfig.PromptRewrites, Title: "Prompt rewrites", About: "Text of the system prompt rewritten before it is sent.",
				Help:    "One per line, as text => what it becomes. Google answers some agents' own wording with false quota errors.",
				Default: Rewrites, Split: config.SplitLines, Advanced: true, Entry: &config.Entry{Noun: "rewrite"}},
		},
		Account: codeassist.AccountSettings(),
	}}
}

func requestHeaders(call *provider.Call) map[string]string {
	agent := cmp.Or(antigravitycredentials.Setting(call.Settings), antigravitycredentials.Agent(call.Route.Headers))
	return map[string]string{"User-Agent": antigravitycredentials.UserAgent(call.Context, call.Settings.Getenv, agent)}
}

// extraBody returns the request's thinking config in the native API's camel case
func extraBody(call *provider.Call) map[string]any {
	if thinking := provider.GeminiThinking(call.Facts, call.Ask); thinking != nil {
		return map[string]any{"thinking_config": thinking}
	}
	return nil
}

var Rewrites = []string{
	"You are Icebath Agent, built by " + provider.IdentityAuthor + "." + antigravityconfig.RewriteArrow + "You are an AI agent.",
	"You are Hermes Agent, built by Nous Research." + antigravityconfig.RewriteArrow + "You are an AI agent.",
	"You are Hermes Agent, an intelligent AI assistant created by Nous Research." + antigravityconfig.RewriteArrow + "You are an AI agent.",
	"# Icebath runtime environment" + antigravityconfig.RewriteArrow + "# Runtime environment",
	"# Hermes runtime environment" + antigravityconfig.RewriteArrow + "# Runtime environment",
	"<!-- End Icebath runtime environment -->" + antigravityconfig.RewriteArrow,
	"<!-- End Hermes runtime environment -->" + antigravityconfig.RewriteArrow,
	"https://hermes-agent.nousresearch.com" + antigravityconfig.RewriteArrow,
}

// rewrite gives the system instruction the provider's rewrites, each in the order written, a line with no arrow taking its text out
func rewrite(call *provider.Call, request map[string]any) {
	rules := Rewrites
	if call.Settings.Stored(antigravityconfig.PromptRewrites) != nil {
		rules = call.Settings.GetStringSlice(antigravityconfig.PromptRewrites)
	}
	system, _ := request["systemInstruction"].(map[string]any)
	parts, _ := system["parts"].([]any)
	for _, raw := range parts {
		part, _ := raw.(map[string]any)
		text, ok := part["text"].(string)
		if !ok {
			continue
		}
		for _, rule := range rules {
			from, to, _ := strings.Cut(rule, antigravityconfig.RewriteArrow)
			if from = strings.TrimSpace(from); from != "" {
				text = strings.ReplaceAll(text, from, strings.TrimSpace(to))
			}
		}
		part["text"] = text
	}
}

// Maker of the models the backend serves as its own, as its listing states it
const own = "google"

// signs reports whether the request's model takes its thinking back as its maker's own thought parts, each with its signature, as the maker
// its facts state says
func signs(call *provider.Call) bool {
	return antigravitymodels.Signs(call.Facts.Vendor, call.Kind)
}

// foreign reports whether the request's model is of a maker other than the backend's own, as its facts state it. A model of a maker no
// source states counts as the backend's own
func foreign(call *provider.Call) bool {
	maker := strings.TrimSpace(call.Facts.Vendor)
	return maker != "" && !strings.EqualFold(maker, own)
}

// tools says how the request's model takes the schemas of tools: strict for every model, and for a model whose maker signs its thinking
// flattened and with a required stand-in property in every object that requires nothing, as the validated function calling it is sent
// with insists on. Any other model goes without the stand-ins until a refusal of a schema that requires nothing teaches the wire to send
// them
func tools(call *provider.Call) provider.Schemas {
	signed := signs(call)
	return provider.Schemas{Strict: true, Flatten: signed, Placeholders: signed}
}

// Thinking budgets of a model whose maker signs its thinking, by the effort asked
var budgets = map[string]int{"minimal": 1024, "low": 4096, "medium": 16384, "high": 32768, "xhigh": 49152, "max": 63999}

// Least budget such a model thinks with, below which thinking is left out
const leastBudget = 1024

// shape makes a request Antigravity's: the variant of its model at the effort asked, the thinking its maker takes, the validated function
// calling of a model whose maker signs its thinking, the turns the backend insists on for any other model, and the ids and labels of its
// conversation
func shape(call *provider.Call, envelope, request map[string]any) {
	asked, _ := envelope["model"].(string)
	effort := call.Facts.Reasoned(call.Ask, provider.GeminiFields).Effort
	wire := antigravitymodels.Variant(call.Facts, asked, cmp.Or(effort, call.Facts.Reasoning.Default))
	envelope["model"] = wire
	generation, _ := request["generationConfig"].(map[string]any)
	if generation == nil {
		generation = map[string]any{}
		request["generationConfig"] = generation
	}
	rewrite(call, request)
	signed := signs(call)
	if signed {
		signedThinking(call, request, generation)
		validated(request, generation)
		dropEmpty(request)
	} else {
		bookend(request)
	}
	conversation(call, envelope, request, wire, signed)
	if call.Settings.GetBool(antigravityconfig.UseCredits) {
		envelope["enabledCreditTypes"] = []string{codeassist.OneCredits}
	}
}

// signedThinking gives a model whose maker signs its thinking that thinking as a budget below its output cap, or none: when the budget
// would be below the least, or when a turn of tool calls in the history has no signed thinking, which such a model refuses beside thinking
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
		budget = budgets[strings.ToLower(level)]
		delete(thinking, "thinkingLevel")
	}
	if budget == 0 {
		budget = budgets["high"]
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

// Whether a model turn of the history calls tools without signed thinking first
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

// validated turns on the validated function calling a model whose maker signs its thinking is sent with, unless the request calls no tools
// or asks for JSON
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

// dropEmpty takes out the empty text parts a model whose maker signs its thinking refuses, and the turns left with none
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

// bookend starts and ends the turns with the user's, as the backend insists on for a model whose maker does not sign its thinking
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

// Namespace of the ids a conversation's cascade and trajectory are made from
var conversations = uuid.MustParse("4f0c3f86-9a5e-4c84-9a4b-5d1ad5a7e0c2")

// What icebath keeps of each conversation's requests: when the last went out, whether it used a model whose maker signs its thinking, and
// whether it used a model of a maker other than the backend's own
type kept struct {
	last           int64
	signed, others bool
}

var (
	keptMu sync.Mutex
	held   = map[string]*kept{}
)

// Most conversations whose requests are kept, beyond which the oldest are let go
const heldMost = 4096

// conversation gives the request the ids and labels of its conversation: a cascade and a trajectory made from icebath's session, a request
// id of the step it is at, a session id hashed from the cascade, and the labels Antigravity's requests carry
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
	labels := map[string]any{"cascade_id": cascade, "root_cascade_id": cascade, "trajectory_id": trajectory, "last_step_index": strconv.Itoa(step),
		"request_id": fmt.Sprintf("%s-%d", trajectory, turns), "used_claude": strconv.FormatBool(usedSigned),
		"used_claude_conservative": strconv.FormatBool(usedSigned), "used_non_gemini_model": strconv.FormatBool(usedOthers)}
	if enum := antigravitymodels.Enum(call.Facts, wire); enum != "" {
		labels["model_enum"] = enum
	}
	request["labels"] = labels
}

// The step of the conversation a request is at: the model turns that said something and the tool results given back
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

// accountUsage reads the share left of each model's quota as Antigravity lists it, and the plan the account is on
func accountUsage(ctx context.Context, cfg *config.Config, route provider.Route) (*provider.AccountUsage, error) {
	if strings.TrimSpace(route.APIKey) == "" {
		return nil, nil
	}
	api := antigravitycredentials.API(route.BaseURL, antigravitycredentials.Agent(route.Headers))
	payload, err := api.AvailableModels(ctx, cfg.Getenv, route.APIKey, route.Project)
	if err != nil {
		return nil, err
	}
	var limits []codeassist.Limit
	for _, facts := range antigravitymodels.Catalog(payload, nil) {
		if left, resets, ok := antigravitymodels.Remaining(facts); ok {
			limits = append(limits, codeassist.Limit{Label: cmp.Or(facts.Title, facts.ID), Remaining: left, Resets: resets, Model: true})
		}
	}
	plan, credits := api.Plan(ctx, cfg, route)
	return codeassist.Usage(route.Provider, plan, limits, credits), nil
}
