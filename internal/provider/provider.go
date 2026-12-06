package provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type APIMode string

const (
	ModeChatCompletions   APIMode = "chat_completions"
	ModeAnthropicMessages APIMode = "anthropic_messages"
	ModeCodexResponses    APIMode = "codex_responses"
	ModeGeminiNative      APIMode = "gemini_native"
	ModeBedrockConverse   APIMode = "bedrock_converse"
	// A program of this computer that answers over the Agent Client Protocol on its standard streams, such as the Copilot CLI
	ModeACP APIMode = "acp"
	// The Codex program running each turn of its own as an app server on its standard streams, the provider's Responses API behind it
	ModeCodexAppServer APIMode = "codex_app_server"
)

type AuthKind string

const (
	AuthNone     AuthKind = "none"
	AuthAPIKey   AuthKind = "api_key"
	AuthOAuth    AuthKind = "oauth"
	AuthAWSSigV4 AuthKind = "aws_sigv4"
	AuthGCPOAuth AuthKind = "gcp_oauth"
)

// Kind of provider a plugin registers: its API, how it signs in and its defaults. A profile has providers of these kinds, each with
// settings and accounts of its own
type Spec struct {
	Name        string
	DisplayName string
	Description string
	SignupURL   string
	// Place among the well-known kinds, which a person adding a provider is offered first, 1 at the top. A kind with none is listed by its
	// name with the rest
	Rank int
	// Base URL a provider of the kind starts with, and the variable that sets it for all of them
	BaseURL    string
	BaseURLEnv string
	ModelsURL  string
	Mode       APIMode
	Auth       AuthKind
	KeyEnv     []string
	Aliases    []string
	Headers    map[string]string
	Local      bool
	Aggregator bool
	Hidden     bool
	Vision     bool
	// VisionToolMessages reports whether the kind's API takes pictures inside tool results.
	VisionToolMessages bool
	// OmitTemperature sends no temperature with any request of the kind.
	OmitTemperature bool
	// DefaultMaxTokens is the output cap a request that asks none is sent with, 0 for none.
	DefaultMaxTokens           int
	UnsupportedResponseFormats []string
	// ModelsDevID is the provider of the models.dev registry whose rows describe the kind's models.
	ModelsDevID string
	// Encoding is a tiktoken encoding name that the kind declares for all its models, such as an encoding that every model it serves
	// counts with. It is empty when the kind declares none.
	Encoding           string
	Hostnames          []string
	AmbientCredentials bool

	// Settings each provider of the kind keeps besides its title, base URL, default model and models, keyed by their names below it
	Settings []config.Setting
	// Fields each account of a provider of the kind keeps, keyed by their names below it: an API key when none are named
	Account []config.Setting
	// Headers the kind's providers send from variables and from their settings, such as OpenAI-Project from OPENAI_PROJECT_ID, each checked
	// and joined to every request by Additional
	HeaderSources []HeaderSource
	// Kind as one provider has it, from its settings once its base URL and default model are set, for a kind whose API or address
	// depends on more of them
	Resolve func(spec Spec, settings config.View) Spec
	// Route of a request once its credential and model are known, for a kind whose API or address depends on them, such as the coding
	// endpoint a coding plan's key belongs to. With the provider's settings, whose API setting, when set, is the user's choice of API
	Route func(route Route, settings config.View) Route
	// Taken before any other kind when nothing names a provider and its credential is found, as an OpenRouter key is
	AutoFirst bool
	// Taken when nothing names a provider and no other kind has a credential, once its own is found outside icebath, as AWS's is
	AutoLast bool
	// SignIn is set when the kind's accounts sign in instead of storing an API key, unless the user gives a key. An account without a
	// credential shows Not signed in instead of Not connected.
	SignIn bool

	SupportsPromptCacheKey     bool
	NativeReasoningDetailsType string
	ProcessCommand             string
	ProcessArgs                []string
	ProcessCommandEnvVars      []string
	ProcessArgsEnvVar          string
	Hostname                   string
	// FixedTemperature is the one temperature every request of the kind is sent with, nil for the one asked.
	FixedTemperature          *float64
	AccountCard               map[string]string
	MetadataHostnames         []string
	MessageCarrierOpaque      string
	MessageCarrierText        string
	ReplaysToolCallSignatures bool
	Extra                     map[string]any

	ResponsesDropReplayItemIDs       bool
	ResponsesOmitPromptCacheKey      bool
	ResponsesIssuer                  string
	ResponsesDistrustCompletedStatus bool
	ResponsesNoNativeCompaction      bool
	ResponsesReasoningFromProfile    bool

	// Its models listing states each model's context window, which is read before anything else knows it
	ListsContext bool
	// Its windows change with what it serves, so a window found is asked for again rather than kept
	ProbeAlways bool
	// Share of a model's standard price a request a tier served costs, by the tier as the reply names it, for a vendor that prices its
	// tiers as one share of every model's price rather than model by model, such as a decimal 0.5 for half
	TierShares map[string]string
	// Share of the published prices the requests of one provider of the kind bill at, as its settings say, such as a deployment in a data
	// zone at 1.1, given what is known of the model; empty for the published prices. nil for a kind whose prices are the same for every
	// provider
	Billed func(settings config.View, facts Facts) string
	// Adjust changes a model's facts for one provider's settings, such as a larger window that a setting of the kind asks the provider for.
	// It is nil when no setting of the kind changes a fact.
	Adjust func(settings config.View, facts *Facts)
	// PriceSource returns the prices of the route's model from a price list the kind publishes outside its models listing, such as a
	// cloud's public retail price list: the standard price and the price at each speed or service tier, by the tier's name. The pricing
	// code asks it when neither the listing nor the models.dev registry states a price. ok is false when the list names no price for the
	// model. nil for a kind with no such list
	PriceSource func(ctx context.Context, cfg *config.Config, route Route, facts Facts) (standard Price, tiers map[string]Price, ok bool)
	// Domain of a first party API billed per token at the list prices models.dev keeps, for requests sent to it over https
	ListPrices string
	// Requests are covered by a subscription rather than billed
	Included bool
	// Pages where credit is added, for the vendors the kind reaches
	Billing []Billing
	// Limits of the account a route of the kind signs in with, asked in the environment of the profile the route was resolved for: nil
	// without an account to ask about
	AccountUsage func(ctx context.Context, cfg *config.Config, route Route) (*AccountUsage, error)
	// Spends one banked reset of the account's limits in the environment of the profile the route was resolved for, unless they aren't
	// spent and force is false. What came of it
	ResetUsage func(ctx context.Context, cfg *config.Config, route Route, force bool) string

	// What the kind changes in the requests sent to it, each hook called by the wire that sends them. A nil hook changes nothing

	// Messages as the wire sends them, rewritten for the kind, such as with fields its schema refuses taken out
	Messages func(call *Call, messages []map[string]any) []map[string]any
	// Reasoning a request that asks none is sent with. An ask that isn't set for none
	DefaultReasoning func(call *Call) Ask
	// Fields the kind sets for the request's reasoning and its own options: those added to the body after the request's own, and those put
	// over its top fields, where extra_headers holds headers of the request
	Shape func(call *Call) (extra, top map[string]any)
	// Fields added to the body of every request of the kind, such as its session or routing options
	ExtraBody func(call *Call) map[string]any
	// Output cap a request is sent with, given the one it asks for or 0; 0 sends none. Without the hook a request asking none takes the
	// kind's DefaultMaxTokens
	OutputCap func(call *Call, requested int) int
	// Headers of one request, over the route's
	RequestHeaders func(call *Call) map[string]string
	// Readies what answers the request before it goes out, such as a server of this computer started and the model loaded, telling the
	// person how it goes through emit. The route to send it on, which may name another address or key. The settings are the session's. A
	// failure is the request's, said in words a user reads. Called by the transport host for the clients of every API. nil readies nothing
	Prepare func(ctx context.Context, cfg *config.Config, route Route, request *Request, emit StreamFunc) (Route, error)
	// Reasoning field of a Responses request to the kind, nil to send none
	ReasoningPayload func(call *Call) map[string]any
	// Last changes the kind makes to the body of a Responses request, such as the speed tier its account offers
	Finish func(call *Call, body map[string]any)
	// Fields a reply carried beside its text that the kind wants back when the reply is replayed, of those kept under their names
	Replay func(call *Call, kept map[string]string) map[string]string
	// Lines added to the error of a refusal at the address with the status and message, such as what the address can't serve
	RejectionHint func(status int, baseURL, message string) []string
	// Retry n, counted from 1, of a request the kind refused with the failure, given what is known of the route's model and the caller's own
	// wait: the wait, the retries it may take in all, why it waits and the schedule's name, such as a longer schedule for an overload the
	// kind reports. Every caller reads it through Spec.Retry, and ok false keeps the caller's own
	Backoff func(route Route, facts Facts, failure *APIError, attempt int, wait time.Duration) (retry Retry, ok bool)
	// Status line once the route's credential was renewed for the reason, unauthorized or stale. Empty for the generic one
	RefreshNotice func(reason string) string
	// Reasoning fields of its replies it reads back: reasoning_content, reasoning, reasoning_details. Nil takes those of the kind claiming
	// the address, otherwise the default. Empty replays none
	Carriers []string
	// Refuses a tool call turn whose replayed assistant message lacks its reasoning_content
	EchoesReasoning bool
	// Tool names the kind keeps for its own tools, which the agent's tools of those names are sent under other names for
	ReservedTools []string
	// Takes only nine character tool call ids, as some APIs do
	ShortToolIDs bool
	// Blind reports that none of the kind's models see images.
	Blind bool
	// Its accounts' limits are each model's own, so a model that reached one is set aside on the account until it resets while the account
	// keeps serving its other models, as Google's Code Assist quotas are
	ModelLimits bool
	// How the kind speaks Google's Code Assist API, nil for a kind that doesn't
	Assist *Assist
}

