package extensionsdk

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// What a context engine and icebath tell each other of: a message of a session as icebath keeps it, with its role, text, reasoning, tool
// calls and media. What an engine works with. The tokens a request took. Its figures. A compression asked for, what it came to and how it
// ended
type (
	Message       = sessionsv1.Message
	EngineEnv     = protocolv1.EngineEnv
	EngineUsage   = protocolv1.EngineUsage
	EngineState   = protocolv1.EngineState
	EngineRequest = protocolv1.EngineRequest
	EngineResult  = protocolv1.EngineResult
	EngineRecord  = protocolv1.EngineRecord
	EngineOutcome = protocolv1.EngineOutcome
)

// Engine is the context engine for one session, created by a ContextEngine's New when icebath opens the session. An engine embeds
// EngineBase for every method that keeps the default behavior, and implements Due, Compress and State, which every engine must answer.
// When a method returns an error or does not answer in time, icebath's built-in compressor handles the call and the user is notified
type Engine interface {
	// Takes the session's model, window and settings as they change
	Bind(ctx context.Context, env *EngineEnv) error
	// Told a turn starts with the messages the model is sent
	Turn(ctx context.Context, messages []*Message) error
	// Takes what the newest call of the main model took, nil when the provider said nothing. Whether it confirms a compression of the turn
	// cleared the trigger
	Observe(ctx context.Context, usage *EngineUsage) (bool, error)
	// Whether a request of that many tokens is to be compressed now, and when it should be but is held off, why
	Due(ctx context.Context, tokens int) (bool, string, error)
	// Whether a rough estimate over the trigger waits for the provider's own count of the next request before compressing
	Defer(ctx context.Context, tokens int) (bool, error)
	// Whether it asks for a compression below the trigger, for an engine that keeps a budget of its own: ContextEngine.Maintains
	Maintain(ctx context.Context, messages []*Message) (bool, error)
	// Whether the messages hold anything between what is always kept to compress
	Compressible(ctx context.Context, messages []*Message) (bool, error)
	// The messages compressed. nil stores nothing. Once ctx ended, as when icebath gave the compression up, what it answers is not taken
	Compress(ctx context.Context, env *EngineEnv, request *EngineRequest) (*EngineResult, error)
	// The messages with old tool results cut down without summarizing, and how many were: ContextEngine.Prunes. cold says the provider's
	// cache of the prompt expired; the messages from turnStart on are the turn in progress, which icebath keeps whole (-1 for none)
	Prune(ctx context.Context, env *EngineEnv, messages []*Message, tokens int, cold bool, turnStart int) ([]*Message, int, error)
	// Messages the request is to carry in place of those given, picked from the whole session within the budget, and whether to keep those
	// given: ContextEngine.Selects
	Select(ctx context.Context, request, conversation []*Message, incoming *Message, budget int) ([]*Message, bool, error)
	// Starts work ahead of the next compression as the session nears the trigger: ContextEngine.Prepares
	Prepare(ctx context.Context, env *EngineEnv, messages []*Message, origin string) error
	// Told a turn ended with the messages it left. A result to store in their place, nil for none: ContextEngine.Finishes. A result
	// without messages stores nothing, its record naming the work's failure, if any
	Finished(ctx context.Context, env *EngineEnv, messages []*Message) (*EngineResult, error)
	// Status line shown while it compresses in the phase, from the default given. Empty shows none
	Announce(ctx context.Context, phase, text string) (string, error)
	// Told how the result of its last compression or Finished came to an end, or of a compression of the session another engine stored
	Settled(ctx context.Context, outcome *EngineOutcome) error
	// Told its last compression was given up for want of progress or time, so the next waits longer
	TimedOut(ctx context.Context, failure, kind string, idle time.Duration) error
	// Told a compression was stored, the session going on as next
	Compressed(ctx context.Context, previous, next string) error
	// The session ended with the messages it was left with
	End(ctx context.Context, messages []*Message) error
	// A compression larger than what it replaces, shrunk toward the budget. nil keeps it: ContextEngine.Salvages
	Salvage(ctx context.Context, original, candidate []*Message, budget int) ([]*Message, error)
	// What puts the engine back as it is now, for an attempt given up before it was stored: ContextEngine.Snapshots
	Snapshot(ctx context.Context) (func(), error)
	// Its figures as they stand, which every answer carries to icebath
	State() *EngineState
}

// What an engine leaves to the defaults, embedded by engines
type EngineBase struct{}

