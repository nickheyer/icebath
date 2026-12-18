package provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/registry"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type APIMode string

const (
	ModeChatCompletions   APIMode = "chat_completions"
	ModeAnthropicMessages APIMode = "anthropic_messages"
	ModeCodexResponses    APIMode = "codex_responses"
	ModeGeminiNative      APIMode = "gemini_native"
	ModeBedrockConverse   APIMode = "bedrock_converse"
	// ModeACP runs a local process communicating over the Agent Client Protocol on stdio.
	ModeACP APIMode = "acp"
	// ModeCodexAppServer runs a local coding agent app server over stdio backed by the provider's Responses API.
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

// Spec describes a registered provider kind, including its API mode, auth method, and defaults. A profile can define multiple
// providers sharing the same kind, each with its own settings and accounts.
type Spec struct {
	Name        string
	DisplayName string
	Description string
	SignupURL   string
	// Rank sets the 1-based display priority for prominent provider kinds (unranked kinds are sorted alphabetically).
	Rank int
	// BaseURL is the default endpoint URL, and BaseURLEnv is the environment variable overriding it.
	BaseURL    string
	BaseURLEnv string
	ModelsURL  string
	Mode       APIMode
	Auth       AuthKind
	// KeyHeader is the default HTTP header used for API keys (empty sends a bearer token).
	KeyHeader KeyHeader
	// KeyHeaders overrides KeyHeader per APIMode unless the provider's Key header setting is configured.
	KeyHeaders map[APIMode]KeyHeader
	KeyEnv     []string
	Aliases    []string
	Headers    map[string]string
	Local      bool
	Aggregator bool
	Hidden     bool
	// Owned reports whether the base URL is user-supplied (false on static specs before instance resolution).
	Owned  bool
	Vision bool
	// VisionToolMessages reports whether the API accepts images inside tool results.
	VisionToolMessages bool
	// RefuseToolImages reports whether the kind rejects images inside tool results even when the model supports vision.
	RefuseToolImages bool
	// ForwardMaxTokens reports whether helper calls forward the caller's output token cap to this kind.
	ForwardMaxTokens bool
	// SkipEmptyRetry reports whether empty chat-completions replies skip toolless retry.
	SkipEmptyRetry bool
	// CacheHeader is an optional response header name indicating a cache hit (e.g. "HIT").
	CacheHeader string
	// OmitTemperature reports whether requests omit the temperature field.
	OmitTemperature bool
	// DefaultMaxTokens is the default output token cap when unspecified, or 0 for uncapped.
	DefaultMaxTokens           int
	UnsupportedResponseFormats []string
	// ModelsDevID is the matching provider ID in the models.dev registry.
	ModelsDevID string
	// Encoding is the default tiktoken encoding name for models using this kind, or empty if unspecified.
	Encoding  string
	Hostnames []string
	// Lending declares where other plugins may send the kind's credential when they borrow it for requests of their own, or is nil when
	// the kind lends none.
	Lending *Lending
	// Claims reports whether address belongs to this kind when not covered by Hostnames or BaseURL.
	Claims func(address string) bool
	// Endpoints declares the address shapes this kind knows and the request format each requires. They do not make the kind own
	// those addresses; Hostnames, Claims and BaseURL do.
	Endpoints          []Endpoint
	AmbientCredentials bool

	// Settings lists provider-level config settings beyond title, base URL, default model, and models.
	Settings []config.Setting
	// Account lists account-level config settings (if nil, accounts store an API key).
	Account []config.Setting
	// Bound lists provider setting keys tied to BaseURL, cleared alongside account keys when moving to a new origin.
	Bound []string
	// HeaderSources lists extra HTTP headers read from environment variables or provider settings.
	HeaderSources []HeaderSource
	// UserEnv lists KeyEnv variables belonging to external user CLIs so icebath preserves them for child commands.
	UserEnv []string
	// Resolve returns a customized Spec derived from settings after BaseURL and DefaultModel are applied.
	Resolve func(spec Spec, settings config.View) Spec
	// Route customizes route after credential and model resolution (such as switching to a coding endpoint).
	Route func(route Route, settings config.View) Route
	// SignIn indicates accounts authenticate interactively rather than storing an API key unless one is provided.
	SignIn bool
	// SignInKey reports whether key is an interactive sign-in token rather than an API key.
	SignInKey func(key string) bool

	SupportsPromptCacheKey     bool
	NativeReasoningDetailsType string
	ProcessCommand             string
	ProcessArgs                []string
	ProcessCommandEnvVars      []string
	ProcessArgsEnvVar          string
	// CatalogFiles lists credential paths (with leading ~) watched for model catalog refreshes.
	CatalogFiles []string
	Hostname     string
	// FixedTemperature overrides the requested temperature for every request when non-nil.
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
	// ResponsesNewestReasoning keeps encrypted reasoning only on the newest assistant turn (plus compaction checkpoints).
	ResponsesNewestReasoning bool
	// ResponsesToolReasoningOff omits encrypted reasoning when the request ends on tool results.
	ResponsesToolReasoningOff bool
	// ResponsesAllTurns sends reasoning.context = "all_turns" so the model sees replayed reasoning from prior turns.
	ResponsesAllTurns bool
	// ResponsesCounts reports whether the Responses API supports responses/input_tokens.
	ResponsesCounts bool

	// MessagesPlatform names the cloud variant of the Messages format the kind speaks (PlatformBedrock or PlatformVertex), or is empty for the
	// plain format.
	MessagesPlatform string
	// MessagesLongContextBeta sends the 1M context beta header until rejected.
	MessagesLongContextBeta bool
	// MessagesBasicBetas omits fine-grained tool streaming and 1M context betas.
	MessagesBasicBetas bool
	// MessagesAPIVersion sets the default api-version query parameter when not present in the URL.
	MessagesAPIVersion string
	// MessagesCounts reports whether the Messages API supports messages/count_tokens.
	MessagesCounts bool
	// GeminiService identifies the Google Gemini backend ("studio" or "vertex"), or empty for others.
	GeminiService string

	// ListsContext reports whether the model listing endpoint includes context window sizes.
	ListsContext bool
	// ProbeAlways re-probes local model context windows instead of caching them.
	ProbeAlways bool
	// ListingRefusesKey indicates the models endpoint returns 401 even for valid keys.
	ListingRefusesKey bool
	// TierShares maps reply tier names to price multipliers (e.g. "0.5" for half price).
	TierShares map[string]string
	// Billed returns a price multiplier string for provider settings and facts, or empty for list prices.
	Billed func(settings config.View, facts Facts) string
	// Adjust mutates model Facts based on route and provider settings (such as region-restricted tiers).
	Adjust func(route Route, settings config.View, facts *Facts)
	// PriceSource returns standard and per-tier pricing from an external price list when listing and models.dev lack prices.
	PriceSource func(ctx context.Context, cfg *config.Config, route Route, facts Facts) (standard Price, tiers map[string]Price, ok bool)
	// Native reports whether an alternate address still serves the vendor's first-party API tiers.
	Native func(address string) bool
	// ListPrices is the domain for a first-party API billed at models.dev list prices over HTTPS.
	ListPrices string
	// Included reports whether usage is covered by a subscription rather than per-token billing.
	Included bool
	// Billing lists top-up and subscription usage pages for the vendor.
	Billing []Billing
	// AccountUsage fetches account quota and rate-limit state for route.
	AccountUsage func(ctx context.Context, cfg *config.Config, route Route) (*AccountUsage, error)
	// ResetUsage spends a banked quota reset for route unless not exhausted and force is false.
	ResetUsage func(ctx context.Context, cfg *config.Config, route Route, force bool) string

	// Request transformation hooks called by transport wires (nil hooks are no-ops).

	// Messages transforms wire messages before sending.
	Messages func(call *Call, messages []map[string]any) []map[string]any
	// DefaultReasoning returns the default Ask when a request omits reasoning (unset Ask omits reasoning fields).
	DefaultReasoning func(call *Call) Ask
	// Shape returns extra body fields and top-level override fields (including extra_headers) for reasoning and options.
	Shape func(call *Call) (extra, top map[string]any)
	// ExtraBody returns additional fields merged into every request body.
	ExtraBody func(call *Call) map[string]any
	// Pinned returns body fields enforced over request mutations (maps merge key-by-key), or nil.
	Pinned func(call *Call) map[string]any
	// OutputCap returns the max output token cap given requested (or 0), or 0 when uncapped (defaults to DefaultMaxTokens).
	OutputCap func(call *Call, requested int) int
	// RequestHeaders returns per-request headers layered over route headers.
	RequestHeaders func(call *Call) map[string]string
	// Prepare initializes the backend (e.g. starting a local server) and emits user-facing progress, returning the updated Route.
	Prepare func(ctx context.Context, cfg *config.Config, route Route, request *Request, emit StreamFunc) (Route, error)
	// Foundation returns the model that serves requests for model on route, such as the model an inference profile stands for, or model
	// itself when it names a model directly.
	Foundation func(ctx context.Context, client *http.Client, route Route, model string) string
	// ReasoningPayload builds the reasoning field for Responses requests (nil omits it).
	ReasoningPayload func(call *Call) map[string]any
	// Finish applies final mutations to a Responses request body.
	Finish func(call *Call, body map[string]any)
	// Replay selects persisted response metadata fields to include when replaying a turn.
	Replay func(call *Call, kept map[string]string) map[string]string
	// RejectionHint returns extra context lines to append to an error for status, baseURL, and message.
	RejectionHint func(status int, baseURL, message string) []string
	// Classify overrides failure classification (reason, kind, and recovery hints) before standard handling.
	Classify func(failure *APIError)
	// Codes maps provider-specific error codes to Reason values for the kind's own routes.
	Codes map[string]Reason
	// Wording declares the error text the kind's servers send, which the classifier matches on every route.
	Wording []Wording
	// Backoff returns a custom retry schedule for failure on attempt (1-based), or false to use the caller default.
	Backoff func(route Route, facts Facts, failure *APIError, attempt int, wait time.Duration) (retry Retry, ok bool)
	// RefreshNotice returns a custom status message after credential refresh (reason "unauthorized" or "stale"), or empty for default.
	RefreshNotice func(reason string) string
	// Carriers lists reasoning fields to replay (nil uses address defaults, and an empty slice disables replay).
	Carriers []string
	// EchoesReasoning reports whether tool-call turns fail when replayed assistant messages omit reasoning_content.
	EchoesReasoning bool
	// ReservedTools lists tool names reserved by the provider so agent tools are renamed.
	ReservedTools []string
	// ShortToolIDs reports whether tool call IDs are limited to 9 characters.
	ShortToolIDs bool
	// Blind reports whether no model using this kind supports image inputs.
	Blind bool
	// ModelLimits reports whether account quotas are tracked per model rather than account-wide.
	ModelLimits bool
	// ServedHeaders lists response headers identifying the serving model or deployment.
	ServedHeaders []string
	// CipherChars sets the characters-per-token ratio for encrypted reasoning without a reported token count; 0 uses default.
	CipherChars float64
	// ImageTypes lists supported image MIME types, or empty for defaults.
	ImageTypes []string
	// CapField specifies the chat completions output cap field (e.g. max_completion_tokens), defaulting to max_tokens.
	CapField string
	// ProgressStream reports whether the server streams prompt-processing progress.
	ProgressStream bool
	// TemplateCount reports whether token counting uses /apply-template and /tokenize.
	TemplateCount bool
	// CacheCeiling sets the maximum prompt cache TTL (e.g. "5m"), or empty to disable the cap.
	CacheCeiling string
	// AutoTier sets the maximum automatic prompt cache lifetime (e.g. "5m") when not user-configured.
	AutoTier string
	// CatalogMarkers reports whether the model listing specifies cache-write pricing.
	CatalogMarkers bool
	// ToolCache reports whether the API supports cache markers on tools and completed exchanges.
	ToolCache bool
	// CacheSlot sets the header pinning a prompt cache to a server slot.
	CacheSlot string
	// ResponseCacheOff sets headers that bypass response caching during prompt-cache keepalive replays.
	ResponseCacheOff map[string]string
	// CacheRetention sets the prompt cache retention parameter for Responses requests (e.g. "24h").
	CacheRetention string
	// Evicts returns the idle timeout before a managed server unloads a model and its cache, or 0 to disable.
	Evicts func(cfg *config.Config, route Route) time.Duration
	// Assist configures Google Code Assist API behavior, or nil if unused.
	Assist *Assist
	// PromptRefused names the parts of icebath's system prompt the service refuses requests over
	PromptRefused []string
}

// Lending declares the addresses a kind's borrowed credential may be sent to.
type Lending struct {
	// Domain is the domain, itself or one under it, a borrowed credential may be sent to over HTTPS. Requests go to the kind's BaseURL
	// when the credential's own address is outside it.
	Domain string
	// Overrides lists environment variables that move the address, honored only inside Domain.
	Overrides []string
}

// Assist configures Google Code Assist API behavior for interactive coding program sign-ins.
type Assist struct {
	// Shape customizes the generateContent envelope and request body once per top-level request (not continuations).
	Shape func(call *Call, envelope, request map[string]any)
	// Count adapts a token count request (nil sends the request unchanged).
	Count func(call *Call, request map[string]any)
	// Thinking reports whether the model requires original thought signatures when replaying thinking parts.
	Thinking func(call *Call) bool
	// Tools returns the tool schema compatibility mode for the model (nil uses defaults).
	Tools func(call *Call) Schemas
	// Plain sends requests over HTTP/1.1 without ALPN or an Accept header.
	Plain bool
	// Base normalizes the route address into the versioned API base requests go to. When nil, requests go to the route address, or the
	// kind's own Base URL when the route has none, with /v1internal added when it names no API version.
	Base func(address string) string
}

// MessagesPlatform cloud identifiers.
const (
	PlatformBedrock = "bedrock"
	PlatformVertex  = "vertex"
)

// GeminiService backend identifiers.
const (
	GeminiStudio = "studio"
	GeminiVertex = "vertex"
)

// Schemas configures tool schema compatibility for Code Assist API models.
type Schemas struct {
	// Strict strips non-core JSON schema keywords and moves constraints into descriptions.
	Strict bool
	// Flatten simplifies union schemas to their primary branch.
	Flatten bool
	// Placeholders adds a dummy required property to empty object schemas and strips it from tool calls.
	Placeholders bool
}

// Price represents per-million-token pricing in USD as decimal strings. Empty fields are unknown.
type Price struct {
	Input      string
	Output     string
	CacheRead  string
	CacheWrite string
	// CacheWriteLong is the price for cache writes retained an hour or longer.
	CacheWriteLong string
	// Request is the flat per-request price.
	Request string
	// Threshold is the prompt token count above which Above pricing applies (0 disables).
	Threshold int
	Above     *Price
	// URL is the pricing documentation URL, and Version is the pricing version label.
	URL     string
	Version string
	// Until is the expiration timestamp for this Price, after which Then applies.
	Until time.Time
	Then  *Price
}

// At returns the effective Price at moment by following Until/Then transitions.
func (p Price) At(moment time.Time) Price {
	for p.Then != nil && !p.Until.IsZero() && moment.After(p.Until) {
		p = *p.Then
	}
	return p
}

// Billing describes a vendor's billing and subscription usage URLs.
type Billing struct {
	Label string
	URL   string
	Hosts []string
	// Plan is the subscription usage page URL.
	Plan string
}

func ModelsURL(base string) string {
	if base == "" {
		return ""
	}
	return strings.TrimRight(base, "/") + "/models"
}

// Locate resolves the executable path for command using lookup, expanding ~ and $NAME and checking PATH and ~/.local/bin.
func Locate(command string, lookup func(name string) (string, bool)) (string, bool) {
	command = strings.TrimSpace(command)
	if command == "" {
		return "", false
	}
	env := func(name string) string {
		value, _ := lookup(name)
		return value
	}
	if strings.ContainsAny(command, "/"+string(filepath.Separator)) {
		named, err := filepath.Abs(os.Expand(fsx.ExpandFrom(command, env), func(name string) string {
			if value, ok := lookup(name); ok {
				return value
			}
			return "${" + name + "}"
		}))
		if err != nil {
			return "", false
		}
		found, err := exec.LookPath(named)
		return found, err == nil
	}
	if found, err := exec.LookPath(command); err == nil {
		return found, true
	}
	home := fsx.ExpandFrom("~", env)
	if home == "~" {
		return "", false
	}
	found, err := exec.LookPath(filepath.Join(home, ".local", "bin", command))
	return found, err == nil
}

func (s Spec) Label() string {
	if s.DisplayName != "" {
		return s.DisplayName
	}
	return s.Name
}

// ModeAt returns the format the first of kinds declares as the only one address serves, or empty when none declares one.
func ModeAt(address string, kinds ...Spec) APIMode {
	for _, kind := range kinds {
		if mode := kind.only(address); mode != "" {
			return mode
		}
	}
	return ""
}

// Owns reports whether address belongs to s via Own, Claims, BaseURL, Hostnames, or MetadataHostnames.
func (s Spec) Owns(address string) bool {
	if s.Own() {
		return true
	}
	if httpx.BaseHost(address) == "" {
		return false
	}
	if s.Claims != nil && s.Claims(address) {
		return true
	}
	domains := append([]string{httpx.BaseHost(s.BaseURL)}, s.Hostnames...)
	domains = append(domains, s.MetadataHostnames...)
	return slices.ContainsFunc(domains, func(domain string) bool { return httpx.BaseHostMatches(address, domain) })
}

// effortTitles maps effort keys to UI labels.
var effortTitles = sync.OnceValue(func() map[string]string {
	return map[string]string{"none": "No reasoning", "minimal": "Minimal", "low": "Low", "medium": "Medium", "high": "High",
		"xhigh": "Extra high", "max": "Maximum"}
})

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
	// Provider is the profile provider key.
	Provider string
	// Spec is the provider kind name.
	Spec    string
	Model   string
	BaseURL string
	// Address preserves the raw BaseURL text (with ${NAME}) for display and logging.
	Address Written
	APIKey  string
	Headers map[string]string
	Mode    APIMode
	Auth    AuthKind
	// KeyHeader is the HTTP header carrying the route's API key.
	KeyHeader KeyHeader
	Local     bool
	// Account is the active account name, or empty for env/external credentials.
	Account string
	// Sign signs requests using schemes such as AWS SigV4; nil when unused.
	Sign func(request *http.Request, body []byte) error
	// Region is the signing or serving region (e.g. an AWS region), or empty if none.
	Region string
	// Endpoint resolves auxiliary service URLs in a region (nil for single-endpoint providers).
	Endpoint func(service, region string) (string, error)
	// Project is the Google Cloud project ID for Code Assist requests.
	Project string
	// Keeper manages credential renewal and failover for this route.
	Keeper *Keeper
	// Resolved is the provider Spec with profile settings applied, or nil if unowned.
	Resolved *Spec
	// Command and Args override the launched executable and arguments when set.
	Command string
	Args    []string
	// Token dynamically mints a per-request credential (nil for static API keys).
	Token func(ctx context.Context) (string, error)
	// Identity is the non-secret principal label or key command description.
	Identity string
}