// How a kind speaks Google's Code Assist API, which the sign-ins of Gemini CLI and Antigravity reach: the generateContent request of each
// turn sent inside an envelope with the account's Google Cloud project, at the API's own methods of the route's address
type Assist struct {
	// Shape makes one request the kind's own, after the wire built it: the envelope holds the project, the model asked and the request,
	// and Shape may change any of them, such as the model sent for the effort asked, the ids of the prompt and the session, or a tool schema
	// the model refuses. Called once for each request, never for its continuations
	Shape func(call *Call, envelope, request map[string]any)
	// Count makes the request of a token count the kind's own: it holds the model and the parts of the request the count reads. nil sends
	// it as it is
	Count func(call *Call, request map[string]any)
	// Thinking says whether the model takes back the thinking of its replies as thought parts, each with the signature it came with, and
	// refuses the signature Gemini skips, as Claude does through Antigravity. nil for none
	Thinking func(call *Call) bool
	// Tools says how the model takes the schemas of tools, nil for Gemini's subset
	Tools func(call *Call) Schemas
	// Plain sends the requests as the program's own client does: over HTTP/1.1 alone with no ALPN offered, and with no Accept header, as
	// Antigravity's hub sends them
	Plain bool
}

// How a model of Google's Code Assist API takes the schemas of tools
type Schemas struct {
	// Only the core of a schema is sent, its constraints written into its description, as Antigravity's backend insists on
	Strict bool
	// A union is flattened to its strongest branch, as Claude refuses unions
	Flatten bool
	// An object nothing in it requires is given a property it requires, which the calls the model makes then hold and are taken out of
	Placeholders bool
}

