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

	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Model provider protocol message aliases.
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
	Support           = protocolv1.Support
)

// Support values indicate whether a model declares support for a feature.
const (
	SupportUnstated = protocolv1.Support_SUPPORT_UNSPECIFIED
	SupportYes      = protocolv1.Support_SUPPORT_YES
	SupportNo       = protocolv1.Support_SUPPORT_NO
)

// Wire protocol identifiers for ModelProvider.Wire.
const (
	WireChatCompletions   = "chat_completions"
	WireAnthropicMessages = "anthropic_messages"
	WireCodexResponses    = "codex_responses"
	WireGeminiNative      = "gemini_native"
	WireBedrockConverse   = "bedrock_converse"
	WireExtension         = "extension"
)

// Authentication modes for ModelProvider.Auth.
const (
	AuthAPIKey = "api_key"
	AuthNone   = "none"
	AuthSignIn = "sign_in"
)

// API key header formats for ModelProvider.KeyHeader.
const (
	KeyBearer     = "bearer"
	KeyXAPIKey    = "x-api-key"
	KeyAPIKey     = "api-key"
	KeyGoogAPIKey = "x-goog-api-key"
)

// Streaming event kinds emitted by ModelProvider.Stream.
const (
	EventText      = "text"
	EventReasoning = "reasoning"
	EventToolStart = "tool_start"
	EventStatus    = "status"
	EventWait      = "wait"
	EventActivity  = "activity"
)

// ProviderError reports a structured provider failure for retry, fallback, and error reporting.
// Valid Kind values: auth, rate_limit, quota, context_overflow, invalid_request,
// model_not_found, server, network, content_filter, or empty_response.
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

// ModelProvider registers a custom LLM provider selectable in /providers.
// Requires the provider kind grant:
//
//	grants:
//	  kinds: [provider]
//	  net: [api.mymodels.example]
//
// Example provider using a built-in wire:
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
// Or with a custom Stream handler:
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
	Name             string
	Title            string
	About            string
	Site             string
	Aliases          []string
	Wire             string
	BaseURL          string
	BaseURLEnv       string
	ModelsURL        string
	KeyEnv           []string
	Auth             string
	KeyHeader        string
	Headers          map[string]string
	Models           []*ProviderModel
	Local            bool
	Aggregator       bool
	Vision           bool
	OmitTemperature  bool
	DefaultMaxTokens int
	ReservedTools    []string
	ShortToolIDs     bool
	Tokenizers       []*ProviderTokenizer
	Stream           func(ctx context.Context, request *ProviderRequest, emit func(*ProviderEvent)) (*ProviderResponse, error)
	List             func(ctx context.Context, route *ProviderRoute) ([]*ProviderModel, error)
	Count            func(ctx context.Context, request *ProviderRequest) (int, error)
	Prepare          func(ctx context.Context, route *ProviderRoute, session string) (*ProviderPrepared, error)
	RequestHeaders   func(ctx context.Context, call *ProviderCall) (map[string]string, error)
	RequestBody      func(ctx context.Context, call *ProviderCall) (map[string]any, error)
	Rewrite          func(ctx context.Context, call *ProviderCall, messages []map[string]any) ([]map[string]any, error)
}

type carried struct {
	mu       sync.Mutex
	events   []*ProviderEvent
	done     bool
	response *ProviderResponse
	failure  *protocolv1.ProviderFailure
	came     chan struct{}
	stop     context.CancelFunc
}

func (c *carried) add(event *ProviderEvent) {
	c.mu.Lock()
	c.events = append(c.events, event)
	c.mu.Unlock()
	select {
	case c.came <- struct{}{}:
	default:
	}
}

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
			return nil, fmt.Errorf("model provider %s uses wire %s without a BaseURL, BaseURLEnv, or Prepare", name, wireName)
		}
	case "", WireExtension:
		if m.Stream == nil {
			return nil, fmt.Errorf("model provider %s requires a built-in wire or a Stream function", name)
		}
		wireName = WireExtension
	default:
		return nil, fmt.Errorf("model provider %s uses unknown wire %s", name, wireName)
	}
	auth := strings.TrimSpace(m.Auth)
	switch auth {
	case "", AuthAPIKey, AuthNone, AuthSignIn:
	default:
		return nil, fmt.Errorf("model provider %s uses invalid auth %q (want api_key, none, or sign_in)", name, auth)
	}
	keyHeader := strings.ToLower(strings.TrimSpace(m.KeyHeader))
	switch keyHeader {
	case "", KeyBearer, KeyXAPIKey, KeyAPIKey, KeyGoogAPIKey:
	default:
		return nil, fmt.Errorf("model provider %s uses invalid KeyHeader %q (want bearer, x-api-key, api-key, or x-goog-api-key)", name,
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
	stream := func(handle string) (*carried, error) {
		mu.Lock()
		defer mu.Unlock()
		if found, ok := streams[handle]; ok {
			return found, nil
		}
		return nil, wire.Unknown("stream %s is not active", handle)
	}
	forget := func(handle string) {
		mu.Lock()
		defer mu.Unlock()
		if found, ok := streams[handle]; ok {
			found.stop()
			delete(streams, handle)
		}
	}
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