// Shown returns the route address for display, preserving ${NAME} references from Address.
func (r Route) Shown() string {
	return r.Address.Put(r.BaseURL)
}

// Key returns the credential string for this route, invoking Token if configured.
func (r Route) Key(ctx context.Context) (string, error) {
	if r.Token == nil {
		return strings.TrimSpace(r.APIKey), nil
	}
	key, err := r.Token(ctx)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(key), nil
}

// KeyForm returns the KeyHeader for API requests on this route.
func (r Route) KeyForm() KeyHeader {
	if r.Resolved != nil && r.Auth != AuthOAuth && r.Auth != AuthGCPOAuth {
		if form, ok := r.Resolved.KeyHeaders[r.Mode]; ok {
			return form
		}
	}
	return r.ModelsKeyForm()
}

// ModelsKeyForm returns the KeyHeader for non-API requests such as model listings and probes.
func (r Route) ModelsKeyForm() KeyHeader {
	if r.Auth == AuthOAuth || r.Auth == AuthGCPOAuth {
		return KeyBearer
	}
	return r.KeyHeader
}

// Written pairs a raw user-written config string (with ${NAME}) with its expanded value.
type Written struct {
	As   string
	Read string
	Set  bool
}

// Put replaces the expanded prefix in text with the raw written form in w to avoid leaking env var values.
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