// Price of a model in USD for a million tokens, as decimal text. An empty field is not known
type Price struct {
	Input      string
	Output     string
	CacheRead  string
	CacheWrite string
	// Paid once for each request
	Request string
	// Tokens of prompt past which every token of the request takes the Above prices, 0 for none
	Threshold int
	Above     *Price
	// Where the prices are published, and which edition of them these are
	URL     string
	Version string
	// The last moment these prices hold and the prices after it, for a vendor that published a change ahead. Zero and nil for none
	Until time.Time
	Then  *Price
}

// The prices in force at the moment: Then once Until passed, and so on down a vendor's published changes
func (p Price) At(moment time.Time) Price {
	for p.Then != nil && !p.Until.IsZero() && moment.After(p.Until) {
		p = *p.Then
	}
	return p
}

// Where a user adds credit for a vendor: its name, its billing page, and the hosts of its API when they differ from the kind's
type Billing struct {
	Label string
	URL   string
	Hosts []string
	// Page of the usage of a subscription, for accounts signed in with one
	Plan string
}

func ModelsURL(base string) string {
	if base == "" {
		return ""
	}
	return strings.TrimRight(base, "/") + "/models"
}

func BaseHost(base string) string {
	parsed, ok := parseBase(base)
	if !ok {
		return ""
	}
	return strings.TrimRight(strings.ToLower(parsed.Hostname()), ".")
}

func BasePath(base string) string {
	parsed, ok := parseBase(base)
	if !ok {
		return ""
	}
	return strings.TrimRight(strings.ToLower(parsed.Path), "/")
}

func BaseHostMatches(base, domain string) bool {
	host := BaseHost(base)
	domain = strings.TrimRight(strings.ToLower(strings.TrimSpace(domain)), ".")
	return host != "" && domain != "" && (host == domain || strings.HasSuffix(host, "."+domain))
}

func parseBase(base string) (*url.URL, bool) {
	raw := strings.TrimSpace(base)
	if raw == "" {
		return nil, false
	}
	scheme := strings.IndexFunc(raw, func(r rune) bool {
		return !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789+-.", r)
	})
	if !strings.HasPrefix(raw, "//") && (scheme <= 0 || !strings.HasPrefix(raw[scheme:], "://")) {
		raw = "//" + raw
	}
	parsed, err := url.Parse(raw)
	return parsed, err == nil
}

func (s Spec) Label() string {
	if s.DisplayName != "" {
		return s.DisplayName
	}
	return s.Name
}

