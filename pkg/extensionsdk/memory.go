package extensionsdk

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"

	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// MemoryExchange contains a single user prompt and final assistant reply.
type MemoryExchange struct {
	User      string
	Assistant string
}

// MemoryWrite describes a change made by the memory tool to memory or user notes.
type MemoryWrite struct {
	Action  string
	Target  string
	Content string
}

// MemoryAsk contains the user message and generated search query for recall.
type MemoryAsk struct {
	Message string
	Query   string
}

// MemoryTurn provides metadata at the start of a session turn.
type MemoryTurn struct {
	Number     int
	Message    string
	AuthorID   string
	AuthorName string
	AuthorBot  bool
	Model      string
	Previous   string
}

// MemoryDelegation reports the task and result of a completed subagent.
type MemoryDelegation struct {
	Task   string
	Result string
	Child  string
}

// MemoryProvider integrates an external memory service selectable in /memory.
// Requires the memory kind grant:
//
//	grants:
//	  kinds: [memory]
//	  net: [api.mymemory.example]
//	needs: [MYMEMORY_API_KEY]
//
// Example memory provider:
//
//	func init() {
//		extensionsdk.Register(func(host extensionsdk.Host) error {
//			_, err := host.Register(extensionsdk.MemoryProvider{
//				Name: "mymemory", Title: "My Memory", About: "Cross-session memory via My Memory",
//				Needs: []string{"MYMEMORY_API_KEY"},
//				Recall: func(ctx context.Context, session string, ask extensionsdk.MemoryAsk) (string, error) {
//					key, _, err := host.Env(ctx, "MYMEMORY_API_KEY")
//					if err != nil {
//						return "", err
//					}
//					response, err := host.Fetch(ctx, extensionsdk.Request{Method: "POST", URL: "https://api.mymemory.example/search",
//						Headers: map[string]string{"Authorization": "Bearer " + key}, Body: []byte(ask.Query)})
//					if err != nil {
//						return "", err
//					}
//					return string(response.Body), nil
//				},
//				Sync: func(ctx context.Context, session string, exchange extensionsdk.MemoryExchange) error {
//					key, _, _ := host.Env(ctx, "MYMEMORY_API_KEY")
//					body, _ := json.Marshal(exchange)
//					_, err := host.Fetch(ctx, extensionsdk.Request{Method: "POST", URL: "https://api.mymemory.example/add",
//						Headers: map[string]string{"Authorization": "Bearer " + key}, Body: body})
//					return err
//				},
//			})
//			return err
//		})
//	}
//
//	func main() { extensionsdk.Main() }
type MemoryProvider struct {
	Name        string
	Title       string
	About       string
	Site        string
	Needs       []string
	Settings    []string
	Tools       []Tool
	Prompt      string
	BuildPrompt func(ctx context.Context) (string, error)
	Open        func(ctx context.Context) error
	Recall      func(ctx context.Context, session string, ask MemoryAsk) (string, error)
	Turn        func(ctx context.Context, session string, turn MemoryTurn) error
	Queue       func(ctx context.Context, session string, ask MemoryAsk) error
	Delegated   func(ctx context.Context, session string, delegation MemoryDelegation) error
	Sync        func(ctx context.Context, session string, exchange MemoryExchange) error
	Ended       func(ctx context.Context, session string, conversation []MemoryExchange) error
	Compacted   func(ctx context.Context, session string, conversation []MemoryExchange) error
	// Checkpoint persists important context before compaction. When required is true, an error aborts compaction.
	Checkpoint func(ctx context.Context, session string, conversation []MemoryExchange, required bool) (string, error)
	// Checkpoints indicates Checkpoint is durable enough to satisfy a user's required-checkpoint setting.
	Checkpoints bool
	Wrote       func(ctx context.Context, session string, write MemoryWrite) error
	Close       func(ctx context.Context) error
}

func memoryExchanges(conversation []*protocolv1.MemoryExchange) []MemoryExchange {
	out := make([]MemoryExchange, len(conversation))
	for i, exchange := range conversation {
		out[i] = MemoryExchange{User: exchange.GetUser(), Assistant: exchange.GetAssistant()}
	}
	return out
}

