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
	// ModeACP runs a program on this computer that answers over the Agent Client Protocol on its standard streams
	ModeACP APIMode = "acp"
	// ModeCodexAppServer runs a coding agent program as an app server on its standard streams for each turn, with the provider's
	// Responses API behind the program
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

// Spec describes a provider kind that a plugin registers: its API, how it signs in and its defaults. A profile can have several
// providers that use one kind, and each provider has its own settings and accounts
type Spec struct {
	Name        string
	DisplayName string
	Description string
	SignupURL   string
	// Rank is the place among the well-known kinds that the user sees first when adding a provider, with 1 at the top. A kind without a
	// rank is listed by its name with the other kinds
	Rank int
	// BaseURL is the starting address for every provider with this kind, and BaseURLEnv is the variable that sets the address for all
	// of them
	BaseURL    string
	BaseURLEnv string
	ModelsURL  string
	Mode       APIMode
	Auth       AuthKind
	// KeyHeader is the header that the kind's API keys go in, the default of every provider's Key header setting. Empty sends a bearer token
	KeyHeader KeyHeader
	// KeyHeaders maps an API to the header that the kind's API keys go in over that API, over KeyHeader, for a vendor whose APIs read a key
	// from different headers. A provider whose Key header setting is set sends its keys in that header over every API
	KeyHeaders map[APIMode]KeyHeader
	KeyEnv     []string
	Aliases    []string
	Headers    map[string]string
	Local      bool
	Aggregator bool
	Hidden     bool
	// Owned reports the kind of a provider of the profile that leaves the address to the user, as Own reads the kind before the provider's
	// own address is applied. False on a kind as its plugin registers it, where Own tells
	Owned  bool
	Vision bool
	// VisionToolMessages reports whether the kind's API takes pictures inside tool results.
	VisionToolMessages bool
	// RefuseToolImages reports whether the kind refuses images inside tool results even for models that see images.
	RefuseToolImages bool
	// ForwardMaxTokens reports whether helper calls forward the caller's output token cap to this kind.
	ForwardMaxTokens bool
	// SkipEmptyRetry reports whether empty chat-completions replies should not trigger a toolless retry.
	SkipEmptyRetry bool
	// CacheHeader is an optional response header name that indicates a cache hit (e.g. "HIT").
	CacheHeader string
	// OmitTemperature reports whether requests with this kind are sent without a temperature.
	OmitTemperature bool
	// DefaultMaxTokens is the output cap for a request that does not ask for a cap. Zero means the request has no cap.
	DefaultMaxTokens           int
	UnsupportedResponseFormats []string
	// ModelsDevID is the models.dev provider with the rows that describe the kind's models.
	ModelsDevID string
	// Encoding is a tiktoken encoding name that the kind declares for all its models, such as the encoding that every served model uses
	// to count tokens. It is empty when the kind does not declare an encoding.
	Encoding  string
	Hostnames []string
	// Claims reports whether an address that neither Hostnames nor the kind's own address names is the kind's own all the same, such
	// as its API's host in any region. Nil for a kind with no such addresses
	Claims             func(address string) bool
	AmbientCredentials bool

	// Settings lists the settings that every provider with this kind keeps besides its title, base URL, default model and models. Each
	// setting is keyed by its name below the provider
	Settings []config.Setting
	// Account lists the fields that every provider account with this kind keeps, each keyed by its name below the account. Without
	// fields, an account keeps an API key
	Account []config.Setting
	// Bound lists the kind settings that hold or name a credential for the provider's address, such as the variable a custom provider
	// reads its key from. A move of the provider to another origin removes them with the accounts' keys
	Bound []string
	// HeaderSources lists the headers that providers with this kind send from variables and from their settings, such as OpenAI-Project
	// from OPENAI_PROJECT_ID. Additional checks each header and joins it to every request
	HeaderSources []HeaderSource
	// UserEnv lists the variables of KeyEnv that a program of the user's own sets and keeps its sign-in in, such as the token Claude Code
	// sets. icebath reads them as keys, and commands still get them, so that program stays signed in when the agent runs it
	UserEnv []string
	// Resolve returns the kind the way one provider has it, built from the provider settings once its base URL and default model are
	// set. It is for a kind with an API or address that depends on more settings
	Resolve func(spec Spec, settings config.View) Spec
	// Route returns the route for a request once its credential and model are known. It is for a kind with an API or address that
	// depends on the credential or model, such as the coding endpoint for a coding plan key. It receives the provider settings, where the
	// API setting, when set, is the user's choice of API
	Route func(route Route, settings config.View) Route
	// SignIn is set when the kind's accounts sign in instead of storing an API key, unless the user gives a key. An account without a
	// credential shows Not signed in instead of Not connected.
	SignIn bool
	// SignInKey reports whether a key given for the kind's address is a sign-in's token and not an API key, for a route of another kind at
	// that address. Nil for a kind whose keys are all API keys
	SignInKey func(key string) bool

	SupportsPromptCacheKey     bool
	NativeReasoningDetailsType string
	ProcessCommand             string
	ProcessArgs                []string
	ProcessCommandEnvVars      []string
	ProcessArgsEnvVar          string
	// CatalogFiles lists the files where the program of a kind that runs one keeps its sign-in, a path that starts at the home folder
	// written with ~. A change to one of them reads the models the program offers again
	CatalogFiles []string
	Hostname     string
	// FixedTemperature is the temperature for every request with this kind. When nil, each request uses the temperature it requests.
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
	// ResponsesNewestReasoning reports whether the kind's Responses API takes the encrypted reasoning of one earlier reply only, so only
	// the newest assistant turn that has some replays it. Compaction checkpoints replay on every turn
	ResponsesNewestReasoning bool
	// ResponsesToolReasoningOff reports whether the kind's Responses API refuses encrypted reasoning while the input ends on the results
	// of the last reply's tool calls, so such a request neither replays nor asks for it
	ResponsesToolReasoningOff bool
	// ResponsesAllTurns reports whether the kind's Responses API takes reasoning.context all_turns, which has the model read the replayed
	// reasoning of earlier user turns
	ResponsesAllTurns bool
	// ResponsesCounts reports whether the kind's Responses API counts the input tokens of a request at responses/input_tokens
	ResponsesCounts bool

	// MessagesPlatform names the cloud that serves the kind's Anthropic Messages requests in its own form: bedrock for Bedrock's
	// InvokeModel, vertex for Vertex AI's rawPredict. Empty for the Messages API itself
	MessagesPlatform string
	// MessagesLongContextBeta reports whether the kind's Messages API gates the 1M window behind its beta, which every request then asks
	// for until a refusal drops it
	MessagesLongContextBeta bool
	// MessagesBasicBetas reports whether the kind's Messages API refuses the fine-grained tool streaming and 1M window betas
	MessagesBasicBetas bool
	// MessagesAPIVersion is the api-version query the kind's Messages API takes on every request, sent unless the address names one
	MessagesAPIVersion string
	// MessagesCounts reports whether the kind's Messages API counts the input tokens of a request at messages/count_tokens
	MessagesCounts bool
	// GeminiService names the Google service whose Gemini API the kind speaks: studio for Google AI Studio, vertex for Vertex AI. Each
	// takes only its own API keys that start with AQ., and Vertex AI counts a request's contents as they stand. Empty for any other
	GeminiService string
	// AddressMode returns the API that an address of the kind serves in place of chat completions, such as a native API that the address
	// serves alone, and empty where chat completions stand
	AddressMode func(address string) APIMode

	// ListsContext reports whether the kind's models listing states each model's context window, which icebath reads before any other
	// source knows the window
	ListsContext bool
	// ProbeAlways reports whether the kind's context windows change with the models it serves, so a found window is asked again
	// instead of kept
	ProbeAlways bool
	// ListingRefusesKey reports whether the kind's models listing answers 401 even for a working key, so a refused listing says nothing
	// about the key
	ListingRefusesKey bool
	// TierShares maps each tier name in the reply to the share of the standard model price that a request served by the tier costs. It
	// is for a vendor that prices its tiers as one share of every model price instead of model by model, such as the decimal 0.5 for half
	TierShares map[string]string
	// Billed returns the share of the published prices that one provider with this kind bills, read from the provider settings and the
	// known model facts. For example, a deployment in a data zone bills 1.1. An empty share means the published prices. Billed is nil
	// when every provider with this kind has the same prices
	Billed func(settings config.View, facts Facts) string
	// Adjust changes the model facts for one provider's settings and the route the facts are for, such as a larger window that a setting
	// asks the provider to give, or a speed tier that the region of the route's address does not serve. It is nil when no setting or
	// route with this kind changes a fact.
	Adjust func(route Route, settings config.View, facts *Facts)
	// PriceSource returns the route's model prices from a price list that the kind publishes outside its models listing, such as a
	// cloud's public retail price list. It returns the standard price and the price at each speed or service tier, keyed by tier name.
	// The pricing code asks it when neither the listing nor the models.dev registry states a price. ok is false when the list has no
	// price for the model. PriceSource is nil when the kind has no such list
	PriceSource func(ctx context.Context, cfg *config.Config, route Route, facts Facts) (standard Price, tiers map[string]Price, ok bool)
	// Native reports whether an address away from the origin of BaseURL is one more where the vendor's own API answers, so the speed and
	// service modes models.dev states for the kind's models hold there too, such as a data-residency host that serves the same tiers. Nil
	// for a kind with none
	Native func(address string) bool
	// ListPrices is the domain for a first-party API billed per token at the models.dev list prices, for requests sent there over https
	ListPrices string
	// Included reports whether a subscription covers the requests instead of billing them
	Included bool
	// Billing lists the pages where the user adds credit, for the vendors that the kind reaches
	Billing []Billing
	// AccountUsage returns the limits on the account that a route with this kind uses to sign in. It asks in the environment from the
	// route's profile. It is nil when the kind has no account to check
	AccountUsage func(ctx context.Context, cfg *config.Config, route Route) (*AccountUsage, error)
	// ResetUsage spends one banked reset for the account limits in the environment from the route's profile, unless the limits are not
	// spent and force is false. It returns a line that reports the result
	ResetUsage func(ctx context.Context, cfg *config.Config, route Route, force bool) string

	// The hooks below change the requests sent to a provider with this kind. The wire that sends a request calls each hook, and a nil
	// hook changes nothing

	// Messages rewrites the wire messages for the kind, for example by taking out fields that its schema refuses
	Messages func(call *Call, messages []map[string]any) []map[string]any
	// DefaultReasoning returns the reasoning to send with a request that does not ask for reasoning. An unset Ask means the request is
	// sent without reasoning
	DefaultReasoning func(call *Call) Ask
	// Shape returns the fields that the kind sets for the request reasoning and the kind's own options. The extra fields go into the
	// body after the request fields, and the top fields go over the request's top fields, where extra_headers holds the request headers
	Shape func(call *Call) (extra, top map[string]any)
	// ExtraBody returns fields to add to every request body with this kind, such as its session or routing options
	ExtraBody func(call *Call) map[string]any
	// Pinned returns the fields every body of a request with this kind keeps whatever changes it on the way to the provider, such as the
	// routing its data use limits ask: a map value is laid key by key over the object the body holds there, and extra_headers holds headers
	// the request keeps the same way. nil for none
	Pinned func(call *Call) map[string]any
	// OutputCap returns the output cap to send with a request, given the cap the request asks for or 0. A returned 0 sends the request
	// without a cap. Without the hook, a request that does not ask for a cap takes the kind's DefaultMaxTokens
	OutputCap func(call *Call, requested int) int
	// RequestHeaders returns the headers for one request, which go over the route headers
	RequestHeaders func(call *Call) map[string]string
	// Prepare readies the server that answers the request before it goes out, such as starting a local server and loading the model,
	// and reports progress to the user through emit. It returns the route for sending the request, which may have another address or
	// key. The settings are the session settings. A failure belongs to the request and is worded for the user. The transport host calls
	// Prepare for every API client, and a nil Prepare readies nothing
	Prepare func(ctx context.Context, cfg *config.Config, route Route, request *Request, emit StreamFunc) (Route, error)
	// ReasoningPayload returns the reasoning field for a Responses request to the kind. A nil field leaves the reasoning out
	ReasoningPayload func(call *Call) map[string]any
	// Finish makes the last changes for the kind to the body of a Responses request, such as the speed tier its account offers
	Finish func(call *Call, body map[string]any)
	// Replay returns the fields that a reply carried beside its text and that the kind wants back when the reply is replayed, chosen
	// from the kept fields by name
	Replay func(call *Call, kept map[string]string) map[string]string
	// RejectionHint returns lines to add to a refusal error from the address with the status and message, such as what the address
	// cannot serve
	RejectionHint func(status int, baseURL, message string) []string
	// Classify is the kind's own reading of a refusal, which the wire asks before the request's own Classify. It may set the failure's
	// reason, kind and decisions, such as a relay's throttle of one upstream model that must not bench the key for the others
	Classify func(failure *APIError)
	// Codes maps the bare error codes of the kind's own API to the reason each means, read when a body names one and no status decides
	Codes map[string]Reason
	// Backoff plans retry n, counted from 1, for a request that the kind refused with the failure, given the known route model facts and
	// the caller's own wait. It returns the wait, the total retries allowed, the reason for waiting and the schedule name, such as a
	// longer schedule for an overload that the kind reports. Every caller reads it through Spec.Retry, and ok false keeps the caller's
	// own schedule
	Backoff func(route Route, facts Facts, failure *APIError, attempt int, wait time.Duration) (retry Retry, ok bool)
	// RefreshNotice returns the status line after the route's credential was renewed for the reason, unauthorized or stale. An empty
	// line means the generic notice
	RefreshNotice func(reason string) string
	// Carriers lists the reply reasoning fields that the kind reads back: reasoning_content, reasoning and reasoning_details. Nil takes
	// the fields from the kind that claims the address, and otherwise the default fields. An empty list turns replay off
	Carriers []string
	// EchoesReasoning reports whether the kind refuses a tool call turn when the replayed assistant message lacks its reasoning_content
	EchoesReasoning bool
	// ReservedTools lists the tool names that the kind keeps for its own tools. Agent tools with these names are sent under other names
	ReservedTools []string
	// ShortToolIDs reports whether the kind takes only nine-character tool call ids, like some APIs
	ShortToolIDs bool
	// Blind reports that no model with this kind sees images.
	Blind bool
	// ModelLimits reports whether the account limits apply to each model separately, so a model that reached its limit is set apart on
	// the account until the limit resets while the account keeps serving its other models. Google's Code Assist quotas work this way
	ModelLimits bool
	// ServedHeaders lists the response headers that name the model or deployment that served a request, read before the shared list
	ServedHeaders []string
	// CipherChars is how many characters of the kind's encrypted reasoning make one reasoning token, for a replayed item with no count.
	// Zero takes the default ratio
	CipherChars float64
	// ImageTypes lists the image types the kind's API takes, such as image/png. Empty takes the types every API takes
	ImageTypes []string
	// CapField is the body field the kind's chat completions API reads the output cap from, such as max_completion_tokens. Empty sends
	// max_tokens
	CapField string
	// ProgressStream reports whether the kind's server streams its progress through a long prompt when the request asks for it
	ProgressStream bool
	// TemplateCount reports whether the kind's server renders a request with the model's chat template at /apply-template and tokenizes
	// that prompt at /tokenize, which a count of the request's tokens reads
	TemplateCount bool
	// CacheCeiling is the longest prompt cache lifetime the kind's API keeps, such as 5m. Empty sets no ceiling
	CacheCeiling string
	// AutoTier is the longest lifetime an automatic prompt cache lifetime takes on the kind, such as 5m. A lifetime the user sets is kept
	AutoTier string
	// CatalogMarkers reports whether the kind's models listing prices cache writes, which tells whether a model takes cache markers
	CatalogMarkers bool
	// ToolCache reports whether the kind's own API takes cache markers on the tool list and on completed exchanges
	ToolCache bool
	// CacheSlot is the header that pins a conversation's prompt cache to one server slot. Empty for a kind with no slots
	CacheSlot string
	// ResponseCacheOff has the headers that keep a request out of the kind's response cache, sent with a replay that keeps a prompt
	// cache warm
	ResponseCacheOff map[string]string
	// CacheRetention is the prompt cache retention the kind's Responses API is asked for, such as 24h. Empty asks for none
	CacheRetention string
	// Evicts returns how long after its last request the kind's managed server unloads the route's model and its prompt cache. Zero, or
	// a nil Evicts, means no unload on a timer
	Evicts func(cfg *config.Config, route Route) time.Duration
	// Assist describes how the kind speaks Google's Code Assist API. It is nil when the kind does not speak that API
	Assist *Assist
}