// Names of the efforts as a user reads them
var effortTitles = map[string]string{"none": "No reasoning", "minimal": "Minimal", "low": "Low", "medium": "Medium", "high": "High",
	"xhigh": "Extra high", "max": "Maximum"}

// EffortChoices returns every reasoning effort as an option.
func EffortChoices() []config.Option {
	options := make([]config.Option, 0, len(Efforts))
	for _, effort := range Efforts {
		options = append(options, config.Option{Value: effort, Title: EffortTitle(effort)})
	}
	return options
}

func (s Spec) KeyEnvNames() []string {
	out := make([]string, 0, len(s.KeyEnv))
	for _, v := range s.KeyEnv {
		if strings.HasSuffix(v, "_BASE_URL") || strings.HasSuffix(v, "_URL") {
			continue
		}
		out = append(out, v)
	}
	return out
}

type Route struct {
	// Provider of the profile, by its name there
	Provider string
	// Kind of the provider, by the name of its spec
	Spec    string
	Model   string
	BaseURL string
	// BaseURL as the settings it was read from write it, every ${NAME} kept: what the route's address is shown, logged and kept as
	Address Written
	APIKey  string
	Headers map[string]string
	Mode    APIMode
	Auth    AuthKind
	Local   bool
	// Account of the provider whose credential the route carries, empty for one from the environment or another program
	Account string
	// Signs a request whose provider takes a signature rather than a key, such as AWS SigV4; nil for every other route
	Sign func(request *http.Request, body []byte) error
	// Region the route's requests are signed for and served in, such as an AWS region. Empty when its provider has none
	Region string
	// Address of another service of the route's provider in a region, by the service's name, resolved as the route's own address was with
	// the user's choices, such as the control plane of Bedrock under FIPS. An error in words where none may be used. Nil for a provider
	// of one address
	Endpoint func(service, region string) (string, error)
	// Google Cloud project the route's requests are made for, such as the one Google's Code Assist API gave a Gemini CLI or Antigravity
	// sign-in. Empty for a provider without one, and for an account given none yet, which the kind's Prepare finds
	Project string
	// Keeps the route's credential as requests go out with it. nil when nothing keeps it
	Keeper *Keeper
	// Kind as the route's provider of the profile has it, its settings resolved, which whatever reads the kind of a route reads. nil for a
	// route of no provider of the profile
	Resolved *Spec
	// Program a route that runs one starts and the arguments it starts it with, for a route that names them itself, such as one a
	// subagent is given. One that names none runs what its provider says
	Command string
	Args    []string
}

// Address of the route as a user reads it, as the settings it was read from write it, every ${NAME} kept
func (r Route) Shown() string {
	return r.Address.Put(r.BaseURL)
}

// Text of a setting as a user wrote it, every ${NAME} kept, and the text it is read as for use
type Written struct {
	As   string
	Read string
}

// The text as a user reads it: where it is what the setting is read as, or starts with it as an address made from it does, the setting is
// put back in its place as it is written, so no variable's value is shown, logged or kept for a reference to it. Any other text is as it is
func (w Written) Put(text string) string {
	if w.Read == "" || w.As == "" || w.As == w.Read {
		return text
	}
	if text == w.Read {
		return w.As
	}
	read := strings.TrimRight(w.Read, "/")
	if rest, ok := strings.CutPrefix(text, read); ok && read != "" && (rest == "" || strings.ContainsRune("/?#", rune(rest[0]))) {
		return strings.TrimRight(w.As, "/") + rest
	}
	return text
}

// What keeps the credential of a route, asked for the route to send a refused request again with
type Keeper struct {
	// Forgets the limit the route's account ran into, once the provider says it lifted, such as after a banked reset was spent
	Lifted func()
	// Route to send the refused request again with, its credential renewed or another account's. false when none would do better, which
	// leaves the failure to the caller's own retries and fallbacks
	Recover func(ctx context.Context, failure *APIError) (Route, bool)
}

// ReasoningRequest is the reasoning a request asks for: an effort, or none, false or disabled to turn reasoning off, empty for the model's own.
type ReasoningRequest struct {
	Effort string
}

