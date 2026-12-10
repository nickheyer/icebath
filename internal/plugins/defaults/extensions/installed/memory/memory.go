// Memory services the code of the extensions of a profile registers, each picked as the profile's memory service as one of icebath's own
// is. They are listed from the extensions the host made for the profile, so listing starts nothing. A call of one starts its extension
// again when it stopped, and a new process of the extension takes the service up as it is first asked
package memory

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/internal/memory"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	installedtools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/installed/tools"
	"github.com/nickheyer/icebath/v2/internal/tools"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Kind of the memory services of extensions, as a call names it
var kind = extensions.KindOf(&protocolv1.MemoryProvider{})

// Longest a service may take to open, to recall for a message, to keep what it is handed, to build its part of the prompt and to say
// whether a tool of it can run
const (
	openLimit   = 30 * time.Second
	recallLimit = 20 * time.Second
	keepLimit   = 2 * time.Minute
	promptLimit = 5 * time.Second
	checkLimit  = 5 * time.Second
)

// Event of each call of a memory service of an extension
const called = "icebath.extensions.memory.call"

// Calls of a memory service, as the measures name them
var calls = []string{"open", "recall", "sync", "ended", "compacted", "checkpoint", "wrote", "prompt", "tool", "close", "turn", "queue",
	"delegated"}

type services struct {
	host     *extensions.Extensions
	measures *monitoring.Registry
}

func Register(registry *memory.Registry, kinds *extensions.Registry, measures *monitoring.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "memory service", Spec: &protocolv1.MemoryProvider{}, Grant: "memory",
		Trust: "Is the agent's memory: reads what you and the agent say in every session of the profile, and what the agent keeps in " +
			"its notes.", Private: true}}})
	s := services{host: kinds.Host(), measures: measures}
	registry.Register(s)
	measures.Register(s)
}

// No service is fixed, every one comes and goes with its extension
func (services) Kinds() []memory.Kind { return nil }

// Services the extensions the host made for the profile registered, running or stopped, in the order of their extensions' names: a name
// once, and only a name a setting's key can hold
func (s services) Live(profile string) []memory.Kind {
	guests := s.host.Known(profile)
	slices.SortFunc(guests, func(a, b *extensions.Guest) int { return strings.Compare(a.Extension().Name, b.Extension().Name) })
	var out []memory.Kind
	taken := map[string]bool{}
	for _, guest := range guests {
		for _, item := range extensions.Specs[protocolv1.MemoryProvider](guest) {
			name := strings.ToLower(strings.TrimSpace(cmp.Or(item.Spec.GetName(), item.Key)))
			if !config.Named(name) || taken[name] {
				continue
			}
			taken[name] = true
			out = append(out, s.kind(guest.Extension(), profile, item, name))
		}
	}
	return out
}

// The service one registration of an extension brings, as the memory host lists it
func (s services) kind(e *extensions.Extension, profile string, item extensions.Item[*protocolv1.MemoryProvider], name string) memory.Kind {
	spec, title := item.Spec, e.Title()
	out := memory.Kind{Name: name, Title: cmp.Or(spec.GetTitle(), name), About: cmp.Or(spec.GetAbout(), "From the extension "+title),
		Site: spec.GetSite(), Checkpoints: spec.GetCheckpoints()}
	for _, key := range spec.GetSettings() {
		if config.Named(key) {
			out.Settings = append(out.Settings, extensionsconfig.Of(e.Name, key))
		}
	}
	needs := spec.GetNeeds()
	out.Lacks = func(cfg *config.Config) string {
		if variable := extensions.Unset(cfg, needs); variable != "" {
			return fmt.Sprintf("It needs %s set, which the extension %s reads.", variable, title)
		}
		for _, guest := range s.host.Known(profile) {
			if guest.Extension().Name == e.Name {
				if held := guest.Held(); held != nil {
					return fmt.Sprintf("The extension %s stopped too often, so it remembers nothing until you start it again in /extensions: %s",
						title, strs.Lower(strs.Full(held.Error())))
				}
			}
		}
		return ""
	}
	for _, tool := range spec.GetTools() {
		def := installedtools.Definition(tool, tool.GetName())
		if def.Name == "" {
			continue
		}
		def.Extension = e.Name
		if tool.GetCheck() {
			def.Check = func(env *tools.Env) bool {
				if env == nil || env.Config == nil {
					return false
				}
				guest, ok := s.host.Runs(env.Config.Profile(), e.Name)
				var ready protocolv1.Ready
				return ok && guest.Ask(context.Background(), kind, item.Key, &protocolv1.MemoryToolCheck{Tool: def.Name}, &ready, checkLimit) == nil &&
					ready.GetOk()
			}
		}
		out.Tools = append(out.Tools, def)
	}
	// What it says of itself in the prompt is built only while its extension runs, so a prompt built to be looked at starts nothing
	out.Prompt = func(cfg *config.Config) string {
		if !spec.GetPromptBuilt() {
			return spec.GetPrompt()
		}
		guest, ok := s.host.Runs(cfg.Profile(), e.Name)
		if !ok {
			return spec.GetPrompt()
		}
		var built protocolv1.Text
		if err := guest.Ask(context.Background(), kind, item.Key, &protocolv1.MemoryPrompt{}, &built, promptLimit); err != nil {
			s.told("prompt", time.Now(), err)
			return spec.GetPrompt()
		}
		return built.GetText()
	}
	// Opened behind the caller, which holds the memory of every profile while it opens a service: the extension readies what it remembers
	// with meanwhile, and takes the service up itself on the first call of a process that was not told
	out.Open = func(cfg *config.Config) (memory.Service, error) {
		opened := &service{of: s, config: cfg, extension: e.Name, key: item.Key, spec: spec}
		s.host.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), openLimit)
			defer cancel()
			opened.call(ctx, "open", &protocolv1.MemoryOpen{}, nil, openLimit)
		})
		// A service handed what a compaction folds away, durably or as best it can, is a Checkpointer. The kind's Checkpoints says durably
		if spec.GetCheckpoints() || spec.GetPreCompress() {
			return checkpointing{opened}, nil
		}
		return opened, nil
	}
	return out
}