// Assist describes how a kind speaks Google's Code Assist API, the API behind the sign-ins for Google's coding programs. Each turn sends
// the generateContent request inside an envelope with the account's Google Cloud project, to the API methods at the route's address
type Assist struct {
	// Shape adapts one request to the kind after the wire built it. The envelope has the project, the requested model and the request,
	// and Shape may change any of them, such as the model sent for the requested effort, the prompt and session ids, or a tool schema
	// that the model refuses. The wire calls Shape once for each request and never for its continuations
	Shape func(call *Call, envelope, request map[string]any)
	// Count adapts a token count request to the kind. The request has the model and the request parts that the count reads. A nil Count
	// sends the request unchanged
	Count func(call *Call, request map[string]any)
	// Thinking reports whether the model takes back its reply thinking as thought parts, each with its original signature, and refuses
	// the skip signature that other models accept. A nil Thinking means the model does neither
	Thinking func(call *Call) bool
	// Tools returns how the model takes tool schemas. A nil Tools means the model takes the default schema subset
	Tools func(call *Call) Schemas
	// Plain reports whether the requests go out the way the program's own client sends them: over HTTP/1.1 only, without an ALPN offer
	// and without an Accept header, like the Antigravity hub
	Plain bool
}

// Clouds that serve a kind's Anthropic Messages requests in their own form, as MessagesPlatform names them
const (
	PlatformBedrock = "bedrock"
	PlatformVertex  = "vertex"
)