type Request struct {
	Model     string
	Messages  []*sessionsv1.Message
	Tools     []map[string]any
	MaxTokens int
	Reasoning ReasoningRequest
	SessionID string
	// Scope of the provider's caches the request shares, the session's own when empty: the first session of the chain of summaries the
	// session goes on from, so a summary that continues the conversation in a new session keeps the cache of the system prompt and the
	// tools. A helper call made for a session carries the session's
	CacheScope string
	// Sampling temperature, the model's own when nil
	Temperature *float64
	// Shape the reply must take, free text when nil
	Format *Format
	// Fields put at the top of the request body as they are, over the ones the request sets, such as provider options a setting names
	Extra map[string]any
	// Start of the system prompt that stays the same from session to session, which a provider caching prompts in blocks caches on its
	// own. Empty when nothing is known to stay
	StaticSystemPrefix string
	// Backend the web_search tool of the request searches with, such as openai-native or xai, which a provider's own server side search
	// stands in for. Empty when the request has no web_search tool
	WebSearch string
	// Settings of the session the request is for, those of the profile in use when nil
	Config *config.Config
	// When the run the request is part of must end, which caps how long a silent stream is waited on. Zero for no limit
	Deadline time.Time
	// First request of a turn the user started, rather than one the agent makes after tool calls
	UserTurn bool
	// Where the session comes from, such as cli, tui, cron, subagent or oneshot, which paces how long a prompt cache is worth keeping;
	// empty when not known
	Source string
	// Handed each failure of the request as the wire classified it, before the wire acts on it, so a plugin's classification may change
	// it. nil for none
	Classify func(failure *APIError)
	// What the session of the request does for a provider that runs a turn of its own, such as an agent program that runs commands and
	// changes files itself. nil for a request of no session's turn
	Session *Session
}

// Reasons a plugin may classify a failed request with, and the kind of failure each counts as
var Reasons = map[string]ErrorKind{
	"auth": ErrAuth, "auth_permanent": ErrAuth, "billing": ErrQuota, "rate_limit": ErrRateLimit, "upstream_rate_limit": ErrRateLimit,
	"upstream_blocked": ErrServer, "overloaded": ErrServer, "server_error": ErrServer, "timeout": ErrNetwork, "ssl_cert_verification": ErrNetwork,
	"context_overflow": ErrContextOverflow, "payload_too_large": ErrContextOverflow, "image_too_large": ErrContextOverflow,
	"long_context_tier": ErrContextOverflow, "image_corrupt": ErrInvalidRequest, "model_not_found": ErrModelNotFound,
	"model_entitlement": ErrModelNotFound, "provider_policy_blocked": ErrContentFilter, "data_policy_denied": ErrContentFilter,
	"content_policy_blocked": ErrContentFilter, "incomplete_response": ErrEmptyResponse, "format_error": ErrInvalidRequest,
	"role_alternation": ErrInvalidRequest, "invalid_encrypted_content": ErrInvalidRequest, "multimodal_tool_content_unsupported": ErrInvalidRequest,
	"reasoning_mandatory": ErrInvalidRequest, "thinking_signature": ErrInvalidRequest, "oauth_long_context_beta_forbidden": ErrInvalidRequest,
	"llama_cpp_grammar_pattern": ErrInvalidRequest, "cancelled": ErrUnknown, "unknown": ErrUnknown,
}

// JSON schema a reply must follow
type Format struct {
	Name   string
	Schema map[string]any
	Strict bool
}

type Response struct {
	Message      *sessionsv1.Message
	FinishReason string
	// Tokens the request took, nil when the provider said nothing of them
	Usage *Usage
	// Headers of the provider's answer, such as the rate limits it states
	Header http.Header
	// How the reply was cut before the model ended it, nil for a reply the model ended or stopped at its own length limit
	Cut *Cut
	// Model the provider says served the request, which a router may pick other than the one asked for. Empty where the answer names
	// none
	Model string
	// Faster tier the request asked for that the provider refused for the model on this account, such as Anthropic's fast mode with no
	// capacity, the request then served at the usual tier. Empty for none
	Refused string
}

// Reply cut short, its finish reason "length": the stream broke or closed after part of it came, or it ran into a loop
type Cut struct {
	// The stream broke or closed early, rather than the model reaching its output limit
	Stream bool
	// The server closed the stream without an error and without saying the reply ended
	CleanEOF bool
	// Tools whose calls were still being written when the stream ended
	Dropped []string
	// The reply turned into a runaway loop of repeated text and its stream was stopped
	Runaway bool
	// The stream broke on a context overflow, so going on from the part that came cannot fit either
	Overflow bool
}

// Tokens a request took: the input not read from a cache, the input read from and written to the provider's cache, the output, and the
// part of the output spent reasoning
type Usage struct {
	Input      int64
	CacheRead  int64
	CacheWrite int64
	Output     int64
	Reasoning  int64
	// Tier or speed that served the request when not the standard one, such as fast or ultrafast, which bills at its own prices
	Tier string
}

// Every token of the prompt, cached or not
func (u Usage) Prompt() int64 {
	return u.Input + u.CacheRead + u.CacheWrite
}

// Usage of two requests together, served at the tier of the first that names one
func (u Usage) Add(other Usage) Usage {
	return Usage{Input: u.Input + other.Input, CacheRead: u.CacheRead + other.CacheRead, CacheWrite: u.CacheWrite + other.CacheWrite,
		Output: u.Output + other.Output, Reasoning: u.Reasoning + other.Reasoning, Tier: cmp.Or(u.Tier, other.Tier)}
}