// Keeper manages route credential recovery and replacement on request failures.
type Keeper struct {
	// Lifted clears account rate-limit state after the provider confirms a reset.
	Lifted func()
	// Recover returns a fallback Route with a refreshed or alternate account credential, or false if none is available.
	Recover func(ctx context.Context, failure *APIError) (Route, bool)
	// Replace refreshes the current account's credential in place without rotating accounts or benching the account.
	Replace func(ctx context.Context) (string, bool)
}

// ReasoningRequest specifies requested reasoning effort ("none", "false", or "disabled" to disable, or empty for model default).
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
	// CacheScope identifies the prompt cache sharing scope (usually SessionID, or the root session across compactions).
	CacheScope string
	// Temperature overrides the model default sampling temperature when non-nil.
	Temperature *float64
	// Format constrains the reply to a structured JSON schema when non-nil.
	Format *Format
	// Extra supplies top-level request body overrides (such as provider options).
	Extra map[string]any
	// StaticSystemPrefix is the cross-session static system prompt prefix eligible for block caching.
	StaticSystemPrefix string
	// WebSearch identifies the web_search backend for server-side search substitution.
	WebSearch string
	// Config overrides the active profile config for this request when non-nil.
	Config *config.Config
	// Deadline caps the total wait duration for silent streams when non-zero.
	Deadline time.Time
	// UserTurn reports whether this request starts a user turn rather than continuing after tool calls.
	UserTurn bool
	// Source identifies the session origin (cli, tui, cron, subagent, or oneshot) for prompt cache TTL tuning.
	Source string
	// Classify allows plugins to adjust failure classification before standard transport handling.
	Classify func(failure *APIError)
	// Session provides session callbacks for providers that execute turns autonomously.
	Session *Session
	// Fresh requests bypassing provider response caches (such as during an empty-reply retry).
	Fresh bool
	// Sending receives each outgoing attempt and its serialized request body.
	Sending func(Sent)
	// SessionSystem is the system prompt prefix preceding session-specific overlays for prompt cache splitting.
	SessionSystem string
	// CacheTier specifies the automatic prompt cache lifetime (such as "5m" or "1h").
	CacheTier string
	// DataUse lists content data-use restrictions (such as "no_training" or "zero_retention").
	DataUse []string
}

