package extensionsdk

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// What a model provider and icebath tell each other of: a model it offers with its window, efforts and price. A tokenizer its models count
// with. The provider of a profile a request goes to. One request. The shape a reply must take. One part of a reply as it streams; the
// whole reply and the tokens it took. What readies a request. What one request is about
type (
	ProviderModel     = protocolv1.ProviderModel
	ProviderPrice     = protocolv1.ProviderPrice
	ProviderTokenizer = protocolv1.ProviderTokenizer
	ProviderRoute     = protocolv1.ProviderRoute
	ProviderRequest   = protocolv1.ProviderRequest
	ProviderFormat    = protocolv1.ProviderFormat
	ProviderEvent     = protocolv1.ProviderEvent
	ProviderResponse  = protocolv1.ProviderResponse
	ProviderUsage     = protocolv1.ProviderUsage
	ProviderPrepared  = protocolv1.ProviderPrepared
	ProviderCall      = protocolv1.ProviderCall
	// Support says whether a model accepts a part of a request, in ProviderModel's Tools, Temperature and StructuredOutput
	Support = protocolv1.Support
)

// Whether a model accepts a part of a request: SupportUnstated when the provider does not state it, which leaves icebath to send the plain
// request and learn from a refusal
const (
	SupportUnstated = protocolv1.Support_SUPPORT_UNSPECIFIED
	SupportYes      = protocolv1.Support_SUPPORT_YES
	SupportNo       = protocolv1.Support_SUPPORT_NO
)

// Wires a provider's requests go out over, as icebath names them. WireExtension for requests the extension carries itself with Stream
const (
	WireChatCompletions   = "chat_completions"
	WireAnthropicMessages = "anthropic_messages"
	WireCodexResponses    = "codex_responses"
	WireGeminiNative      = "gemini_native"
	WireBedrockConverse   = "bedrock_converse"
	WireExtension         = "extension"
)

// How the accounts of a provider sign in: with an API key, the default. With none, as a server of this computer takes none. Or with a
// sign-in an extension brings, as a SignInMethod naming the provider gives
const (
	AuthAPIKey = "api_key"
	AuthNone   = "none"
	AuthSignIn = "sign_in"
)

// Header the API keys of a provider go in: a bearer token, the default, or the key in x-api-key with the anthropic-version header that
// form needs, in api-key or in x-goog-api-key. The Key header setting a user gives a provider wins over the kind's
const (
	KeyBearer     = "bearer"
	KeyXAPIKey    = "x-api-key"
	KeyAPIKey     = "api-key"
	KeyGoogAPIKey = "x-goog-api-key"
)

// Kinds of the parts of a reply as it streams: its text, its reasoning, the start of a tool call with the tool's name, a line the user is
// shown, a line shown in place while the request waits, and activity that shows nothing but keeps the request alive
const (
	EventText      = "text"
	EventReasoning = "reasoning"
	EventToolStart = "tool_start"
	EventStatus    = "status"
	EventWait      = "wait"
	EventActivity  = "activity"
)

// Why a request failed as the provider said it, which icebath retries, falls back from or tells the user of as it does any provider's:
// its HTTP status, 0 for none. Its words. What kind of failure it is, one of auth, rate_limit, quota, context_overflow, invalid_request,
// model_not_found, server, network, content_filter or empty_response, the status's when empty. The wait it asked for, and the type and code
// of its error
type ProviderError struct {
	Status     int
	Message    string
	Kind       string
	RetryAfter time.Duration
	Type       string
	Code       string
}

func (e *ProviderError) Error() string {
	if e.Status > 0 {
		return fmt.Sprintf("HTTP %d: %s", e.Status, e.Message)
	}
	return e.Message
}