type EventKind string

const (
	EventTextDelta      EventKind = "text_delta"
	EventReasoningDelta EventKind = "reasoning_delta"
	// Line the user is shown about the request, such as a stalled stream being dropped and asked again
	EventStatus EventKind = "status"
	// Line shown in place while the request waits on the provider, replaced by the next one and cleared by an empty one
	EventWait EventKind = "wait"
	// What the request is doing, for the session's liveness: never shown in the transcript
	EventActivity EventKind = "activity"
	// The model began a tool call of the name, its arguments still streaming
	EventToolStart EventKind = "tool_start"
	// A step the provider took itself, such as a command an agent program ran or what it gave back: stored in the session as it comes,
	// from Message, and never run again
	EventStep EventKind = "step"
	// What a step the provider takes does now, such as the last line a command printed: Text, of the call Call and the tool Tool
	EventProgress EventKind = "progress"
)

type StreamEvent struct {
	Kind EventKind
	Text string
	// Message of a step
	Message *sessionsv1.Message
	// Id of the tool call a progress line is of, and the tool's name
	Call, Tool string
}

// Whether the event delivers part of the reply, text, reasoning or a step, which a request sent again would deliver twice
func (e StreamEvent) Delivers() bool {
	return e.Kind == EventTextDelta || e.Kind == EventReasoningDelta || e.Kind == EventStep
}

type StreamFunc func(StreamEvent) error

type Client interface {
	Route() Route
	Stream(ctx context.Context, request *Request, fn StreamFunc) (*Response, error)
}

// Client whose provider counts the tokens of a request itself, as the request would be sent, such as Anthropic's count_tokens or
// OpenAI's input_tokens. ErrNoCount when the route's provider has no such counting
type Counter interface {
	Count(ctx context.Context, request *Request) (int, error)
}

// The route's provider counts no tokens of its own
var ErrNoCount = errors.New("This route's provider can't count tokens.")

type ErrorKind string

const (
	ErrAuth            ErrorKind = "auth"
	ErrRateLimit       ErrorKind = "rate_limit"
	ErrContextOverflow ErrorKind = "context_overflow"
	ErrInvalidRequest  ErrorKind = "invalid_request"
	ErrModelNotFound   ErrorKind = "model_not_found"
	ErrServer          ErrorKind = "server"
	ErrNetwork         ErrorKind = "network"
	ErrContentFilter   ErrorKind = "content_filter"
	ErrEmptyResponse   ErrorKind = "empty_response"
	// The account is out of credit or quota
	ErrQuota   ErrorKind = "quota"
	ErrUnknown ErrorKind = "unknown"
)

type APIError struct {
	Provider   string
	Model      string
	StatusCode int
	Message    string
	RetryAfter time.Duration
	Kind       ErrorKind
	Err        error
	// Error object of the provider's reply, with the type and code it names. nil and empty when it had none
	Body map[string]any
	Type string
	Code string
	// Reason a plugin classified the failure with, empty when none did, and what it decided: whether the request is tried again, the
	// context compressed, the account rotated past and the session moved to its fallback, each nil to leave it to the kind. With what it
	// adds of the failure
	Reason                            string
	Retry, Compress, Rotate, Fallback *bool
	Context                           map[string]any
	// The message is icebath's own account of what happened and what to do, such as a request it gave up waiting on, rather than the
	// provider's words
	Own bool
}

func (e *APIError) Error() string {
	if message := strs.Sentence(e.Message); e.Own && message != "" {
		return message
	}
	who, model := cmp.Or(e.Provider, "The provider"), cmp.Or(e.Model, "the model")
	status := ""
	if e.StatusCode > 0 {
		status = fmt.Sprintf(", with HTTP status %d", e.StatusCode)
	}
	var lead string
	switch e.Kind {
	case ErrAuth:
		lead = who + " did not accept the account" + status + ". Type /providers to sign in again or change its API key."
	case ErrRateLimit:
		lead = who + " is limiting requests for " + model + status + ". Wait a moment, then send your message again."
	case ErrQuota:
		lead = who + " says the account is out of credit or usage for " + model + status + "."
	case ErrContextOverflow:
		lead = "The session is too long for " + model + " on " + who + status + ". Type /compress to summarize it, or /new to start a new one."
	case ErrModelNotFound:
		lead = who + " does not have the model " + model + status + ". Type /model to pick another."
	case ErrServer:
		lead = who + " had an internal error" + status + ". Send your message again shortly."
	case ErrNetwork:
		lead = "icebath could not get an answer from " + who + status + ". Check your connection, then send your message again."
	case ErrContentFilter:
		lead = who + "'s safety filter refused the request" + status + ". Rephrase your message, or type /model to pick another model."
	case ErrEmptyResponse:
		lead = who + " sent back an empty reply" + status + ". Send your message again."
	default:
		lead = who + " refused the request for " + model + status + "."
	}
	detail := strings.TrimSpace(e.Message)
	if e.StatusCode > 0 {
		detail = strings.TrimSpace(strings.TrimPrefix(detail, fmt.Sprintf("HTTP %d:", e.StatusCode)))
	}
	if detail == "" {
		return lead
	}
	first, rest, _ := strings.Cut(detail, "\n")
	first = strs.Sentence(first)
	if rest != "" {
		first += "\n" + rest
	}
	return lead + "\n" + who + " said: " + first
}