// Google services whose Gemini APIs a kind speaks, as GeminiService names them
const (
	GeminiStudio = "studio"
	GeminiVertex = "vertex"
)

// Schemas describes how a Code Assist API model takes tool schemas
type Schemas struct {
	// Strict reports whether only the schema core is sent, with its constraints written into its description, which the Antigravity
	// backend requires
	Strict bool
	// Flatten reports whether a union is flattened to its strongest branch, for a model that refuses unions
	Flatten bool
	// Placeholders reports whether an object without required properties gets a required property. The model's calls then fill that
	// property, and icebath takes it out of the calls again
	Placeholders bool
}

// Price is a model price in USD for a million tokens, as decimal text. An empty field is unknown
type Price struct {
	Input      string
	Output     string
	CacheRead  string
	CacheWrite string
	// CacheWriteLong is the price of cache writes kept an hour or longer, empty when the source states none
	CacheWriteLong string
	// Request is the price paid once for each request
	Request string
	// Threshold is the prompt token count above which every request token takes the Above prices. The Above prices never apply when
	// it is zero
	Threshold int
	Above     *Price
	// URL is where the prices are published, and Version is the edition of the prices
	URL     string
	Version string
	// Until is the last moment when these prices apply, and Then has the prices after that moment, for a vendor that published a change
	// ahead. Both are zero when no change is published
	Until time.Time
	Then  *Price
}