// Memory service of an extension open for one profile. It names its extension rather than holding its code, so every call reaches the
// code that runs now, started again when it stopped or replaced by an update
type service struct {
	of        services
	config    *config.Config
	extension string
	key       string
	// What the registration says the service takes, such as being told of each turn
	spec *protocolv1.MemoryProvider
}

// A service that keeps a checkpoint of a session before the session's context is compacted
type checkpointing struct {
	*service
}

// Asks the extension's service one thing, its extension started when it does not run, and counts how it went
func (s *service) call(ctx context.Context, what string, request, result proto.Message, limit time.Duration) error {
	began := time.Now()
	guest, err := s.of.host.Up(s.config, s.extension)
	if err == nil {
		err = guest.Call(ctx, kind, s.key, request, result, limit)
	}
	s.of.told(what, began, err)
	return err
}

// Exchanges as the protocol carries them
func exchanges(conversation []memory.Exchange) []*protocolv1.MemoryExchange {
	out := make([]*protocolv1.MemoryExchange, len(conversation))
	for i, exchange := range conversation {
		out[i] = &protocolv1.MemoryExchange{User: exchange.User, Assistant: exchange.Assistant}
	}
	return out
}

func (s *service) Recall(ctx context.Context, session string, ask memory.Ask) (string, error) {
	var recalled protocolv1.Text
	err := s.call(ctx, "recall", &protocolv1.MemoryRecall{Session: session, Query: ask.Query, Message: ask.Message}, &recalled, recallLimit)
	return recalled.GetText(), err
}

// Tells the extension a turn of the session begins, when its registration takes turns
func (s *service) Started(ctx context.Context, session string, turn memory.Turn) error {
	if !s.spec.GetTurns() {
		return nil
	}
	return s.call(ctx, "turn", &protocolv1.MemoryTurn{Session: session, Number: int32(turn.Number), Message: turn.Message,
		AuthorId: turn.Author.ID, AuthorName: turn.Author.Name, AuthorBot: turn.Author.Bot, Model: turn.Model, PreviousMessage: turn.Previous}, nil,
		recallLimit)
}

// Has the extension recall in the background for the session's next turn, when its registration queues recalls
func (s *service) Queue(ctx context.Context, session string, ask memory.Ask) error {
	if !s.spec.GetQueues() {
		return nil
	}
	return s.call(ctx, "queue", &protocolv1.MemoryQueue{Session: session, Query: ask.Query, Message: ask.Message}, nil, keepLimit)
}

// Tells the extension of the work of a subagent of the session once it ended, when its registration takes delegations
func (s *service) Delegated(ctx context.Context, session string, delegation memory.Delegation) error {
	if !s.spec.GetDelegations() {
		return nil
	}
	return s.call(ctx, "delegated", &protocolv1.MemoryDelegation{Session: session, Task: delegation.Task, Result: delegation.Result,
		Child: delegation.Child}, nil, keepLimit)
}