func (e *APIError) Unwrap() error {
	return e.Err
}

func (e *APIError) Retryable() bool {
	if e.Retry != nil {
		return *e.Retry
	}
	switch e.Kind {
	case ErrRateLimit, ErrServer, ErrNetwork, ErrEmptyResponse:
		return true
	}
	return false
}

func KindOf(status int) ErrorKind {
	switch {
	case status == 401 || status == 403:
		return ErrAuth
	case status == 404:
		return ErrModelNotFound
	case status == 413:
		return ErrContextOverflow
	case status == 429:
		return ErrRateLimit
	case status >= 500:
		return ErrServer
	case status >= 400:
		return ErrInvalidRequest
	}
	return ErrUnknown
}

type Factory func(route Route) (Client, error)

type Registrant interface {
	Specs() []Spec
}

// Registrant whose kinds come and go as it runs, such as those the extensions of the profiles register: its Specs has none, and the kinds it
// offers are read again on every look after every fixed one's, as no index keeps them. One with a name or an alias a fixed kind has is left
// out. Reading them reads no setting and starts nothing
type Live interface {
	Registrant
	Live() []Spec
}

// Registrant that owns the settings new sessions take their provider and model from, the agent: the keys of the two, which a feature that sets
// the model of new sessions writes, such as one that makes a model it downloaded to this computer the one in use
type Primary interface {
	Primary() (provider, model string)
}

type Registry struct {
	registrants []Registrant
	// What keeps names of providers and accounts beyond the settings, told of each change of one
	followers []Follower
	// Registry this one was registered into, which holds what it registers. nil for the host's own
	host *Registry
	// Plugin that gives each kind, made by one pass over the plugins and made again once more of them are registered
	mu    sync.Mutex
	index *kinds
}

// Plugin that gives each kind, by the kind's name and by each of its aliases, the first plugin to give one taking it, as one pass over the
// plugins of the registry found them. With the count of plugins it was made from
type kinds struct {
	plugins        int
	names, aliases map[string]Registrant
}

// Adds a plugin to the host's one list. A registry registered into another hands over its plugins and followers once, and from then on
// registers into the host and answers as the host does, so no list is nested in another
func (r *Registry) Register(registrant Registrant) {
	root := r.root()
	if nested, ok := registrant.(*Registry); ok {
		if nested.root() == root {
			return
		}
		held, followers := nested.registrants, nested.followers
		nested.registrants, nested.followers, nested.host = nil, nil, root
		root.registrants = append(root.registrants, held...)
		root.followers = append(root.followers, followers...)
		return
	}
	root.registrants = append(root.registrants, registrant)
}

// The registry that holds every plugin: the host's own, which every registry registered into it answers through
func (r *Registry) root() *Registry {
	for r.host != nil {
		r = r.host
	}
	return r
}

// Count of the plugins that give kinds, which moves only as one is registered, so what is made of every kind is made again then
func (r *Registry) Plugins() int {
	return len(r.root().registrants)
}

// Plugins that give kinds, in the order their kinds are listed
func (r *Registry) leaves() []Registrant {
	return r.root().registrants
}

// Plugin that gives each kind, made again when a plugin was registered since it was last made. A plugin's kinds are what it registers, the
// same names and aliases each time it is asked, so a lookup of one kind asks the plugin that gives it alone
func (r *Registry) kinds() *kinds {
	r = r.root()
	count := len(r.registrants)
	r.mu.Lock()
	made := r.index
	r.mu.Unlock()
	if made != nil && made.plugins == count {
		return made
	}
	made = &kinds{plugins: count, names: map[string]Registrant{}, aliases: map[string]Registrant{}}
	for _, plugin := range r.leaves() {
		for _, spec := range plugin.Specs() {
			if _, taken := made.names[spec.Name]; !taken {
				made.names[spec.Name] = plugin
			}
			for _, alias := range spec.Aliases {
				if _, taken := made.aliases[alias]; !taken {
					made.aliases[alias] = plugin
				}
			}
		}
	}
	r.mu.Lock()
	r.index = made
	r.mu.Unlock()
	return made
}