// At returns the prices in force at the moment: Then once Until passed, and so on down a vendor's published changes
func (p Price) At(moment time.Time) Price {
	for p.Then != nil && !p.Until.IsZero() && moment.After(p.Until) {
		p = *p.Then
	}
	return p
}

// Billing is where a user adds credit for a vendor: its name, its billing page, and its API hosts when they differ from the kind hosts
type Billing struct {
	Label string
	URL   string
	Hosts []string
	// Plan is the subscription usage page for accounts signed in with a subscription
	Plan string
}

func ModelsURL(base string) string {
	if base == "" {
		return ""
	}
	return strings.TrimRight(base, "/") + "/models"
}

// Locate returns the file a launch of a provider's program runs, the way every launch finds it: a name with a path separator is the file it
// names, a leading ~ and each $NAME read from the environment, a variable it lacks left unread, a relative one taken from this process's
// working folder; any other name is looked up on this process's search path, then in the user's own folder of programs, .local/bin below
// the home folder the environment names. false when no program is found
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

// ModeAt returns the API that an address serves in place of chat completions, as the kinds given say in their order, and empty when none
// of them says one
func ModeAt(address string, kinds ...Spec) APIMode {
	for _, kind := range kinds {
		if kind.AddressMode == nil {
			continue
		}
		if mode := kind.AddressMode(address); mode != "" {
			return mode
		}
	}
	return ""
}

// Owns reports whether the address is the kind's own, where a credential from outside the provider's accounts, such as the kind's key
// variable or another program's sign-in, may go: the host of the kind's own address or a host below it, a host in a domain the kind names
// in Hostnames or MetadataHostnames, an address Claims says is the kind's, or any address for a kind whose address is the user's to give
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

// effortTitles maps each effort to the title that the user reads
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
	// Provider is the profile provider, by its name in the profile
	Provider string
	// Spec is the provider kind, by its spec name
	Spec    string
	Model   string
	BaseURL string
	// Address is the BaseURL text the way the source settings write it, with every ${NAME} kept. The route's address is shown, logged
	// and kept in this form
	Address Written
	APIKey  string
	Headers map[string]string
	Mode    APIMode
	Auth    AuthKind
	// KeyHeader is the header that the route's API key goes in: the provider's Key header setting, which starts at the kind's own
	KeyHeader KeyHeader
	Local     bool
	// Account is the provider account with the credential that the route carries. It is empty when the credential comes from the
	// environment or another program
	Account string
	// Sign signs a request when the provider takes a signature instead of a key, such as AWS SigV4. It is nil on every other route
	Sign func(request *http.Request, body []byte) error
	// Region is where the route's requests are signed and served, such as an AWS region. It is empty when the provider has no regions
	Region string
	// Endpoint returns the address for another service that the route's provider runs in a region, by service name, resolved with the
	// user's choices like the route's own address, such as the Bedrock control plane under FIPS. It returns an error in words when no
	// address may be used. Endpoint is nil when the provider has a single address
	Endpoint func(service, region string) (string, error)
	// Project is the Google Cloud project for the route's requests, such as the project that Google's Code Assist API gave a coding
	// program sign-in. It is empty when the provider has no project, and when the account has no project yet. The kind's Prepare then
	// finds the project
	Project string
	// Keeper keeps the route's credential while requests go out with it. It is nil when nothing keeps the credential
	Keeper *Keeper
	// Resolved is the kind with the route's profile provider settings applied. Every reader that needs the route kind reads it. It is
	// nil when no profile provider owns the route
	Resolved *Spec
	// Command and Args are the program that a route starts and its arguments, for a route that sets them itself, such as a route given
	// to a subagent. A route without them runs the program its provider sets
	Command string
	Args    []string
	// Token gives the key for each request, for a credential minted as requests go out, such as the token a key command prints. It is
	// nil for a key kept as is
	Token func(ctx context.Context) (string, error)
	// Identity is who the route's credential signs in as, or the command its key comes from. It is never a secret, and empty for a key
	// kept as is
	Identity string
}

// Shown returns the route address for the user, written the way the source settings write it, with every ${NAME} kept
func (r Route) Shown() string {
	return r.Address.Put(r.BaseURL)
}