// Kind of model provider a user adds to a profile in /providers as one of icebath's own: icebath sends its requests over one of its wires
// at the address it names with the quirks it declares, or the extension carries each one itself with Stream. Being a model provider sees
// every request sent to it, with the session's messages, the tools offered and the key of its accounts, so the manifest grants the kind provider:
//
//	grants:
//	  kinds: [provider]
//	  net: [api.mymodels.example]
//
// A complete extension for a provider that icebath reaches over the chat completions wire. Its key comes from MYMODELS_API_KEY or an account,
// and a listModels function that the extension defines reads its models from the provider:
//
//	func init() {
//		extensionsdk.Register(func(host extensionsdk.Host) error {
//			_, err := host.Register(extensionsdk.ModelProvider{
//				Name: "mymodels", Title: "My Models", Wire: extensionsdk.WireChatCompletions,
//				BaseURL: "https://api.mymodels.example/v1", KeyEnv: []string{"MYMODELS_API_KEY"},
//				List: func(ctx context.Context, route *extensionsdk.ProviderRoute) ([]*extensionsdk.ProviderModel, error) {
//					return listModels(ctx, route.GetBaseUrl(), route.GetApiKey())
//				},
//			})
//			return err
//		})
//	}
//
//	func main() { extensionsdk.Main() }
//
// and one that carries each request itself, answering with the reply of a service of its own:
//
//	Stream: func(ctx context.Context, request *extensionsdk.ProviderRequest, emit func(*extensionsdk.ProviderEvent)) (*extensionsdk.ProviderResponse, error) {
//		reply, err := ask(ctx, request.GetRoute().GetApiKey(), request.GetMessages())
//		if err != nil {
//			return nil, &extensionsdk.ProviderError{Status: 503, Message: err.Error(), Kind: "server"}
//		}
//		emit(&extensionsdk.ProviderEvent{Kind: extensionsdk.EventText, Text: reply})
//		return &extensionsdk.ProviderResponse{Message: &extensionsdk.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: reply},
//			FinishReason: "stop"}, nil
//	},
type ModelProvider struct {
	// As a provider's kind names it, in lower case, and what a user calls it
	Name  string
	Title string
	About string
	// Where an account or a key is had, and other names a user may give the kind
	Site    string
	Aliases []string
	// Wire its requests go out over, one of the Wire values; WireExtension, or empty with Stream set, for requests it carries itself
	Wire string
	// Address a provider of the kind starts with, the variable that sets it for all of them, and the address of its models listing
	BaseURL    string
	BaseURLEnv string
	ModelsURL  string
	// Variables its API key is read from, the first set winning, and how its accounts sign in, one of the Auth values
	KeyEnv []string
	Auth   string
	// Header its API keys go in, one of the Key values, a bearer token when empty
	KeyHeader string
	// Headers every request carries
	Headers map[string]string
	// Models is the provider's listing when List is nil or its listing fails: every model it serves, with the facts the provider states
	// for each. A provider of the kind starts with the model marked Default until the user picks a model.
	Models []*ProviderModel
	// It runs on this computer, routes to the models of several makers, or its models see images unless one says otherwise
	Local      bool
	Aggregator bool
	Vision     bool
	// Requests are sent with no temperature, and with this many output tokens at most when they ask none
	OmitTemperature  bool
	DefaultMaxTokens int
	// Tool names it keeps for its own tools, and whether it takes only nine character ids of tool calls
	ReservedTools []string
	ShortToolIDs  bool
	// Tokenizers its models count with
	Tokenizers []*ProviderTokenizer
	// Carries one request itself: each part of the reply handed to emit as it comes, then the whole reply; a *ProviderError says why the
	// provider refused it. The context ends once icebath stops waiting for the reply
	Stream func(ctx context.Context, request *ProviderRequest, emit func(*ProviderEvent)) (*ProviderResponse, error)
	// List returns the models a route serves now, read from the provider, with the facts the provider states for each: its window and
	// output limit, price, reasoning efforts, abilities, place in the provider's order and the model it marks as its default. Models is
	// used when List is nil
	List func(ctx context.Context, route *ProviderRoute) ([]*ProviderModel, error)
	// Tokens of a request as the provider counts them. nil for none
	Count func(ctx context.Context, request *ProviderRequest) (int, error)
	// Readies what answers a request before it goes out, such as a token renewed, answering the address and key to send it with, none to
	// keep the route's, and lines the user is shown. nil for nothing to ready
	Prepare func(ctx context.Context, route *ProviderRoute, session string) (*ProviderPrepared, error)
	// Headers and fields of the body of one request, and its messages as the wire sends them rewritten for the provider. Each nil for none
	RequestHeaders func(ctx context.Context, call *ProviderCall) (map[string]string, error)
	RequestBody    func(ctx context.Context, call *ProviderCall) (map[string]any, error)
	Rewrite        func(ctx context.Context, call *ProviderCall, messages []map[string]any) ([]map[string]any, error)
}

// A request the extension carries: the parts of its reply that wait for icebath's next ask, whether it ended and how, and what stops it
type carried struct {
	mu       sync.Mutex
	events   []*ProviderEvent
	done     bool
	response *ProviderResponse
	failure  *protocolv1.ProviderFailure
	// Says that something came for the ask waiting on it
	came chan struct{}
	stop context.CancelFunc
}