func (s *service) Sync(ctx context.Context, session string, turn memory.Exchange) error {
	return s.call(ctx, "sync", &protocolv1.MemorySync{Session: session, Exchange: &protocolv1.MemoryExchange{User: turn.User,
		Assistant: turn.Assistant}}, nil, keepLimit)
}

func (s *service) Ended(ctx context.Context, session string, conversation []memory.Exchange) error {
	return s.call(ctx, "ended", &protocolv1.MemoryEnded{Session: session, Conversation: exchanges(conversation)}, nil, keepLimit)
}

func (s *service) Compacted(ctx context.Context, session string, conversation []memory.Exchange) error {
	return s.call(ctx, "compacted", &protocolv1.MemoryCompacted{Session: session, Conversation: exchanges(conversation)}, nil, keepLimit)
}

func (s *service) Wrote(ctx context.Context, session string, write memory.Write) error {
	return s.call(ctx, "wrote", &protocolv1.MemoryWrote{Session: session, Action: write.Action, Target: write.Target, Content: write.Content},
		nil, keepLimit)
}

// Hands a call of one of its tools to the extension, the failure said as the tool's result
func (s *service) Handle(ctx context.Context, call *tools.Call) string {
	args := &structpb.Struct{}
	if raw := strings.TrimSpace(call.RawArgs); raw != "" && raw != "null" {
		if err := protojson.Unmarshal([]byte(raw), args); err != nil {
			return tools.ErrorResult(fmt.Errorf("arguments are not a JSON object: %w", err))
		}
	}
	cwd := ""
	if call.Env != nil {
		cwd = call.Env.Cwd
	}
	var answer protocolv1.ToolResult
	run := &protocolv1.ToolRun{Args: args, Call: call.ToolCallID, Session: call.SessionID, Cwd: cwd}
	if err := s.call(ctx, "tool", &protocolv1.MemoryToolRun{Tool: call.Name, Run: run}, &answer, 0); err != nil {
		return tools.ErrorResult(err)
	}
	call.Uses(answer.GetDataUse()...)
	return answer.GetText()
}

// Lets the extension close what it holds while its code runs. Code that stopped holds nothing, so it is not started for this
func (s *service) Close() error {
	guest, ok := s.of.host.Runs(s.config.Profile(), s.extension)
	if !ok {
		return nil
	}
	began := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), keepLimit)
	defer cancel()
	err := guest.Ask(ctx, kind, s.key, &protocolv1.MemoryClose{}, nil, keepLimit)
	s.of.told("close", began, err)
	return err
}

func (c checkpointing) Checkpoint(ctx context.Context, session string, conversation []memory.Exchange, required bool) (string, error) {
	var kept protocolv1.Text
	err := c.call(ctx, "checkpoint", &protocolv1.MemoryCheckpoint{Session: session, Conversation: exchanges(conversation), Required: required},
		&kept, keepLimit)
	return kept.GetText(), err
}

// Tells monitoring how one call went
func (s services) told(what string, began time.Time, err error) {
	host := s.measures.Host()
	if host == nil {
		return
	}
	event := monitoring.Event{Name: called, Labels: map[string]string{"call": what, "outcome": "ok"},
		Values: map[string]float64{"duration": time.Since(began).Seconds()}}
	if err != nil {
		event.Labels["outcome"], event.Cause = "failed", monitoring.Classify(err.Error())
	}
	host.Tell(event)
}

func (services) Happenings() []monitoring.Happening {
	return []monitoring.Happening{{Name: called, About: "A call of a memory service an extension brings", Severity: monitoring.Info,
		Labels: []monitoring.Label{{Name: "call", Values: calls}, {Name: "outcome", Values: []string{"ok", "failed"}}},
		Values: []string{"duration"}}}
}

func (services) Metrics() []monitoring.Metric {
	labels := []monitoring.Label{{Name: "call", Values: calls}, {Name: "outcome", Values: []string{"ok", "failed"}}}
	return []monitoring.Metric{
		{Name: "icebath.extensions.memory.calls", About: "Calls of the memory services extensions bring", Unit: "{call}", Kind: monitoring.Counter,
			Labels: labels, From: called},
		{Name: "icebath.extensions.memory.call.duration", About: "How long a call of a memory service an extension brings took", Unit: "s",
			Kind: monitoring.Histogram, Labels: labels, From: called, Value: "duration"},
	}
}