// Key returns the key that the route's requests go with: the one Token gives now for a minted credential, otherwise APIKey. A probe sends
// it, and drops a failed mint the way it drops a missing key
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

// KeyForm returns the form the route's credential goes in over the route's API: a bearer token for a sign-in's token, which is never an
// API key, then the header the route's kind names for that API, otherwise the route's KeyHeader
func (r Route) KeyForm() KeyHeader {
	if r.Resolved != nil && r.Auth != AuthOAuth && r.Auth != AuthGCPOAuth {
		if form, ok := r.Resolved.KeyHeaders[r.Mode]; ok {
			return form
		}
	}
	return r.ModelsKeyForm()
}

// ModelsKeyForm returns the form the route's credential goes in outside the route's API, such as a request for the provider's models or
// a probe of its server: a bearer token for a sign-in's token, otherwise the route's KeyHeader
func (r Route) ModelsKeyForm() KeyHeader {
	if r.Auth == AuthOAuth || r.Auth == AuthGCPOAuth {
		return KeyBearer
	}
	return r.KeyHeader
}

// Written is a setting text the way the user wrote it, with every ${NAME} kept, and the text that icebath reads for use
type Written struct {
	As   string
	Read string
	Set  bool
}

// Put returns the text for the user. When the text equals the read setting, or starts with it the way an address built from the
// setting does, Put writes the setting back in its written form, so no variable value is shown, logged or kept for a reference. Any
// other text stays unchanged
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

// Keeper keeps the route credential, and the route asks it for help to send a refused request again
type Keeper struct {
	// Lifted clears the limit on the route's account once the provider says the limit lifted, such as after a banked reset was spent
	Lifted func()
	// Recover returns the route for sending the refused request again, with a renewed credential or another account's credential. It
	// returns false when no route would do better, which leaves the failure to the caller's own retries and fallbacks
	Recover func(ctx context.Context, failure *APIError) (Route, bool)
	// Replace renews the route's own credential and returns its new key, for a refused read that must stay on the same account, such as
	// a read of the account's usage. It never moves to another account and never sets the account aside. It returns false when the
	// credential cannot be renewed
	Replace func(ctx context.Context) (string, bool)
}

// ReasoningRequest is the requested reasoning: an effort, or none, false or disabled to turn reasoning off. An empty effort keeps the
// model default.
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
	// CacheScope is the provider cache scope that the request shares. When empty, the scope is the session itself. Otherwise it is the
	// first session in the summary chain that the session continues, so a summary that continues the conversation in a new session keeps
	// the system prompt and tools cache. A helper call made for a session carries the session scope
	CacheScope string
	// Temperature is the sampling temperature. When nil, the request uses the model default
	Temperature *float64
	// Format is the shape that the reply must take. When nil, the reply is free text
	Format *Format
	// Extra has fields put unchanged at the top of the request body, over the request's own fields, such as provider options that a
	// setting lists
	Extra map[string]any
	// StaticSystemPrefix is the start of the system prompt that stays the same from session to session, which a provider caching
	// prompts in blocks caches on its own. It is empty when no part of the prompt is known to stay the same
	StaticSystemPrefix string
	// WebSearch identifies the search service behind the request's web_search tool, such as openai-native or xai, which the provider's
	// own server-side search replaces. It is empty when the request has no web_search tool
	WebSearch string
	// Config has the settings for the request's session. When nil, the request uses the settings from the active profile
	Config *config.Config
	// Deadline is when the run containing the request must end, which caps the wait on a silent stream. The run has no limit when it
	// is zero
	Deadline time.Time
	// UserTurn reports whether this is the first request in a turn that the user started, instead of a request that the agent makes
	// after tool calls
	UserTurn bool
	// Source is where the session comes from, such as cli, tui, cron, subagent or oneshot, which paces how long a prompt cache is worth
	// keeping. It is empty when the source is unknown
	Source string
	// Classify receives each request failure that the wire classified, before the wire acts on the failure, so a plugin can change the
	// classification. It may be nil
	Classify func(failure *APIError)
	// Session describes the request's session for a provider that runs its own turn, such as an agent program that runs commands and
	// changes files itself. It is nil when the request belongs to no session turn
	Session *Session
	// Fresh asks for an answer from no response cache, as a retry of an empty reply does
	Fresh bool
	// Sending receives each attempt of the request as it goes out, with its final body. It may be nil
	Sending func(Sent)
	// SessionSystem is the part of the system prompt before the session's own overlay, where a prompt cache splits the prompt. It is
	// empty when the prompt has no such part
	SessionSystem string
	// CacheTier is the prompt cache lifetime that the cache lifecycle picked for an automatic lifetime, such as 5m or 1h. Empty keeps
	// the transport's own rule
	CacheTier string
	// DataUse lists the data use limits that the request's content asks of the provider, such as no_training and zero_retention
	DataUse []string
}

// Format is a JSON schema that a reply must follow
type Format struct {
	Name   string
	Schema map[string]any
	Strict bool
}

type Response struct {
	Message      *sessionsv1.Message
	FinishReason string
	// Usage has the tokens that the request took. It is nil when the provider did not report usage
	Usage *Usage
	// Header has the provider's response headers, such as the rate limits that the provider states
	Header http.Header
	// Cut describes how the reply was cut before the model ended it. It is nil when the model ended the reply or stopped at its own
	// length limit
	Cut *Cut
	// Model is the model that served the request according to the provider. A router may pick a model other than the requested model.
	// It is empty when the answer does not identify a model
	Model string
	// Refused is the faster requested tier that the provider refused for the model on this account, such as Anthropic's fast mode with
	// no capacity. The request was then served at the usual tier. It is empty when no tier was refused
	Refused string
	// ID is the provider's id of the response, empty when the answer names none
	ID string
	// Upstream is who served the request behind a router, as the answer names it, empty when it names none
	Upstream string
	// Sent is the attempt that the response answers. It is nil for a wire that does not record what it sends
	Sent *Sent
	// Sealed reports reasoning that came as signed thinking or a native assistant carrier: a summary another model wrote, never the
	// answer
	Sealed bool
	// Declined is the provider's own words for a refusal that came with a success status, empty when none came
	Declined string
	// Exhausted reports a reply that the provider ended incomplete because it ran out of output tokens
	Exhausted bool
	// Dropped lists the digests of replayed reasoning items that the provider refused, which the session drops from its stored rows
	Dropped []string
	// Compacted reports that the provider compacted the conversation it keeps on its own while it answered: a compaction the agent only
	// saw, which it records as the provider's
	Compacted bool
}