// Format defines a JSON schema constraint for structured outputs.
type Format struct {
	Name   string
	Schema map[string]any
	Strict bool
}

type Response struct {
	Message      *sessionsv1.Message
	FinishReason string
	// Usage reports token counts for the request when provided by the backend.
	Usage *Usage
	// Header holds response headers such as rate-limit metadata.
	Header http.Header
	// Cut describes premature stream termination, a runaway loop cutoff, or the tool calls the output limit cut.
	Cut *Cut
	// Model is the actual serving model ID reported by the provider.
	Model string
	// Refused records a requested speed tier rejected by the provider (falling back to standard tier).
	Refused string
	// ID is the provider-assigned response ID.
	ID string
	// Upstream identifies the backing provider behind a router, if reported.
	Upstream string
	// Sent records the request attempt that produced this response.
	Sent *Sent
	// Sealed indicates reasoning arrived as signed thinking or an opaque carrier rather than plain text.
	Sealed bool
	// Declined holds an inline refusal message returned alongside a success status.
	Declined string
	// Exhausted reports that generation stopped incomplete due to output token exhaustion.
	Exhausted bool
	// Dropped lists digests of replayed reasoning items rejected by the provider.
	Dropped []string
	// Compacted reports that the provider performed server-side conversation compaction.
	Compacted bool
}

