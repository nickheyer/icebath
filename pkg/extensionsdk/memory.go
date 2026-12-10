package extensionsdk

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"

	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// One exchange of a turn: what the user sent and what the agent answered last
type MemoryExchange struct {
	User      string
	Assistant string
}

// A change the memory tool made to the agent's own notes: add, replace or remove, of memory or user, with the whole entry it made or
// removed
type MemoryWrite struct {
	Action  string
	Target  string
	Content string
}

// What memory is searched with for a turn: the message the user sent, and the question a helper model made of it, the message itself
// when none was made
type MemoryAsk struct {
	Message string
	Query   string
}

// A turn of a session as it begins: its number among the session's turns, 1 for the first, the message, who wrote it as a chat app tells
// it, empty where nobody says, the model that answers it, and the last message the user sent before it, empty for none
type MemoryTurn struct {
	Number     int
	Message    string
	AuthorID   string
	AuthorName string
	AuthorBot  bool
	Model      string
	Previous   string
}

// The work of a subagent once it ended: the task it was handed, what it answered, and its own session
type MemoryDelegation struct {
	Task   string
	Result string
	Child  string
}

// Outside memory service the agent remembers with beside its notes, which a user picks as the profile's memory service in /memory as
// one of icebath's own. Being the agent's memory reads what the user and the agent say in every session of the profile, so the manifest
// grants the kind memory, which the user agrees to as the extension installs:
//
//	grants:
//	  kinds: [memory]
//	  net: [api.mymemory.example]
//	needs: [MYMEMORY_API_KEY]
//
// icebath opens the service as it is picked and before the first call of a process of the extension, and asks it as the sessions of the
// profile go: each turn as it begins, what it recalls for each message, each finished exchange and the recall readied for the next turn,
// what a compaction is about to fold away, the work of each subagent once it ended, the whole session as it closes and as its
// context is compacted, and each change of the agent's notes. A subagent runs without the memory of the session that delegated: nothing
// of its turns reaches the service but its work once it ended. An extension that stops is started again by the next call, which Open
// readies first. A whole extension:
//
//	func init() {
//		extensionsdk.Register(func(host extensionsdk.Host) error {
//			_, err := host.Register(extensionsdk.MemoryProvider{
//				Name: "mymemory", Title: "My Memory", About: "Remembers across sessions in My Memory",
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
	// As the memory service setting names it, in lower case, and what a user calls it
	Name  string
	Title string
	About string
	// Where an account or a key is had
	Site string
	// Variables it needs set before it can remember
	Needs []string
	// Keys of the settings of the extension, as its manifest names them, that the Memory screen shows on the service's page
	Settings []string
	// Tools it gives the model while it is the profile's memory, each handled by its Handler
	Tools []Tool
	// Text of the system prompt about the service and its tools. BuildPrompt makes it for each session as it starts in its place
	Prompt      string
	BuildPrompt func(ctx context.Context) (string, error)
	// Readies what it remembers with, as it is picked and before the first call of a process of the extension. nil for nothing to ready
	Open func(ctx context.Context) error
	// What it recalls for the message the user sent, which the turn's message carries. Empty for nothing. The ask holds the message and
	// the question memory is searched with
	Recall func(ctx context.Context, session string, ask MemoryAsk) (string, error)
	// Told each turn of a session as the turn begins. nil for a service that has no use for it
	Turn func(ctx context.Context, session string, turn MemoryTurn) error
	// Recalls in the background after a turn for the session's next one, which its next Recall hands out at once. nil for none
	Queue func(ctx context.Context, session string, ask MemoryAsk) error
	// Told of the work of a subagent of a session once the subagent ended. nil for a service that has no use for it
	Delegated func(ctx context.Context, session string, delegation MemoryDelegation) error
	// Keeps one finished exchange of a session
	Sync func(ctx context.Context, session string, exchange MemoryExchange) error
	// Keeps what it wants of every message of a session that closed, and of one whose context was compacted
	Ended     func(ctx context.Context, session string, conversation []MemoryExchange) error
	Compacted func(ctx context.Context, session string, conversation []MemoryExchange) error
	// Handed what a compaction of a session is about to fold away, the exchanges of the user and the agent alone, so it keeps what
	// matters of it, answering what the summary is to keep, empty for nothing. With required the user's settings ask for a checkpoint
	// before every compaction, so a failure stops it. Nil for a service that keeps nothing of it
	Checkpoint func(ctx context.Context, session string, conversation []MemoryExchange, required bool) (string, error)
	// What Checkpoint keeps is kept durably whenever it answers, so it answers a user's Require a checkpoint. Else it is asked as best it
	// can, its failure let be
	Checkpoints bool
	// Hears each change the memory tool made to the agent's own notes, which it may mirror
	Wrote func(ctx context.Context, session string, write MemoryWrite) error
	// Lets go of what it holds, its writes done, as the profile picks another service, icebath ends or the extension unloads
	Close func(ctx context.Context) error
}

// Exchanges of a session as the protocol carries them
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
		return nil, fmt.Errorf("memory service %s neither recalls nor keeps anything", name)
	}
	if m.Checkpoints && m.Checkpoint == nil {
		return nil, fmt.Errorf("memory service %s says it keeps checkpoints and has no Checkpoint", name)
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
			return nil, fmt.Errorf("memory service %s has two tools called %s", name, bound.key)
		}
		tools[bound.key] = bound
		spec.Tools = append(spec.Tools, bound.spec.(*protocolv1.Tool))
	}
	// Whether this process readied the service, which every call but a close does first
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
					return nil, errors.New("memory service " + name + " has no tool " + asked.GetTool())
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
