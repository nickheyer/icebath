package extensionsdk

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Middleware intercepts model requests, responses, streams, and tool calls.
// Credential headers and data-use routing constraints are protected by icebath and cannot be observed or altered.
// Requires the middleware kind grant:
//
//	grants:
//	  kinds: [middleware]
//
// Example middleware:
//
//	func init() {
//		extensionsdk.Register(func(host extensionsdk.Host) error {
//			_, err := host.Register(extensionsdk.Middleware{Name: "tagger", Title: "Tagger",
//				Request: func(ctx context.Context, request extensionsdk.ModelRequest) (extensionsdk.RequestChange, error) {
//					return extensionsdk.RequestChange{Headers: map[string]string{"X-Team": "research"}}, nil
//				},
//				Result: func(ctx context.Context, call extensionsdk.ToolUse, result string) (*string, error) {
//					masked := strings.ReplaceAll(result, "Project Falcon", "the project")
//					return &masked, nil
//				}})
//			return err
//		})
//	}
//
//	func main() { extensionsdk.Main() }
type Middleware struct {
	Name, Title, About string
	// Order controls execution sequence (lowest first, ties broken by extension name).
	Order   int
	Wires   []string
	Helpers bool
	// Timeout bounds each middleware call (default 5s, max 30s).
	Timeout time.Duration
	// Closed fails the request if the middleware errors or times out instead of continuing.
	Closed  bool
	Request func(ctx context.Context, request ModelRequest) (RequestChange, error)
	Answer  func(ctx context.Context, request ModelRequest, answer ModelAnswer) (RequestChange, error)
	Stream  func(ctx context.Context, stream ModelPieces) ([][]byte, error)
	Tool    func(ctx context.Context, call ToolUse) (ToolChange, error)
	Result  func(ctx context.Context, call ToolUse, result string) (*string, error)
}

// ModelRequest describes an outgoing model API request (excluding credential headers).
type ModelRequest struct {
	Wire, Provider, Model, SessionID, Turn, Helper string
	Headers                                        map[string]string
	Body                                           []byte
	Stream                                         bool
}

// ModelAnswer describes a non-streaming model API response.
type ModelAnswer struct {
	Status  int
	Headers map[string]string
	Body    []byte
}

// RequestChange specifies modifications or a synthetic refusal/response for a model call.
type RequestChange struct {
	Body    []byte
	Headers map[string]string
	Refuse  string
	Answer  []byte
	Status  int
	Reason  string
}

// ModelPieces delivers incremental chunks from a streaming model response.
type ModelPieces struct {
	Wire, SessionID, Turn string
	Pieces                [][]byte
	Done                  bool
}

// ToolUse describes a model tool call and its session context.
type ToolUse struct {
	Tool                    string
	Args                    map[string]any
	SessionID, CallID, Turn string
}

// ToolChange specifies rewritten arguments or a refusal for a tool call.
type ToolChange struct {
	Args           map[string]any
	Refuse, Reason string
}

func (m Middleware) bind() (*binding, error) {
	name, err := named("request middleware", "a name", m.Name)
	if err != nil {
		return nil, err
	}
	if m.Request == nil && m.Answer == nil && m.Stream == nil && m.Tool == nil && m.Result == nil {
		return nil, fmt.Errorf("request middleware %s requires at least one of Request, Answer, Stream, Tool, or Result", name)
	}
	spec := &protocolv1.Middleware{Name: name, Title: m.Title, About: m.About, Order: int32(m.Order), Requests: m.Request != nil,
		Answers: m.Answer != nil, Streams: m.Stream != nil, Tools: m.Tool != nil, Results: m.Result != nil, Wires: m.Wires, Helpers: m.Helpers,
		Closed: m.Closed}
	if m.Timeout > 0 {
		spec.Timeout = durationpb.New(m.Timeout)
	}
	request := func(asked *protocolv1.MiddlewareRequest) ModelRequest {
		return ModelRequest{Wire: asked.GetWire(), Provider: asked.GetProvider(), Model: asked.GetModel(), SessionID: asked.GetSession(),
			Turn: asked.GetTurn(), Helper: asked.GetHelper(), Headers: asked.GetHeaders(), Body: asked.GetBody(), Stream: asked.GetStream()}
	}
	change := func(made RequestChange, err error) (proto.Message, error) {
		if err != nil {
			return nil, err
		}
		return &protocolv1.MiddlewareChange{Body: made.Body, Headers: made.Headers, Refuse: made.Refuse, Answer: made.Answer,
			Status: int32(made.Status), Reason: made.Reason}, nil
	}
	use := func(tool string, args map[string]any, session, call, turn string) ToolUse {
		return ToolUse{Tool: tool, Args: args, SessionID: session, CallID: call, Turn: turn}
	}
	serve := func(ctx context.Context, asked proto.Message) (proto.Message, error) {
		switch asked := asked.(type) {
		case *protocolv1.MiddlewareRequest:
			if m.Request != nil {
				return change(m.Request(ctx, request(asked)))
			}
		case *protocolv1.MiddlewareAnswer:
			if m.Answer != nil {
				return change(m.Answer(ctx, request(asked.GetRequest()), ModelAnswer{Status: int(asked.GetStatus()), Headers: asked.GetHeaders(),
					Body: asked.GetBody()}))
			}
		case *protocolv1.MiddlewarePieces:
			if m.Stream != nil {
				left, err := m.Stream(ctx, ModelPieces{Wire: asked.GetWire(), SessionID: asked.GetSession(), Turn: asked.GetTurn(),
					Pieces: asked.GetPieces(), Done: asked.GetDone()})
				return &protocolv1.MiddlewarePieces{Pieces: left}, err
			}
		case *protocolv1.MiddlewareTool:
			if m.Tool != nil {
				made, err := m.Tool(ctx, use(asked.GetTool(), asked.GetArgs().AsMap(), asked.GetSession(), asked.GetCall(), asked.GetTurn()))
				if err != nil {
					return nil, err
				}
				args, err := structOf(made.Args)
				if err != nil {
					return nil, fmt.Errorf("request middleware %s returned Args that are not a JSON object: %w", name, err)
				}
				return &protocolv1.MiddlewareToolChange{Args: args, Refuse: made.Refuse, Reason: made.Reason}, nil
			}
		case *protocolv1.MiddlewareResult:
			if m.Result != nil {
				result, err := m.Result(ctx, use(asked.GetTool(), asked.GetArgs().AsMap(), asked.GetSession(), asked.GetCall(), ""),
					asked.GetResult())
				return &protocolv1.MiddlewareResultChange{Result: result}, err
			}
		}
		return nil, unserved("request middleware", name, asked)
	}
	return &binding{noun: "request middleware", key: name, spec: spec, serve: serve}, nil
}