// Cut describes a response truncated before normal completion.
type Cut struct {
	// Stream reports whether the stream closed prematurely before hitting the output limit.
	Stream bool
	// CleanEOF reports whether the stream closed without an explicit error or finish event.
	CleanEOF bool
	// Dropped lists tools that had incomplete calls when the reply ended (due to a broken stream or output limit).
	Dropped []string
	// Runaway reports whether the stream was aborted due to a repetitive output loop.
	Runaway bool
	// Overflow reports whether stream truncation occurred due to context overflow.
	Overflow bool
}

// Usage records token counts for a request across input, cache, output, and reasoning categories.
type Usage struct {
	Input      int64
	CacheRead  int64
	CacheWrite int64
	Output     int64
	Reasoning  int64
	// Tier identifies a non-standard speed or service tier (e.g. "fast" or "ultrafast") for billing.
	Tier string
	// Writes splits CacheWrite tokens by retention lifetime when reported by the provider.
	Writes Writes
}

// WriteTiers lists prompt cache retention lifetimes in Writes index order.
var WriteTiers = [4]string{"5m", "30m", "1h", "12h"}

// Writes stores cache write token counts indexed by WriteTiers.
type Writes [4]int64

// Of: returns the cache write tokens for tier, or 0 if tier is not in WriteTiers.
func (w Writes) Of(tier string) int64 {
	if i := slices.Index(WriteTiers[:], tier); i >= 0 {
		return w[i]
	}
	return 0
}