func (EngineBase) Bind(context.Context, *EngineEnv) error              { return nil }
func (EngineBase) Turn(context.Context, []*Message) error              { return nil }
func (EngineBase) Observe(context.Context, *EngineUsage) (bool, error) { return false, nil }
func (EngineBase) Defer(context.Context, int) (bool, error)            { return false, nil }
func (EngineBase) Maintain(context.Context, []*Message) (bool, error)  { return false, nil }
func (EngineBase) Compressible(context.Context, []*Message) (bool, error) {
	return true, nil
}
func (EngineBase) Prune(_ context.Context, _ *EngineEnv, messages []*Message, _ int, _ bool, _ int) ([]*Message, int, error) {
	return messages, 0, nil
}
func (EngineBase) Select(context.Context, []*Message, []*Message, *Message, int) ([]*Message, bool, error) {
	return nil, true, nil
}
func (EngineBase) Prepare(context.Context, *EngineEnv, []*Message, string) error { return nil }
func (EngineBase) Finished(context.Context, *EngineEnv, []*Message) (*EngineResult, error) {
	return nil, nil
}
func (EngineBase) Announce(_ context.Context, _, text string) (string, error)    { return text, nil }
func (EngineBase) Settled(context.Context, *EngineOutcome) error                 { return nil }
func (EngineBase) TimedOut(context.Context, string, string, time.Duration) error { return nil }
func (EngineBase) Compressed(context.Context, string, string) error              { return nil }
func (EngineBase) End(context.Context, []*Message) error                         { return nil }
func (EngineBase) Salvage(context.Context, []*Message, []*Message, int) ([]*Message, error) {
	return nil, nil
}
func (EngineBase) Snapshot(context.Context) (func(), error) { return nil, nil }

// Tool a context engine gives the model while it is the profile's engine, its call handed the engine of the session that made it
type EngineTool struct {
	Tool
	Run func(ctx context.Context, engine Engine, call ToolCall) (string, error)
}

// Engine that keeps a long session within the model's limit, which a user picks as the profile's context engine in /settings as icebath's
// own compressor is. It reads every session of the profile and rewrites it as it is compacted, so the manifest grants the kind context:
//
//	grants:
//	  kinds: [context]
//	  models: true
//
// icebath opens an engine of it for each session with New and asks the engine through the session's life. A summary the engine writes
// can ask the profile's helper models with Host.Complete, for a manifest that grants models. An engine whose extension stopped is opened
// again with what the session last told it. A whole extension, an engine that keeps the newest messages within three quarters of the
// window and drops the oldest:
//
//	type window struct {
//		extensionsdk.EngineBase
//		env      *extensionsdk.EngineEnv
//		prompt   int
//		compacts int
//	}
//
//	func (w *window) Bind(_ context.Context, env *extensionsdk.EngineEnv) error { w.env = env. Return nil }
//
//	func (w *window) Observe(_ context.Context, usage *extensionsdk.EngineUsage) (bool, error) {
//		if usage != nil {
//			w.prompt = int(usage.GetInput() + usage.GetCacheRead() + usage.GetCacheWrite())
//		}
//		return false, nil
//	}
//
//	func (w *window) Due(_ context.Context, tokens int) (bool, string, error) {
//		return tokens > int(w.env.GetWindow())*3/4, "", nil
//	}
//
//	func (w *window) Compress(_ context.Context, _ *extensionsdk.EngineEnv, request *extensionsdk.EngineRequest) (*extensionsdk.EngineResult, error) {
//		kept := request.GetMessages()
//		if len(kept) > 20 {
//			kept = kept[len(kept)-20:]
//		}
//		w.compacts++
//		return &extensionsdk.EngineResult{Messages: kept}, nil
//	}
//
//	func (w *window) State() *extensionsdk.EngineState {
//		return &extensionsdk.EngineState{Prompt: int32(w.prompt), Window: w.env.GetWindow(), Threshold: w.env.GetWindow() * 3 / 4,
//			Percent: 0.75, Compressions: int32(w.compacts)}
//	}
//
//	func init() {
//		extensionsdk.Register(func(host extensionsdk.Host) error {
//			_, err := host.Register(extensionsdk.ContextEngine{Name: "window", Title: "Newest messages",
//				About: "Keep the newest messages and drop the oldest",
//				New: func(_ context.Context, env *extensionsdk.EngineEnv) (extensionsdk.Engine, error) {
//					return &window{env: env}, nil
//				}})
//			return err
//		})
//	}
//
//	func main() { extensionsdk.Main() }
type ContextEngine struct {
	// As the context engine setting names it, in lower case, and what a user calls it
	Name  string
	Title string
	About string
	// Makes the engine of a session icebath opens
	New func(ctx context.Context, env *EngineEnv) (Engine, error)
	// Tools it gives the model and slash commands it offers while it is the profile's engine
	Tools    []EngineTool
	Commands []Command
	// What its engines answer beyond what every one does, each asked of them only when set
	Maintains bool
	Selects   bool
	Prepares  bool
	Finishes  bool
	Salvages  bool
	Snapshots bool
	Prunes    bool
}