// Hands a part of the reply to the ask waiting on it
func (c *carried) add(event *ProviderEvent) {
	c.mu.Lock()
	c.events = append(c.events, event)
	c.mu.Unlock()
	select {
	case c.came <- struct{}{}:
	default:
	}
}

// Ends the request with its reply or its failure
func (c *carried) end(response *ProviderResponse, err error) {
	c.mu.Lock()
	c.done, c.response = true, response
	if err != nil {
		c.failure = providerFailure(err)
	}
	c.mu.Unlock()
	select {
	case c.came <- struct{}{}:
	default:
	}
}

// Failure as the protocol carries it, a server's failure for an error that says nothing of the provider's own
func providerFailure(err error) *protocolv1.ProviderFailure {
	var refused *ProviderError
	if !errors.As(err, &refused) {
		return &protocolv1.ProviderFailure{Message: err.Error(), Kind: "server"}
	}
	failure := &protocolv1.ProviderFailure{Status: int32(refused.Status), Message: refused.Message, Kind: refused.Kind, Type: refused.Type,
		Code: refused.Code}
	if refused.RetryAfter > 0 {
		failure.RetryAfter = durationpb.New(refused.RetryAfter)
	}
	return failure
}

// What came since the last ask, waiting for something to come at most the wait
func (c *carried) next(ctx context.Context, wait time.Duration) *protocolv1.ProviderEvents {
	c.mu.Lock()
	pending := len(c.events) > 0 || c.done
	c.mu.Unlock()
	if !pending {
		timer := time.NewTimer(wait)
		select {
		case <-c.came:
		case <-timer.C:
		case <-ctx.Done():
		}
		timer.Stop()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out := &protocolv1.ProviderEvents{Events: c.events, Done: c.done, Response: c.response, Failure: c.failure}
	c.events = nil
	return out
}

// Longest one ask of what came of a request waits for something to come
const nextWait = time.Second

func (m ModelProvider) bind() (*binding, error) {
	name, err := named("model provider", "a name", strings.ToLower(m.Name))
	if err != nil {
		return nil, err
	}
	wireName := strings.TrimSpace(m.Wire)
	switch wireName {
	case WireChatCompletions, WireAnthropicMessages, WireCodexResponses, WireGeminiNative, WireBedrockConverse:
		if m.BaseURL == "" && m.BaseURLEnv == "" && m.Prepare == nil {
			return nil, fmt.Errorf("model provider %s sends its requests over %s but has no address", name, wireName)
		}
	case "", WireExtension:
		if m.Stream == nil {
			return nil, fmt.Errorf("model provider %s has neither a built-in wire nor a stream function for its requests", name)
		}
		wireName = WireExtension
	default:
		return nil, fmt.Errorf("model provider %s uses the wire %s, which icebath does not have", name, wireName)
	}
	auth := strings.TrimSpace(m.Auth)
	switch auth {
	case "", AuthAPIKey, AuthNone, AuthSignIn:
	default:
		return nil, fmt.Errorf("model provider %s signs in as %s, which is none of api_key, none or sign_in", name, auth)
	}
	keyHeader := strings.ToLower(strings.TrimSpace(m.KeyHeader))
	switch keyHeader {
	case "", KeyBearer, KeyXAPIKey, KeyAPIKey, KeyGoogAPIKey:
	default:
		return nil, fmt.Errorf("model provider %s sends its keys in %s, which is none of bearer, x-api-key, api-key or x-goog-api-key", name,
			m.KeyHeader)
	}
	spec := &protocolv1.ModelProvider{Name: name, Title: m.Title, About: m.About, Site: m.Site, Aliases: m.Aliases, Wire: wireName,
		BaseUrl: m.BaseURL, BaseUrlEnv: m.BaseURLEnv, ModelsUrl: m.ModelsURL, KeyEnv: variables(m.KeyEnv), Auth: auth, KeyHeader: keyHeader,
		Headers: m.Headers, Models: m.Models, Lists: m.List != nil, Local: m.Local,
		Aggregator: m.Aggregator, Vision: m.Vision, OmitTemperature: m.OmitTemperature, DefaultMaxTokens: count(m.DefaultMaxTokens),
		ReservedTools: m.ReservedTools, ShortToolIds: m.ShortToolIDs, Tokenizers: m.Tokenizers,
		Counts: m.Count != nil, Prepares: m.Prepare != nil, AsksHeaders: m.RequestHeaders != nil, AsksBody: m.RequestBody != nil,
		Rewrites: m.Rewrite != nil}
	var mu sync.Mutex
	made := 0
	streams := map[string]*carried{}
	// The request of the handle, the protocol's unknown failure for one this process does not carry
	stream := func(handle string) (*carried, error) {
		mu.Lock()
		defer mu.Unlock()
		if found, ok := streams[handle]; ok {
			return found, nil
		}
		return nil, wire.Unknown("no request is carried as %s", handle)
	}
	forget := func(handle string) {
		mu.Lock()
		defer mu.Unlock()
		if found, ok := streams[handle]; ok {
			found.stop()
			delete(streams, handle)
		}
	}
	// Every request carried stops as the provider is disposed or the extension unloads
	release := func() {
		mu.Lock()
		defer mu.Unlock()
		for handle, found := range streams {
			found.stop()
			delete(streams, handle)
		}
	}
	return &binding{noun: "model provider", key: name, spec: spec, release: release,
		serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
			switch asked := request.(type) {
			case *protocolv1.ProviderStream:
				if m.Stream == nil {
					break
				}
				running, stop := context.WithCancel(context.Background())
				c := &carried{came: make(chan struct{}, 1), stop: stop}
				mu.Lock()
				made++
				handle := "request" + strconv.Itoa(made)
				streams[handle] = c
				mu.Unlock()
				go func() {
					response, err := m.Stream(running, asked.GetRequest(), c.add)
					c.end(response, err)
				}()
				return &protocolv1.ProviderStreaming{Handle: handle}, nil
			case *protocolv1.ProviderNext:
				c, err := stream(asked.GetHandle())
				if err != nil {
					return nil, err
				}
				out := c.next(ctx, nextWait)
				if out.GetDone() {
					forget(asked.GetHandle())
				}
				return out, nil
			case *protocolv1.ProviderStop:
				forget(asked.GetHandle())
				return nil, nil
			case *protocolv1.ProviderModels:
				if m.List == nil {
					return &protocolv1.ProviderModelList{Models: m.Models}, nil
				}
				models, err := m.List(ctx, asked.GetRoute())
				return &protocolv1.ProviderModelList{Models: models}, err
			case *protocolv1.ProviderCount:
				if m.Count == nil {
					break
				}
				tokens, err := m.Count(ctx, asked.GetRequest())
				return &protocolv1.ProviderCounted{Tokens: count(tokens)}, err
			case *protocolv1.ProviderPrepare:
				if m.Prepare == nil {
					return &protocolv1.ProviderPrepared{}, nil
				}
				prepared, err := m.Prepare(ctx, asked.GetRoute(), asked.GetSession())
				if prepared == nil {
					prepared = &ProviderPrepared{}
				}
				return prepared, err
			case *protocolv1.ProviderHeaders:
				if m.RequestHeaders == nil {
					return &protocolv1.ProviderHeaderSet{}, nil
				}
				headers, err := m.RequestHeaders(ctx, asked.GetCall())
				return &protocolv1.ProviderHeaderSet{Headers: headers}, err
			case *protocolv1.ProviderBody:
				if m.RequestBody == nil {
					return &protocolv1.ProviderFields{}, nil
				}
				fields, err := m.RequestBody(ctx, asked.GetCall())
				if err != nil {
					return nil, err
				}
				held, err := structOf(fields)
				return &protocolv1.ProviderFields{Fields: held}, err
			case *protocolv1.ProviderMessages:
				if m.Rewrite == nil {
					return &protocolv1.ProviderMessageList{Messages: asked.GetMessages()}, nil
				}
				messages := make([]map[string]any, len(asked.GetMessages()))
				for i, message := range asked.GetMessages() {
					messages[i] = message.AsMap()
				}
				rewritten, err := m.Rewrite(ctx, asked.GetCall(), messages)
				if err != nil {
					return nil, err
				}
				out := &protocolv1.ProviderMessageList{}
				for _, message := range rewritten {
					held, err := structOf(message)
					if err != nil {
						return nil, err
					}
					if held == nil {
						held = &structpb.Struct{}
					}
					out.Messages = append(out.Messages, held)
				}
				return out, nil
			}
			return nil, unserved("model provider", name, request)
		}}, nil
}