// Cut describes a reply cut short with the finish reason "length": the stream broke or closed after part of the reply came, or the
// reply ran into a loop
type Cut struct {
	// Stream reports whether the stream broke or closed early, instead of the model reaching its output limit
	Stream bool
	// CleanEOF reports whether the server closed the stream without an error and without saying the reply ended
	CleanEOF bool
	// Dropped lists the tools with calls that were still being written when the stream ended
	Dropped []string
	// Runaway reports whether the reply turned into a runaway loop of repeated text and its stream was stopped
	Runaway bool
	// Overflow reports whether the stream broke on a context overflow, so continuing from the received part cannot fit either
	Overflow bool
}

// Usage counts the tokens that a request took: the input not read from a cache, the input read from and written to the provider's
// cache, the output, and the part of the output spent reasoning
type Usage struct {
	Input      int64
	CacheRead  int64
	CacheWrite int64
	Output     int64
	Reasoning  int64
	// Tier is the tier or speed that served the request when it was not the standard tier, such as fast or ultrafast, which bills at its
	// own prices
	Tier string
	// Writes splits the cache writes of this one response by the lifetime they were written for, when the reply names the split
	Writes Writes
}

// WriteTiers names the prompt cache lifetimes that a reply may split its cache writes over, in the order Writes counts them
var WriteTiers = [4]string{"5m", "30m", "1h", "12h"}

// Writes counts the cache write tokens of one response at each lifetime of WriteTiers
type Writes [4]int64

// Of returns the tokens written for the lifetime, zero for a lifetime that WriteTiers does not name
func (w Writes) Of(tier string) int64 {
	if i := slices.Index(WriteTiers[:], tier); i >= 0 {
		return w[i]
	}
	return 0
}

// WithWriteTier returns the usage with its cache writes counted at the lifetime they were asked for, so that they are priced at that
// lifetime: only when the lifetime is an hour or longer, the reply named no split and the response wrote to the cache
func (u Usage) WithWriteTier(tier string) Usage {
	i := slices.Index(WriteTiers[:], tier)
	if u.Writes != (Writes{}) || u.CacheWrite <= 0 || i < slices.Index(WriteTiers[:], "1h") {
		return u
	}
	u.Writes[i] = u.CacheWrite
	return u
}

// Prompt returns every prompt token, cached or not
func (u Usage) Prompt() int64 {
	return u.Input + u.CacheRead + u.CacheWrite
}

// Add returns the combined usage for two requests, with the tier from the first request that has a tier and no write split, which
// belongs to one response
func (u Usage) Add(other Usage) Usage {
	return Usage{Input: u.Input + other.Input, CacheRead: u.CacheRead + other.CacheRead, CacheWrite: u.CacheWrite + other.CacheWrite,
		Output: u.Output + other.Output, Reasoning: u.Reasoning + other.Reasoning, Tier: cmp.Or(u.Tier, other.Tier)}
}

// Sent is one attempt of a request as it went out
type Sent struct {
	Route Route
	Mode  APIMode
	URL   string
	// Header has the headers the attempt carried, and Body its final body, after every exchanger and middleware changed it
	Header http.Header
	Body   []byte
	At     time.Time
	// Attempt is what the body asks of the provider's prompt cache and reasoning
	Attempt Attempt
	// Trace has what each request middleware did to the attempt
	Trace []map[string]any
	// DataUse has the data use limits the attempt's content asked of the provider, which a replay of the attempt keeps
	DataUse []string
}

// Attempt is what a sent body asks of the provider's prompt cache and reasoning: the shortest lifetime of its cache markers, the cache
// lifetime and retention it asks for, whether it carries any cache marker, reasoning as a token budget and a reasoning effort
type Attempt struct {
	Marker, Tier, Retention string
	Marked, Budget, Effort  bool
}

// Replayer is a client that sends a recorded attempt again with its output held to a cap, the way a keep-alive of a prompt cache does
type Replayer interface {
	// Bounds reports whether the attempt can go again with its output held to the cap
	Bounds(sent *Sent, cap int) bool
	// Replay sends the attempt again, not streamed, with its output held to the cap
	Replay(ctx context.Context, sent *Sent, cap int) (*Response, error)
}

type EventKind string

const (
	EventTextDelta      EventKind = "text_delta"
	EventReasoningDelta EventKind = "reasoning_delta"
	// EventStatus is a line shown to the user about the request, such as a stalled stream being dropped and asked again
	EventStatus EventKind = "status"
	// EventWait is a line shown in place while the request waits on the provider. The next wait line replaces it and an empty line
	// clears it
	EventWait EventKind = "wait"
	// EventActivity reports the request's current work for the session liveness. It is never shown in the transcript
	EventActivity EventKind = "activity"
	// EventToolStart means the model began a tool call with the given name while its arguments still stream
	EventToolStart EventKind = "tool_start"
	// EventStep is a step that the provider took itself, such as a command that an agent program ran or its output. It is stored in
	// the session from Message on arrival and never run again
	EventStep EventKind = "step"
	// EventProgress reports the current state of a provider step, such as the last line that a command printed. Text has the state,
	// Call has the call id and Tool has the tool name
	EventProgress EventKind = "progress"
	// EventOpened is the provider's answer arriving, before any of the reply, whatever its status: Header has its headers, Limits the
	// rate limits that a provider which states them some other way reported, such as an agent program's account windows
	EventOpened EventKind = "opened"
)

