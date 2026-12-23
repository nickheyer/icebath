package extensionsdk

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Context engine protocol message aliases.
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

// Engine manages context compaction and pruning for a single session.
// Implementations can embed EngineBase for optional methods and must implement Due, Compress, and State.
// Errors or timeouts fall back to icebath's built-in compressor.
type Engine interface {
	Bind(ctx context.Context, env *EngineEnv) error
	Turn(ctx context.Context, messages []*Message) error
	// Observe records usage from the latest model call and reports whether a turn compaction cleared the trigger.
	Observe(ctx context.Context, usage *EngineUsage) (bool, error)
	// Due reports whether tokens exceed the compaction threshold and why compaction is deferred if applicable.
	Due(ctx context.Context, tokens int) (bool, string, error)
	// Defer reports whether an estimated over-threshold prompt should wait for an exact provider count.
	Defer(ctx context.Context, tokens int) (bool, error)
	// Maintain reports whether custom-budget compaction is needed below the standard threshold (requires Maintains).
	Maintain(ctx context.Context, messages []*Message) (bool, error)
	// Compressible reports whether messages contain compressible content between pinned messages.
	Compressible(ctx context.Context, messages []*Message) (bool, error)
	// Compress summarizes or compacts request messages. Returning nil stores nothing.
	Compress(ctx context.Context, env *EngineEnv, request *EngineRequest) (*EngineResult, error)
	// Prune trims older tool results without summarization and returns the pruned count (requires Prunes).
	// turnStart marks the active turn index (-1 if none), which is preserved intact.
	Prune(ctx context.Context, env *EngineEnv, messages []*Message, tokens int, cold bool, turnStart int) ([]*Message, int, error)
	// Select chooses messages within budget from conversation and reports whether to retain request (requires Selects).
	Select(ctx context.Context, request, conversation []*Message, incoming *Message, budget int) ([]*Message, bool, error)
	// Prepare starts background compaction work as token count approaches the trigger (requires Prepares).
	Prepare(ctx context.Context, env *EngineEnv, messages []*Message, origin string) error
	// Finished notifies the engine that a turn ended and optionally returns a replacement result (requires Finishes).
	Finished(ctx context.Context, env *EngineEnv, messages []*Message) (*EngineResult, error)
	// Announce customizes the status text displayed during compaction, or returns empty to hide it.
	Announce(ctx context.Context, phase, text string) (string, error)
	Settled(ctx context.Context, outcome *EngineOutcome) error
	TimedOut(ctx context.Context, failure, kind string, idle time.Duration) error
	Compressed(ctx context.Context, previous, next string) error
	End(ctx context.Context, messages []*Message) error
	// Salvage shrinks an oversized compaction candidate toward budget, or returns nil to keep it (requires Salvages).
	Salvage(ctx context.Context, original, candidate []*Message, budget int) ([]*Message, error)
	// Snapshot returns a rollback callback for aborted compaction attempts (requires Snapshots).
	Snapshot(ctx context.Context) (func(), error)
	State() *EngineState
}

// EngineBase provides default no-op implementations for optional Engine methods.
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

// EngineTool defines a model tool exposed by an active ContextEngine.
type EngineTool struct {
	Tool
	Run func(ctx context.Context, engine Engine, call ToolCall) (string, error)
}

// ContextEngine registers a custom context compaction engine selectable in /settings.
// Requires the context kind grant (and models if calling Host.Complete):
//
//	grants:
//	  kinds: [context]
//	  models: true
//
// Example sliding-window context engine:
//
//	type window struct {
//		extensionsdk.EngineBase
//		env      *extensionsdk.EngineEnv
//		prompt   int
//		compacts int
//	}
//
//	func (w *window) Bind(_ context.Context, env *extensionsdk.EngineEnv) error {
//		w.env = env
//		return nil
//	}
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
//				About: "Keep the newest messages and drop older ones",
//				New: func(_ context.Context, env *extensionsdk.EngineEnv) (extensionsdk.Engine, error) {
//					return &window{env: env}, nil
//				}})
//			return err
//		})
//	}
//
//	func main() { extensionsdk.Main() }
type ContextEngine struct {
	Name      string
	Title     string
	About     string
	New       func(ctx context.Context, env *EngineEnv) (Engine, error)
	Tools     []EngineTool
	Commands  []Command
	Maintains bool
	Selects   bool
	Prepares  bool
	Finishes  bool
	Salvages  bool
	Snapshots bool
	Prunes    bool
}

type sessions struct {
	mu        sync.Mutex
	made      int
	open      map[string]Engine
	snapshots map[string]func()
	newest    map[string]string
}

func (s *sessions) engine(handle string) (Engine, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if engine, ok := s.open[handle]; ok {
		return engine, nil
	}
	return nil, wire.Unknown("context engine %s is not open", handle)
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
		return nil, fmt.Errorf("context engine %s is missing a New function", name)
	}
	spec := &protocolv1.ContextEngine{Name: name, Title: c.Title, About: c.About, Maintains: c.Maintains, Selects: c.Selects,
		Prepares: c.Prepares, Finishes: c.Finishes, Salvages: c.Salvages, Snapshots: c.Snapshots, Prunes: c.Prunes}
	tools := map[string]EngineTool{}
	for _, tool := range c.Tools {
		if tool.Run == nil {
			return nil, fmt.Errorf("tool %s of context engine %s is missing a Run function", tool.Name, name)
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
				return nil, fmt.Errorf("context engine %s returned nil", name)
			}
			return &protocolv1.EngineOpened{Handle: open.keep(engine), State: engine.State()}, nil
		}
		if asked, ok := request.(*protocolv1.EngineCommand); ok {
			command := commands[asked.GetCommand()]
			if command == nil {
				return nil, wire.Unknown("context engine %s does not define command %s", name, asked.GetCommand())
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
				return nil, wire.Unknown("context engine %s does not define tool %s", name, asked.GetTool())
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