// Spec of the kind with exactly the name, as the plugin that gives it gives it now, a live one's when no fixed kind has the name
func (r *Registry) named(name string) (Spec, bool) {
	if plugin, ok := r.kinds().names[name]; ok {
		for _, spec := range plugin.Specs() {
			if spec.Name == name {
				return spec, true
			}
		}
	}
	for _, spec := range r.Live() {
		if spec.Name == name {
			return spec, true
		}
	}
	return Spec{}, false
}

// Every kind: the fixed ones in the order their plugins were registered, then those the live registrants offer now
func (r *Registry) Specs() []Spec {
	var specs []Spec
	for _, registrant := range r.leaves() {
		specs = append(specs, registrant.Specs()...)
	}
	return append(specs, r.Live()...)
}

// Kinds the live registrants offer now, those of the registries nested in this one among them: of two of one name the first, one with a
// name or an alias a fixed kind has left out
func (r *Registry) Live() []Spec {
	made := r.kinds()
	seen := map[string]bool{}
	var specs []Spec
	for _, registrant := range r.leaves() {
		live, ok := registrant.(Live)
		if !ok {
			continue
		}
		for _, spec := range live.Live() {
			_, fixed := made.names[spec.Name]
			_, aliased := made.aliases[spec.Name]
			if fixed || aliased || seen[spec.Name] {
				continue
			}
			seen[spec.Name] = true
			specs = append(specs, spec)
		}
	}
	return specs
}

// Keys of the settings new sessions take their provider and model from, as the registrant owning them declares them, those of registries
// nested in this one included. false when none does
func (r *Registry) Primary() (provider, model string, ok bool) {
	for _, registrant := range r.leaves() {
		if owner, owns := registrant.(Primary); owns {
			provider, model = owner.Primary()
			return provider, model, true
		}
	}
	return "", "", false
}

// Registrant that owns the table of model shortcuts, short names that each stand for a model of a provider: the key of the table
type Shortcutted interface {
	ShortcutsKey() string
}

// Key of the table of model shortcuts, as the registrant owning it declares it. Empty when none does
func (r *Registry) ShortcutsKey() string {
	for _, registrant := range r.leaves() {
		if owner, owns := registrant.(Shortcutted); owns {
			return owner.ShortcutsKey()
		}
	}
	return ""
}

// Variables that name the program a kind that runs one starts and its arguments, which no generic writer may set, as they decide what runs
func (r *Registry) LaunchEnv() []string {
	var names []string
	for _, spec := range r.Specs() {
		if spec.Mode != ModeACP {
			continue
		}
		for _, name := range append(slices.Clone(spec.ProcessCommandEnvVars), spec.ProcessArgsEnvVar) {
			if name != "" {
				names = append(names, name)
			}
		}
	}
	return names
}

// Variables every kind reads its credentials, its endpoint and the headers of its requests from, such as ANTHROPIC_CUSTOM_HEADERS, which can
// carry a gateway's key: icebath holds them for its own requests and never hands them a command
func (r *Registry) CredentialEnv() []string {
	var names []string
	for _, spec := range r.Specs() {
		variables := append(slices.Clone(spec.KeyEnv), spec.BaseURLEnv)
		for _, source := range spec.HeaderSources {
			variables = append(variables, source.Variable)
		}
		for _, name := range variables {
			if name = strings.TrimSpace(name); name != "" {
				names = append(names, name)
			}
		}
	}
	return names
}

// Kind of the route as its provider of the profile has it, its settings resolved: the one spec of a provider every reader of a route
// reads. The kind as its plugin gives it for a route of no provider of the profile
func (r *Registry) RouteSpec(route Route) (Spec, bool) {
	if route.Resolved != nil {
		return *route.Resolved, true
	}
	return r.Spec(route.Spec)
}

// Spec of the kind with the name, or with it as an alias, as the plugin that gives it gives it now
func (r *Registry) Spec(name string) (Spec, bool) {
	key := strings.ToLower(strings.TrimSpace(name))
	if spec, ok := r.named(key); ok {
		return spec, true
	}
	if plugin, ok := r.kinds().aliases[key]; ok {
		for _, spec := range plugin.Specs() {
			if slices.Contains(spec.Aliases, key) {
				return spec, true
			}
		}
	}
	for _, spec := range r.Live() {
		if slices.Contains(spec.Aliases, key) {
			return spec, true
		}
	}
	return Spec{}, false
}

type Provider struct {
	Registry
}

func New(cfg *config.Config) *Provider {
	p := &Provider{}
	providerconfig.Register(cfg, sections{registry: &p.Registry})
	return p
}