type StreamEvent struct {
	Kind EventKind
	Text string
	// Message is the step message
	Message *sessionsv1.Message
	// Call is the tool call id for a progress line, and Tool is the tool name
	Call, Tool string
	// Header has the headers of an opened answer
	Header http.Header
	// Limits has the rate limits that an opened answer reported other than in its headers. It is nil when the answer reported none
	Limits *RateLimits
	// Ran marks a step that calls one of the provider's own tools, which the agent did not dispatch: it counts where the session's calls
	// are counted. Paths are the files such a step changed, as the provider names them, set on the step of its result
	Ran   bool
	Paths []string
}

// Delivers reports whether the event delivers part of the reply, text, reasoning or a step, which a request sent again would deliver
// twice
func (e StreamEvent) Delivers() bool {
	return e.Kind == EventTextDelta || e.Kind == EventReasoningDelta || e.Kind == EventStep
}

type StreamFunc func(StreamEvent) error

type Client interface {
	Route() Route
	Stream(ctx context.Context, request *Request, fn StreamFunc) (*Response, error)
}

// Counter is a client with a provider that counts request tokens itself, for the request in its sent form, such as Anthropic's
// count_tokens or OpenAI's input_tokens. Count returns ErrNoCount when the route's provider has no such counting
type Counter interface {
	Count(ctx context.Context, request *Request) (int, error)
}

// ErrNoCount means the route's provider cannot count tokens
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
	// Body is the error object in the provider's reply, and Type and Code are the type and code that the reply states. They are nil and
	// empty when the reply has no error object
	Body map[string]any
	Type string
	Code string
	// Reason is why the request failed, as the classifier read it and a plugin or hook read it over the classifier. It is empty for a
	// failure that no classifier read. Hints is the classifier's verdict for the reason. Retry, Compress, Rotate and Fallback are a
	// plugin's or a hook's decisions over the verdict: whether the request is tried again, the context compressed, the account rotated
	// past and the session moved to its fallback, each nil to keep the verdict. Context has the failure details that a hook adds
	Reason                            Reason
	Hints                             Hints
	Retry, Compress, Rotate, Fallback *bool
	Context                           map[string]any
	// Own reports whether the message is icebath's own failure explanation and next step, such as giving up on a silent request,
	// instead of the provider's words
	Own bool
	// WindowOpen reports that the provider said the account's own windows stand open, so the refusal is a passing throttle and never a
	// spent account
	WindowOpen bool
	// Unverified reports a billing refusal read from a body that the provider also sends for a content filter
	Unverified bool
	// Spent reports a message that names a spent quota or account limit rather than a passing rate limit
	Spent bool
	// Upstream is the provider that an aggregator names as the one that refused, empty when it names none
	Upstream string
	// Transport is timeout or connection for a failure of the network on the way to the provider, empty for any other
	Transport string
	// Structured reports a failure with no HTTP status that still came with an error body of its own
	Structured bool
	// QuotaWindow reports a refusal whose words name a spent quota window, such as a daily or weekly limit
	QuotaWindow bool
	// RouteRejects reports a refusal whose words say the route does not serve the model
	RouteRejects bool
	// Disconnected reports a failure with no HTTP status where the provider's server dropped the connection, and Unexplained a 400 that
	// no rule of the classifier read: the two refusals a gateway may give a request too large for it
	Disconnected, Unexplained bool
	// Window is the plan window that a rejected answer's unified rate limit headers name as refusing, such as five_hour
	Window string
}

// Hints is the classifier's verdict on what cures a failure: the same request again, a compressed context, another credential of the
// provider, another model
type Hints struct{ Retry, Compress, Rotate, Fallback bool }