// Engines of the sessions icebath opened, by handle, and the snapshots they kept: the newest of each engine, which every try of a
// compression that was given up puts back, so a restore leaves it in place until the next snapshot or the end of the engine
type sessions struct {
	mu        sync.Mutex
	made      int
	open      map[string]Engine
	snapshots map[string]func()
	newest    map[string]string
}

// Engine of the handle, the protocol's unknown failure for one this process does not hold, which icebath opens again
func (s *sessions) engine(handle string) (Engine, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if engine, ok := s.open[handle]; ok {
		return engine, nil
	}
	return nil, wire.Unknown("no context engine is open as %s", handle)
}

func (s *sessions) keep(engine Engine) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.made++
	handle := "engine" + strconv.Itoa(s.made)
	s.open[handle] = engine
	return handle
}

func (c ContextEngine) bind() (*binding, error) {
	name, err := named("context engine", "a name", strings.ToLower(c.Name))
	if err != nil {
		return nil, err
	}
	if c.New == nil {
		return nil, fmt.Errorf("context engine %s has no function that makes its engines", name)
	}
	spec := &protocolv1.ContextEngine{Name: name, Title: c.Title, About: c.About, Maintains: c.Maintains, Selects: c.Selects,
		Prepares: c.Prepares, Finishes: c.Finishes, Salvages: c.Salvages, Snapshots: c.Snapshots, Prunes: c.Prunes}
	tools := map[string]EngineTool{}
	for _, tool := range c.Tools {
		if tool.Run == nil {
			return nil, fmt.Errorf("the tool %s of context engine %s has no run function", tool.Name, name)
		}
		described := tool.Tool
		described.Handler = func(context.Context, ToolCall) (string, error) { return "", nil }
		bound, err := described.bind()
		if err != nil {
			return nil, fmt.Errorf("context engine %s: %w", name, err)
		}
		tools[bound.key] = tool
		spec.Tools = append(spec.Tools, bound.spec.(*protocolv1.Tool))
	}
	commands := map[string]*binding{}
	for _, command := range c.Commands {
		bound, err := command.bind()
		if err != nil {
			return nil, fmt.Errorf("context engine %s: %w", name, err)
		}
		commands[bound.key] = bound
		spec.Commands = append(spec.Commands, bound.spec.(*protocolv1.Command))
	}
	open := &sessions{open: map[string]Engine{}, snapshots: map[string]func(){}, newest: map[string]string{}}
	// An answer with the engine's figures as they stand
	stated := func(engine Engine, err error) (proto.Message, error) {
		if err != nil {
			return nil, err
		}
		state := engine.State()
		if state == nil {
			state = &EngineState{}
		}
		return state, nil
	}
	return &binding{noun: "context engine", key: name, spec: spec, serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
		if asked, ok := request.(*protocolv1.EngineOpen); ok {
			engine, err := c.New(ctx, asked.GetEnv())
			if err != nil {
				return nil, err
			}
			if engine == nil {
				return nil, fmt.Errorf("context engine %s did not return an engine", name)
			}
			return &protocolv1.EngineOpened{Handle: open.keep(engine), State: engine.State()}, nil
		}
		if asked, ok := request.(*protocolv1.EngineCommand); ok {
			command := commands[asked.GetCommand()]
			if command == nil {
				return nil, wire.Unknown("context engine %s has no command %s", name, asked.GetCommand())
			}
			return command.serve(ctx, &protocolv1.CommandRun{Argument: asked.GetArgument(), Session: asked.GetSession(), Cwd: asked.GetCwd()})
		}
		handle, ok := request.(interface{ GetHandle() string })
		if !ok {
			return nil, unserved("context engine", name, request)
		}
		engine, err := open.engine(handle.GetHandle())
		if err != nil {
			return nil, err
		}
		switch asked := request.(type) {
		case *protocolv1.EngineBind:
			return stated(engine, engine.Bind(ctx, asked.GetEnv()))
		case *protocolv1.EngineTurn:
			return stated(engine, engine.Turn(ctx, asked.GetMessages()))
		case *protocolv1.EngineObserve:
			confirmed, err := engine.Observe(ctx, asked.GetUsage())
			if err != nil {
				return nil, err
			}
			return &protocolv1.EngineObserved{Confirmed: confirmed, State: engine.State()}, nil
		case *protocolv1.EngineDue:
			due, why, err := engine.Due(ctx, int(asked.GetTokens()))
			if err != nil {
				return nil, err
			}
			return &protocolv1.EngineVerdict{Yes: due, Why: why, State: engine.State()}, nil
		case *protocolv1.EngineDefer:
			yes, err := engine.Defer(ctx, int(asked.GetTokens()))
			if err != nil {
				return nil, err
			}
			return &protocolv1.EngineVerdict{Yes: yes, State: engine.State()}, nil
		case *protocolv1.EngineMaintain:
			yes, err := engine.Maintain(ctx, asked.GetMessages())
			if err != nil {
				return nil, err
			}
			return &protocolv1.EngineVerdict{Yes: yes, State: engine.State()}, nil
		case *protocolv1.EngineCompressible:
			yes, err := engine.Compressible(ctx, asked.GetMessages())
			if err != nil {
				return nil, err
			}
			return &protocolv1.EngineVerdict{Yes: yes, State: engine.State()}, nil
		case *protocolv1.EngineCompress:
			result, err := engine.Compress(ctx, asked.GetEnv(), asked.GetRequest())
			return resulted(engine, result, err)
		case *protocolv1.EngineFinished:
			result, err := engine.Finished(ctx, asked.GetEnv(), asked.GetMessages())
			return resulted(engine, result, err)
		case *protocolv1.EnginePrune:
			messages, pruned, err := engine.Prune(ctx, asked.GetEnv(), asked.GetMessages(), int(asked.GetTokens()), asked.GetCold(),
				int(asked.GetTurnStart()))
			if err != nil {
				return nil, err
			}
			return &protocolv1.EnginePruned{Messages: messages, Pruned: count(pruned), State: engine.State()}, nil
		case *protocolv1.EngineSelect:
			messages, keep, err := engine.Select(ctx, asked.GetRequest(), asked.GetConversation(), asked.GetIncoming(), int(asked.GetBudget()))
			if err != nil {
				return nil, err
			}
			return &protocolv1.EngineSelected{Keep: keep || messages == nil, Messages: messages, State: engine.State()}, nil
		case *protocolv1.EngineSalvage:
			messages, err := engine.Salvage(ctx, asked.GetOriginal(), asked.GetCandidate(), int(asked.GetBudget()))
			if err != nil {
				return nil, err
			}
			return &protocolv1.EngineSelected{Keep: messages == nil, Messages: messages, State: engine.State()}, nil
		case *protocolv1.EnginePrepare:
			return stated(engine, engine.Prepare(ctx, asked.GetEnv(), asked.GetMessages(), asked.GetOrigin()))
		case *protocolv1.EngineAnnounce:
			text, err := engine.Announce(ctx, asked.GetPhase(), asked.GetText())
			return &protocolv1.Text{Text: text}, err
		case *protocolv1.EngineSettled:
			return stated(engine, engine.Settled(ctx, asked.GetOutcome()))
		case *protocolv1.EngineTimedOut:
			return stated(engine, engine.TimedOut(ctx, asked.GetFailure(), asked.GetKind(), asked.GetIdle().AsDuration()))
		case *protocolv1.EngineCompressed:
			return stated(engine, engine.Compressed(ctx, asked.GetPrevious(), asked.GetNext()))
		case *protocolv1.EngineEnd:
			open.mu.Lock()
			delete(open.open, asked.GetHandle())
			delete(open.snapshots, open.newest[asked.GetHandle()])
			delete(open.newest, asked.GetHandle())
			open.mu.Unlock()
			return nil, engine.End(ctx, asked.GetMessages())
		case *protocolv1.EngineSnapshot:
			restore, err := engine.Snapshot(ctx)
			if err != nil || restore == nil {
				return &protocolv1.EngineSnapshotted{}, err
			}
			open.mu.Lock()
			open.made++
			snapshot := "snapshot" + strconv.Itoa(open.made)
			delete(open.snapshots, open.newest[asked.GetHandle()])
			open.newest[asked.GetHandle()] = snapshot
			open.snapshots[snapshot] = restore
			open.mu.Unlock()
			return &protocolv1.EngineSnapshotted{Snapshot: snapshot}, nil
		case *protocolv1.EngineRestore:
			open.mu.Lock()
			restore := open.snapshots[asked.GetSnapshot()]
			open.mu.Unlock()
			if restore != nil {
				restore()
			}
			return stated(engine, nil)
		case *protocolv1.EngineToolRun:
			tool, found := tools[asked.GetTool()]
			if !found {
				return nil, wire.Unknown("context engine %s has no tool %s", name, asked.GetTool())
			}
			run := asked.GetRun()
			var use []string
			text, err := tool.Run(ctx, engine, ToolCall{Args: run.GetArgs().AsMap(), CallID: run.GetCall(), SessionID: run.GetSession(),
				Cwd: run.GetCwd(), use: &use})
			return &protocolv1.ToolResult{Text: text, DataUse: use}, err
		}
		return nil, unserved("context engine", name, request)
	}}, nil
}

// An answer of a compression with the engine's figures, none for a nil result
func resulted(engine Engine, result *EngineResult, err error) (proto.Message, error) {
	if err != nil {
		return nil, err
	}
	if result == nil {
		result = &EngineResult{None: true}
	}
	result.State = engine.State()
	return result, nil
}
