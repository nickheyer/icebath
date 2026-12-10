package extensionsdk

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Middleware that stands in the path of every request the sessions of the profile send the model and of every tool call they run: it reads
// each and may change it, refuse it or answer it in its place, and reads and may change what comes back. Each function left nil is a phase
// it does not take. Standing in that path is a matter of trust, so the manifest grants the kind middleware, which the user agrees to as
// the extension installs and sees on its page, in Status and in the security audit:
//
//	grants:
//	  kinds: [middleware]
//
// Several middlewares run in the order of their Order, each on what the one before left. One that fails or runs out of its time is passed
// over unless it is Closed, when the request fails in words. A middleware never sees a credential header, never sets one and never changes
// where a request goes. A request keeps the routing and headers its data use limits ask for, such as no training on its content, whatever
// body or headers a middleware puts in place. A whole extension that keeps a header on every request and masks a word in every result of a
// tool:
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
	// Place in the chain, lower first. Middlewares of one place go in the order of their extensions' names
	Order int
	// Wires of the requests it takes, such as chat_completions, anthropic_messages, codex_responses, gemini_native or bedrock_converse,
	// every one when none. And the requests of helper models besides those of the agent's turns
	Wires   []string
	Helpers bool
	// Longest one ask may take, 5 seconds when zero and 30 at most
	Timeout time.Duration
	// A failure of it, or a request it took too long over, fails the request rather than letting it go on as the ones before it left it
	Closed bool
	// A request to the model before it goes out: its body is JSON as its wire writes it
	Request func(ctx context.Context, request ModelRequest) (RequestChange, error)
	// The whole answer of a request that is not streamed, as it came back from a provider that took it: a change of its Body puts another
	// in its place. Answers of failures, and streams of them, go back to the agent as they came
	Answer func(ctx context.Context, request ModelRequest, answer ModelAnswer) (RequestChange, error)
	// Pieces of a streamed answer as they come, each JSON as the wire carries it, answering those that go on in their place: the same
	// pieces to keep them, none to hold them back for later, more to add some. Done says the stream ended, with no pieces
	Stream func(ctx context.Context, stream ModelPieces) ([][]byte, error)
	// A tool call before it runs, and its result once it ran: answering other arguments, a refusal, or another result, nil to keep it
	Tool   func(ctx context.Context, call ToolUse) (ToolChange, error)
	Result func(ctx context.Context, call ToolUse, result string) (*string, error)
}

// A request to the model: the wire it speaks, the provider and model it goes to, the session, turn and helper task it is for, its headers
// with credentials left out, its body as JSON as the wire writes it, and whether its answer streams
type ModelRequest struct {
	Wire, Provider, Model, SessionID, Turn, Helper string
	Headers                                        map[string]string
	Body                                           []byte
	Stream                                         bool
}

// The whole answer of a request: its status, headers with credentials left out, and body as the wire writes it
type ModelAnswer struct {
	Status  int
	Headers map[string]string
	Body    []byte
}

// What a middleware makes of a request or an answer, nothing set leaving it as it is: a body in its place, headers set over its own, a
// refusal in words, or, for a request, an answer in its place with its status (200 when zero), a stream for a streamed request; Reason
// is said in the log
type RequestChange struct {
	Body    []byte
	Headers map[string]string
	Refuse  string
	Answer  []byte
	Status  int
	Reason  string
}

// Pieces of a streamed answer as they came, of the wire, session and turn of the request. Done once the stream ended
type ModelPieces struct {
	Wire, SessionID, Turn string
	Pieces                [][]byte
	Done                  bool
}

// A tool call: the tool, the arguments it runs on, the session, the call and the turn it is of
type ToolUse struct {
	Tool                    string
	Args                    map[string]any
	SessionID, CallID, Turn string
}

// What a middleware makes of a tool call, nothing set leaving it as it is: arguments in place of its own, or a refusal the model is told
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
		return nil, fmt.Errorf("request middleware %s has no phase function: give it a request, answer, stream, tool or result function", name)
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
					return nil, fmt.Errorf("the arguments returned by request middleware %s are not a JSON object: %w", name, err)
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