// WithWriteTier attributes unsplit CacheWrite tokens to tier when tier is 1h or longer.
func (u Usage) WithWriteTier(tier string) Usage {
	i := slices.Index(WriteTiers[:], tier)
	if u.Writes != (Writes{}) || u.CacheWrite <= 0 || i < slices.Index(WriteTiers[:], "1h") {
		return u
	}
	u.Writes[i] = u.CacheWrite
	return u
}

// Prompt returns total input tokens including cached reads and writes.
func (u Usage) Prompt() int64 {
	return u.Input + u.CacheRead + u.CacheWrite
}

// Add sums token counts across two Usage values, keeping the first non-empty Tier and dropping per-tier write splits.
func (u Usage) Add(other Usage) Usage {
	return Usage{Input: u.Input + other.Input, CacheRead: u.CacheRead + other.CacheRead, CacheWrite: u.CacheWrite + other.CacheWrite,
		Output: u.Output + other.Output, Reasoning: u.Reasoning + other.Reasoning, Tier: cmp.Or(u.Tier, other.Tier)}
}

// Sent records a serialized outgoing request attempt.
type Sent struct {
	Route Route
	Mode  APIMode
	URL   string
	// Header and Body hold the final outgoing headers and JSON payload after middleware transforms.
	Header http.Header
	Body   []byte
	At     time.Time
	// Attempt summarizes prompt cache and reasoning flags present in Body.
	Attempt Attempt
	// Trace records per-middleware debug metadata.
	Trace []map[string]any
	// DataUse lists content data-use restrictions applied to this attempt.
	DataUse []string
}

// Attempt summarizes cache and reasoning parameters in a sent request body.
type Attempt struct {
	Marker, Tier, Retention string
	Marked, Budget, Effort  bool
}

// Replayer resends a recorded attempt with a bounded output cap for prompt cache keepalive.
type Replayer interface {
	// Bounds reports whether sent can be replayed with max output cap.
	Bounds(sent *Sent, cap int) bool
	// Replay resends sent non-streamed with max output cap.
	Replay(ctx context.Context, sent *Sent, cap int) (*Response, error)
}

type EventKind string

const (
	EventTextDelta      EventKind = "text_delta"
	EventReasoningDelta EventKind = "reasoning_delta"
	// EventStatus emits a user-visible status line (such as retrying a stalled stream).
	EventStatus EventKind = "status"
	// EventWait updates a transient in-place progress message (an empty line clears it).
	EventWait EventKind = "wait"
	// EventActivity signals request liveness without appearing in the transcript.
	EventActivity EventKind = "activity"
	// EventToolStart indicates the model began streaming a tool call.
	EventToolStart EventKind = "tool_start"
	// EventStep records an autonomous provider step (such as a command execution) directly into the session.
	EventStep EventKind = "step"
	// EventProgress updates live output for an autonomous provider step.
	EventProgress EventKind = "progress"
	// EventOpened fires when response headers or account rate limits arrive before reply content.
	EventOpened EventKind = "opened"
)

type StreamEvent struct {
	Kind EventKind
	Text string
	// Message is the step message for EventStep.
	Message *sessionsv1.Message
	// Call and Tool identify the active tool call for EventProgress.
	Call, Tool string
	// Header holds response headers for EventOpened.
	Header http.Header
	// Limits holds out-of-band rate limits reported on EventOpened.
	Limits *RateLimits
	// Ran marks an autonomous provider tool step for accounting, and Paths lists files modified by that step.
	Ran   bool
	Paths []string
}

// Delivers reports whether the event emits reply content (text, reasoning, or a step) that cannot be safely replayed.
func (e StreamEvent) Delivers() bool {
	return e.Kind == EventTextDelta || e.Kind == EventReasoningDelta || e.Kind == EventStep
}

type StreamFunc func(StreamEvent) error

type Client interface {
	Route() Route
	Stream(ctx context.Context, request *Request, fn StreamFunc) (*Response, error)
}

// Counter is implemented by clients with native backend token counting (such as Messages count_tokens or Responses input_tokens).
type Counter interface {
	Count(ctx context.Context, request *Request) (int, error)
}

// ErrNoCount indicates the provider does not support native token counting.
var ErrNoCount = errors.New("This provider does not support token counting.")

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
	// ErrQuota means the account is out of credit or quota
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
	// Body is the decoded error object, and Type and Code are its type and code fields when present.
	Body map[string]any
	Type string
	Code string
	// Reason is the classified failure cause, Hints provides recovery actions, and Retry, Compress, Rotate, and Fallback override Hints when non-nil.
	Reason                            Reason
	Hints                             Hints
	Retry, Compress, Rotate, Fallback *bool
	Context                           map[string]any
	// Own reports whether Message was generated by icebath rather than returned by the provider.
	Own bool
	// WindowOpen reports that account rate-limit windows remain open, indicating a transient throttle rather than an exhausted account.
	WindowOpen bool
	// Unverified reports a billing refusal inferred from a message format also used for content filters.
	Unverified bool
	// Spent reports a message indicating an exhausted quota or account limit rather than a transient rate limit.
	Spent bool
	// Upstream identifies the upstream provider reported by an aggregator on failure.
	Upstream string
	// Transport is "timeout" or "connection" for network failures, or empty otherwise.
	Transport string
	// Structured reports an error response with a structured error body despite missing an HTTP status.
	Structured bool
	// QuotaWindow reports a refusal mentioning a spent quota window (such as daily or weekly).
	QuotaWindow bool
	// RouteRejects reports a refusal indicating the route does not serve the requested model.
	RouteRejects bool
	// Disconnected reports a dropped connection without an HTTP status, and Unexplained reports an unclassified HTTP 400.
	Disconnected, Unexplained bool
	// Window identifies the unified rate-limit plan window rejecting the request (such as five_hour).
	Window string
}