// The verdict of a failure that no classifier gave a reason, read from its kind
var kindHints = map[ErrorKind]Hints{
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

func (e *APIError) Error() string {
	if message := strs.Sentence(e.Message); e.Own && message != "" {
		return message
	}
	who, model := cmp.Or(e.Provider, "The provider"), cmp.Or(e.Model, "the model")
	status := ""
	if e.StatusCode > 0 {
		status = fmt.Sprintf(", with HTTP status %d", e.StatusCode)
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
	return lead + "\n" + who + " said: " + first
}

// The first line of the error for a reason whose kind's line would say something untrue of it, empty for any other reason
func (e *APIError) reasonLead(who, model, status string) string {
	switch e.Reason {
	case ReasonOverloaded:
		return who + " is overloaded" + status + ". Send your message again shortly."
	case ReasonUpstreamRateLimit:
		return cmp.Or(e.Upstream, "The provider behind "+who) + " is limiting requests for " + model + status +
			". Wait a moment, or type /model to pick another model."
	case ReasonUpstreamBlocked:
		return "A firewall or proxy in front of " + who + " blocked the request" + status +
			". Try again later, or type /model to pick another provider."
	case ReasonRegionBlocked:
		return who + " does not serve " + model + " in your country or region" + status + ". Type /model to pick another provider."
	case ReasonCertificate:
		return "icebath could not verify the security certificate of " + who + status +
			". Check the provider's address and this computer's certificates."
	case ReasonEntitlement:
		return who + " does not let this account use " + model + status + ". Type /model to pick another."
	case ReasonPolicyBlocked:
		return who + " blocked the request under its policy for the account" + status +
			". Check the account's settings with the provider, or type /model to pick another model."
	case ReasonDataPolicy:
		return who + " has no way to serve " + model + " within the data use limits of this session's content" + status +
			". Type /model to pick another model or provider."
	}
	return ""
}

// The first line of the error for its kind
func (e *APIError) kindLead(who, model, status string) string {
	switch e.Kind {
	case ErrAuth:
		return who + " did not accept the account" + status + ". Type /providers to sign in again or change its API key."
	case ErrRateLimit:
		return who + " is limiting requests for " + model + status + ". Wait a moment, then send your message again."
	case ErrQuota:
		return who + " says the account is out of credit or usage for " + model + status + "."
	case ErrContextOverflow:
		return "The session is too long for " + model + " on " + who + status + ". Type /compress to summarize it, or /new to start a new one."
	case ErrModelNotFound:
		return who + " does not have the model " + model + status + ". Type /model to pick another."
	case ErrServer:
		return who + " had an internal error" + status + ". Send your message again shortly."
	case ErrNetwork:
		return "icebath could not get an answer from " + who + status + ". Check your connection, then send your message again."
	case ErrContentFilter:
		return who + "'s safety filter refused the request" + status + ". Rephrase your message, or type /model to pick another model."
	case ErrEmptyResponse:
		return who + " sent back an empty reply" + status + ". Send your message again."
	}
	return who + " refused the request for " + model + status + "."
}

func (e *APIError) Unwrap() error {
	return e.Err
}

// The verdict that the failure's own decisions are laid over: the classifier's for a failure with a reason, otherwise the one its kind
// implies
func (e *APIError) verdict() Hints {
	if e.Reason != "" {
		return e.Hints
	}
	return kindHints[e.Kind]
}

// Retryable reports whether the same request may go again: a plugin's or a hook's decision, otherwise the verdict, where a failure that a
// compressed context cures is never sent again unchanged
func (e *APIError) Retryable() bool {
	if e.Retry != nil {
		return *e.Retry
	}
	hints := e.verdict()
	return hints.Retry && !hints.Compress
}

// Compressible reports whether a compressed context cures the failure: a plugin's or a hook's decision, otherwise the verdict
func (e *APIError) Compressible() bool {
	if e.Compress != nil {
		return *e.Compress
	}
	return e.verdict().Compress
}

// Rotates reports whether another credential of the provider may serve the request: a plugin's or a hook's decision, otherwise the
// verdict
func (e *APIError) Rotates() bool {
	if e.Rotate != nil {
		return *e.Rotate
	}
	return e.verdict().Rotate
}

// FallsBack reports whether the session moves to its fallback model for the failure: a plugin's or a hook's decision, otherwise the
// verdict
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

// Live is a registrant with kinds that come and go while it runs, such as the kinds that profile extensions register. Its Specs has no
// kinds, and the kinds it offers are read again on every lookup after every fixed kind, because no index keeps them. A live kind is left
// out when a fixed kind has its name or one of its aliases. Reading the live kinds does not read settings or start anything
type Live interface {
	Registrant
	Live() []Spec
}

// Primary is the registrant that owns the settings that choose the provider and model for new sessions, which is the agent. Primary
// returns the two setting keys, which a feature writes when it sets the model for new sessions, such as a feature that makes a
// downloaded local model the active model
type Primary interface {
	Primary() (provider, model string)
}

type Registry struct {
	registrants registry.List[Registrant]
	// followers are notified of provider and account renames and removals.
	followers []Follower
	// mu guards index, which caches the fixed spec kinds and is rebuilt when the registrant count changes.
	mu    sync.Mutex
	index *kinds
}

// kinds maps each kind name and alias to the first plugin that gives a kind with that name or alias, found in one pass over the registry
// plugins. plugins counts the registered plugins when the index was built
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

// kinds builds or returns the cached lookup table for fixed provider specs and aliases.
func (r *Registry) kinds() *kinds {
	count := r.registrants.Len()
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

// named returns the spec with exactly the name, read from its plugin's current specs. It returns a live spec when no fixed kind has the
// name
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

// Specs returns every kind: the fixed kinds in plugin registration order, then the kinds that live registrants offer now
func (r *Registry) Specs() []Spec {
	var specs []Spec
	for _, registrant := range r.leaves() {
		specs = append(specs, registrant.Specs()...)
	}
	return append(specs, r.Live()...)
}

// Live returns the kinds that live registrants offer now, including registrants in nested registries. When two kinds share a name, the
// first kind wins, and a kind that shares a name or alias with a fixed kind is left out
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

// Primary returns the setting keys that choose the provider and model for new sessions, declared by the registrant that owns them in
// this registry or a nested registry. ok is false when no registrant declares them
func (r *Registry) Primary() (provider, model string, ok bool) {
	for _, registrant := range r.leaves() {
		if owner, owns := registrant.(Primary); owns {
			provider, model = owner.Primary()
			return provider, model, true
		}
	}
	return "", "", false
}

// Chooser is a registrant that keeps a profile's choice of provider in a setting, such as the provider that a feature sends its own
// requests to. Choice returns the setting key, and a sign-out clears that setting when its value is the provider being signed out
type Chooser interface {
	Choice() string
}

// Choices returns the keys of the settings where registrants keep a profile's choice of provider, each once, in the order the registrants
// registered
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

// Shortcutted is the registrant that owns the model shortcuts table, where each short name stands for a provider model. ShortcutsKey
// returns the table key
type Shortcutted interface {
	ShortcutsKey() string
}

// ShortcutsKey returns the model shortcuts table key that its owning registrant declares. It is empty when no registrant owns the table
func (r *Registry) ShortcutsKey() string {
	for _, registrant := range r.leaves() {
		if owner, owns := registrant.(Shortcutted); owns {
			return owner.ShortcutsKey()
		}
	}
	return ""
}

// LaunchEnv returns the variables that set the program and the arguments for a kind that runs a program. No generic writer may set
// them, because they decide what runs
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

// CredentialEnv returns the variables that hold credentials, endpoints and request headers for the kinds, such as
// ANTHROPIC_CUSTOM_HEADERS, which can carry a gateway's key. icebath keeps them for its own requests and never passes them to a command.
// A kind's UserEnv is left out, as those variables are a program of the user's own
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

// RouteSpec returns the route kind with the profile provider settings applied, which is the single provider spec that every route reader
// reads. For a route without a profile provider, it returns the kind that the plugin gives
func (r *Registry) RouteSpec(route Route) (Spec, bool) {
	if route.Resolved != nil {
		return *route.Resolved, true
	}
	return r.Spec(route.Spec)
}

// Spec returns the kind with the name, or with the name as an alias, read from its plugin's current specs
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