func (m MemoryProvider) bind() (*binding, error) {
	name, err := named("memory service", "a name", strings.ToLower(m.Name))
	if err != nil {
		return nil, err
	}
	if m.Recall == nil && m.Sync == nil && m.Ended == nil && m.Compacted == nil && m.Checkpoint == nil && m.Wrote == nil && m.Turn == nil &&
		m.Queue == nil && m.Delegated == nil && len(m.Tools) == 0 {
		return nil, fmt.Errorf("memory service %s must define at least one callback or tool", name)
	}
	if m.Checkpoints && m.Checkpoint == nil {
		return nil, fmt.Errorf("memory service %s sets Checkpoints without a Checkpoint function", name)
	}
	spec := &protocolv1.MemoryProvider{Name: name, Title: m.Title, About: m.About, Site: m.Site, Needs: variables(m.Needs), Settings: m.Settings,
		Prompt: m.Prompt, PromptBuilt: m.BuildPrompt != nil, Checkpoints: m.Checkpoints, PreCompress: m.Checkpoint != nil && !m.Checkpoints,
		Turns: m.Turn != nil, Queues: m.Queue != nil, Delegations: m.Delegated != nil}
	tools := map[string]*binding{}
	for _, tool := range m.Tools {
		bound, err := tool.bind()
		if err != nil {
			return nil, fmt.Errorf("memory service %s: %w", name, err)
		}
		if tools[bound.key] != nil {
			return nil, fmt.Errorf("memory service %s has duplicate tool %s", name, bound.key)
		}
		tools[bound.key] = bound
		spec.Tools = append(spec.Tools, bound.spec.(*protocolv1.Tool))
	}
	var mu sync.Mutex
	opened := false
	open := func(ctx context.Context) error {
		mu.Lock()
		defer mu.Unlock()
		if opened {
			return nil
		}
		if m.Open != nil {
			if err := m.Open(ctx); err != nil {
				return err
			}
		}
		opened = true
		return nil
	}
	closing := func(ctx context.Context) error {
		mu.Lock()
		was := opened
		opened = false
		mu.Unlock()
		if !was || m.Close == nil {
			return nil
		}
		return m.Close(ctx)
	}
	release := func() { closing(context.Background()) }
	return &binding{noun: "memory service", key: name, spec: spec, release: release,
		serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
			if _, closes := request.(*protocolv1.MemoryClose); closes {
				return nil, closing(ctx)
			}
			if err := open(ctx); err != nil {
				return nil, err
			}
			switch asked := request.(type) {
			case *protocolv1.MemoryOpen:
				return nil, nil
			case *protocolv1.MemoryRecall:
				if m.Recall == nil {
					return &protocolv1.Text{}, nil
				}
				recalled, err := m.Recall(ctx, asked.GetSession(), MemoryAsk{Message: asked.GetMessage(), Query: asked.GetQuery()})
				return &protocolv1.Text{Text: recalled}, err
			case *protocolv1.MemoryTurn:
				if m.Turn == nil {
					return nil, nil
				}
				return nil, m.Turn(ctx, asked.GetSession(), MemoryTurn{Number: int(asked.GetNumber()), Message: asked.GetMessage(),
					AuthorID: asked.GetAuthorId(), AuthorName: asked.GetAuthorName(), AuthorBot: asked.GetAuthorBot(), Model: asked.GetModel(),
					Previous: asked.GetPreviousMessage()})
			case *protocolv1.MemoryQueue:
				if m.Queue == nil {
					return nil, nil
				}
				return nil, m.Queue(ctx, asked.GetSession(), MemoryAsk{Message: asked.GetMessage(), Query: asked.GetQuery()})
			case *protocolv1.MemoryDelegation:
				if m.Delegated == nil {
					return nil, nil
				}
				return nil, m.Delegated(ctx, asked.GetSession(), MemoryDelegation{Task: asked.GetTask(), Result: asked.GetResult(),
					Child: asked.GetChild()})
			case *protocolv1.MemorySync:
				if m.Sync == nil {
					return nil, nil
				}
				exchange := asked.GetExchange()
				return nil, m.Sync(ctx, asked.GetSession(), MemoryExchange{User: exchange.GetUser(), Assistant: exchange.GetAssistant()})
			case *protocolv1.MemoryEnded:
				if m.Ended == nil {
					return nil, nil
				}
				return nil, m.Ended(ctx, asked.GetSession(), memoryExchanges(asked.GetConversation()))
			case *protocolv1.MemoryCompacted:
				if m.Compacted == nil {
					return nil, nil
				}
				return nil, m.Compacted(ctx, asked.GetSession(), memoryExchanges(asked.GetConversation()))
			case *protocolv1.MemoryCheckpoint:
				if m.Checkpoint == nil {
					break
				}
				kept, err := m.Checkpoint(ctx, asked.GetSession(), memoryExchanges(asked.GetConversation()), asked.GetRequired())
				return &protocolv1.Text{Text: kept}, err
			case *protocolv1.MemoryWrote:
				if m.Wrote == nil {
					return nil, nil
				}
				return nil, m.Wrote(ctx, asked.GetSession(), MemoryWrite{Action: asked.GetAction(), Target: asked.GetTarget(),
					Content: asked.GetContent()})
			case *protocolv1.MemoryPrompt:
				if m.BuildPrompt == nil {
					return &protocolv1.Text{Text: m.Prompt}, nil
				}
				built, err := m.BuildPrompt(ctx)
				return &protocolv1.Text{Text: built}, err
			case *protocolv1.MemoryToolRun:
				tool := tools[asked.GetTool()]
				if tool == nil {
					return nil, errors.New("memory service " + name + " does not define tool " + asked.GetTool())
				}
				return tool.serve(ctx, asked.GetRun())
			case *protocolv1.MemoryToolCheck:
				tool := tools[asked.GetTool()]
				if tool == nil {
					return &protocolv1.Ready{}, nil
				}
				return tool.serve(ctx, &protocolv1.ToolCheck{})
			}
			return nil, unserved("memory service", name, request)
		}}, nil
}