// Hints specifies recovery actions for a request failure.
type Hints struct{ Retry, Compress, Rotate, Fallback bool }

// kindHints maps ErrorKind values to default recovery hints when Reason is unset.
var kindHints = sync.OnceValue(func() map[ErrorKind]Hints {
	return map[ErrorKind]Hints{
		ErrAuth:            {Rotate: true, Fallback: true},
		ErrQuota:           {Rotate: true, Fallback: true},
		ErrRateLimit:       {Retry: true, Rotate: true, Fallback: true},
		ErrServer:          {Retry: true},
		ErrNetwork:         {Retry: true},
		ErrEmptyResponse:   {Retry: true},
		ErrContextOverflow: {Retry: true, Compress: true},
		ErrModelNotFound:   {Fallback: true},
		ErrContentFilter:   {Fallback: true},
		ErrInvalidRequest:  {Fallback: true},
	}
})

func (e *APIError) Error() string {
	if message := strs.Sentence(e.Message); e.Own && message != "" {
		return message
	}
	who, model := cmp.Or(e.Provider, "The provider"), cmp.Or(e.Model, "the model")
	status := ""
	if e.StatusCode > 0 {
		status = fmt.Sprintf(", HTTP %d", e.StatusCode)
	}
	lead := e.reasonLead(who, model, status)
	if lead == "" {
		lead = e.kindLead(who, model, status)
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
	return lead + "\n" + who + ": " + first
}

// reasonLead formats a specific error summary for reasons where kindLead would be inaccurate.
func (e *APIError) reasonLead(who, model, status string) string {
	switch e.Reason {
	case ReasonOverloaded:
		return who + " is overloaded" + status + ". Try again shortly."
	case ReasonUpstreamRateLimit:
		return cmp.Or(e.Upstream, "The upstream provider behind "+who) + " is rate-limiting " + model + status +
			". Wait a moment, or type /model to pick another model."
	case ReasonUpstreamBlocked:
		return "A firewall or proxy in front of " + who + " blocked the request" + status +
			". Try again later, or type /model to pick another provider."
	case ReasonRegionBlocked:
		return who + " does not serve " + model + " in your region" + status + ". Type /model to pick another provider."
	case ReasonCertificate:
		return "icebath could not verify the TLS certificate for " + who + status +
			". Check the provider URL and system certificates."
	case ReasonEntitlement:
		return who + " does not allow this account to use " + model + status + ". Type /model to pick another."
	case ReasonPolicyBlocked:
		return who + " blocked the request under its account policy" + status +
			". Check account settings with the provider, or type /model to pick another model."
	case ReasonDataPolicy:
		return who + " cannot serve " + model + " within the session's data-use limits" + status +
			". Type /model to pick another model or provider."
	}
	return ""
}

// kindLead formats the default error summary for e.Kind.
func (e *APIError) kindLead(who, model, status string) string {
	switch e.Kind {
	case ErrAuth:
		return who + " rejected the account" + status + ". Type /providers to sign in again or update its API key."
	case ErrRateLimit:
		return who + " is rate-limiting " + model + status + ". Wait a moment and try again."
	case ErrQuota:
		return who + " reports the account is out of credit or quota for " + model + status + "."
	case ErrContextOverflow:
		return "The session exceeds the context limit for " + model + " on " + who + status + ". Type /compress to summarize it, or /new to start a new session."
	case ErrModelNotFound:
		return who + " does not recognize model " + model + status + ". Type /model to pick another."
	case ErrServer:
		return who + " returned an internal error" + status + ". Try again shortly."
	case ErrNetwork:
		return "icebath could not reach " + who + status + ". Check your connection and try again."
	case ErrContentFilter:
		return who + "'s safety filter blocked the request" + status + ". Rephrase your message, or type /model to pick another model."
	case ErrEmptyResponse:
		return who + " returned an empty reply" + status + ". Send your message again."
	}
	return who + " rejected the request for " + model + status + "."
}

func (e *APIError) Unwrap() error {
	return e.Err
}

// verdict returns effective recovery hints from Reason, or from Kind if Reason is empty.
func (e *APIError) verdict() Hints {
	if e.Reason != "" {
		return e.Hints
	}
	return kindHints()[e.Kind]
}

// Retryable reports whether the request may be retried without context compression.
func (e *APIError) Retryable() bool {
	if e.Retry != nil {
		return *e.Retry
	}
	hints := e.verdict()
	return hints.Retry && !hints.Compress
}

// Compressible reports whether context compression can resolve the failure.
func (e *APIError) Compressible() bool {
	if e.Compress != nil {
		return *e.Compress
	}
	return e.verdict().Compress
}

// Rotates reports whether rotating to another account credential may resolve the failure.
func (e *APIError) Rotates() bool {
	if e.Rotate != nil {
		return *e.Rotate
	}
	return e.verdict().Rotate
}

// FallsBack reports whether the session should fall back to another model.
func (e *APIError) FallsBack() bool {
	if e.Fallback != nil {
		return *e.Fallback
	}
	return e.verdict().Fallback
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

// Live is implemented by registrants with provider kinds that change dynamically at runtime (such as profile extensions).
// Live specs are checked after fixed specs and skipped if they collide with a fixed name or alias.
type Live interface {
	Registrant
	Live() []Spec
}

// Primary is implemented by the registrant owning the default provider and model config keys for new sessions.
type Primary interface {
	Primary() (provider, model string)
}

type Registry struct {
	registrants registry.List[Registrant]
	// mu guards index, which caches the fixed spec kinds and is rebuilt when the registrant count changes.
	mu    sync.Mutex
	index *kinds
}

// kinds indexes fixed spec names and aliases for fast lookup.
type kinds struct {
	plugins        int
	names, aliases map[string]Registrant
}

// Register adds a registrant to the registry.
func (r *Registry) Register(registrant Registrant) {
	if registrant != nil {
		r.registrants.Register(registrant)
	}
}

// Plugins returns the number of registered provider plugins.
func (r *Registry) Plugins() int {
	return r.registrants.Len()
}

// leaves returns all registered provider plugins in registration order.
func (r *Registry) leaves() []Registrant {
	return r.registrants.All()
}

// kinds builds or returns the cached lookup table for fixed provider specs and aliases. Building it refuses two kinds that claim the same
// host, domain or path ending.
func (r *Registry) kinds() *kinds {
	count := r.registrants.Len()
	r.mu.Lock()
	made := r.index
	r.mu.Unlock()
	if made != nil && made.plugins == count {
		return made
	}
	made = &kinds{plugins: count, names: map[string]Registrant{}, aliases: map[string]Registrant{}}
	var fixed []Spec
	for _, plugin := range r.leaves() {
		for _, spec := range plugin.Specs() {
			fixed = append(fixed, spec)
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
	exclusive(fixed)
	r.mu.Lock()
	r.index = made
	r.mu.Unlock()
	return made
}

// named returns the fixed or live Spec with the exact name.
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

// Specs returns all fixed specs followed by live specs.
func (r *Registry) Specs() []Spec {
	var specs []Spec
	for _, registrant := range r.leaves() {
		specs = append(specs, registrant.Specs()...)
	}
	return append(specs, r.Live()...)
}

// Live returns dynamic specs from Live registrants, deduplicated and skipping fixed names or aliases.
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

// Primary returns the default provider and model config keys from the Primary registrant, or false if none is registered.
func (r *Registry) Primary() (provider, model string, ok bool) {
	for _, registrant := range r.leaves() {
		if owner, owns := registrant.(Primary); owns {
			provider, model = owner.Primary()
			return provider, model, true
		}
	}
	return "", "", false
}

// Chooser is implemented by registrants that store a provider selection key cleared on sign-out.
type Chooser interface {
	Choice() string
}

// Choices returns unique provider selection keys from registered Choosers in registration order.
func (r *Registry) Choices() []string {
	var keys []string
	for _, registrant := range r.leaves() {
		chooser, ok := registrant.(Chooser)
		if !ok {
			continue
		}
		if key := strings.TrimSpace(chooser.Choice()); key != "" && !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	return keys
}

// Shortcutted is implemented by the registrant owning the model shortcuts config table.
type Shortcutted interface {
	ShortcutsKey() string
}

// ShortcutsKey returns the model shortcuts config key, or empty if none is registered.
func (r *Registry) ShortcutsKey() string {
	for _, registrant := range r.leaves() {
		if owner, owns := registrant.(Shortcutted); owns {
			return owner.ShortcutsKey()
		}
	}
	return ""
}

// LaunchEnv returns environment variable names controlling ACP process commands and arguments.
func (r *Registry) LaunchEnv() []string {
	var names []string
	for _, spec := range r.Specs() {
		if spec.Mode != ModeACP && spec.ProcessCommand == "" {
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

// CredentialEnv returns environment variable names holding credentials, endpoints, or custom headers (excluding UserEnv).
func (r *Registry) CredentialEnv() []string {
	var names []string
	for _, spec := range r.Specs() {
		variables := append(slices.Clone(spec.KeyEnv), spec.BaseURLEnv)
		for _, source := range spec.HeaderSources {
			variables = append(variables, source.Variable)
		}
		for _, name := range variables {
			if name = strings.TrimSpace(name); name != "" && !slices.Contains(spec.UserEnv, name) {
				names = append(names, name)
			}
		}
	}
	return names
}

// RouteSpec returns the resolved Spec for route, falling back to a registry lookup by route.Spec.
func (r *Registry) RouteSpec(route Route) (Spec, bool) {
	if route.Resolved != nil {
		return *route.Resolved, true
	}
	return r.Spec(route.Spec)
}

// Spec looks up a registered Spec by name or alias.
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
