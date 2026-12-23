// Package memory registers memory services provided by profile extensions.
package memory

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/internal/memory"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	installedtools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/installed/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// kind identifies the MemoryProvider extension spec.
var kind = sync.OnceValue(func() string { return extensions.KindOf(&protocolv1.MemoryProvider{}) })

// Call timeouts for opening, recalling, syncing, prompt building, and tool checks.
const (
	openLimit   = 30 * time.Second
	recallLimit = 20 * time.Second
	keepLimit   = 2 * time.Minute
	promptLimit = 5 * time.Second
	checkLimit  = 5 * time.Second
)

// called is the monitoring event name for extension memory service calls.
const called = "icebath.extensions.memory.call"

// calls lists monitored memory service operations.
var calls = []string{"open", "recall", "sync", "ended", "compacted", "checkpoint", "wrote", "prompt", "tool", "close", "turn", "queue",
	"delegated"}

type services struct {
	host     *extensions.Extensions
	measures *monitoring.Registry
}

// Offers lists the memory services the profile could use but cannot yet: those of installed extensions that are turned off, so choosing
// one by name says how to turn it back on, then catalog memory extensions this computer can run that the profile has not installed, so
// choosing one says how to install it. It reads the cached catalog, so it adds no network wait while the cache is fresh.
func (s services) Offers(ctx context.Context, cfg *config.Config) []memory.Offer {
	var out []memory.Offer
	listed := map[string]bool{}
	for _, e := range s.host.Installed(cfg) {
		if e.On || e.Manifest == nil || !slices.Contains(e.Manifest.Grants.Kinds, grant) {
			continue
		}
		listed[e.Name] = true
		for _, name := range s.served(cfg.Profile(), e) {
			out = append(out, memory.Offer{Name: name, Title: e.Title(), Off: true, Install: "/extensions on " + e.Name})
		}
	}
	entries, _, _ := s.host.Offered(ctx, cfg, false)
	for _, entry := range entries {
		if entry.Category != "memory" || !entry.Runs() || listed[entry.Name] || s.host.Has(cfg, entry.Name) {
			continue
		}
		out = append(out, memory.Offer{Name: entry.Name, Title: cmp.Or(entry.Title, entry.Name), Install: "/extensions install " + entry.Name})
	}
	return out
}

// served returns the names /memory setup takes for the memory services a turned-off extension e provides: the names it registered when it
// last ran in this process, as Live derives them, or its own name when it has not run since icebath started.
func (s services) served(profile string, e *extensions.Extension) []string {
	var names []string
	for _, guest := range s.host.Known(profile) {
		if guest.Extension().Name != e.Name {
			continue
		}
		for _, item := range extensions.Specs[protocolv1.MemoryProvider](guest) {
			name := strings.ToLower(strings.TrimSpace(cmp.Or(item.Spec.GetName(), item.Key)))
			if config.Named(name) && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	if len(names) == 0 {
		names = []string{e.Name}
	}
	return names
}

// grant is the capability grant an extension lists to provide a memory service.
const grant = "memory"

func Register(registry *memory.Registry, kinds *extensions.Registry, measures *monitoring.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "memory service", Spec: &protocolv1.MemoryProvider{}, Grant: grant,
		Trust: "Acts as agent memory, reading all profile session messages and agent notes.", Private: true}}})
	s := services{host: kinds.Host(), measures: measures}
	registry.Register(s)
	measures.Register(s)
}

// Kinds returns nil because extension memory services are loaded dynamically via Live.
func (services) Kinds() []memory.Kind { return nil }

// Live returns memory services from profile extensions in extension name order.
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

// kind builds a memory.Kind from an extension MemoryProvider spec.
func (s services) kind(e *extensions.Extension, profile string, item extensions.Item[*protocolv1.MemoryProvider], name string) memory.Kind {
	spec, title := item.Spec, e.Title()
	out := memory.Kind{Name: name, Title: cmp.Or(spec.GetTitle(), name), About: cmp.Or(spec.GetAbout(), "From "+title+" extension"),
		Site: spec.GetSite(), Checkpoints: spec.GetCheckpoints()}
	for _, key := range spec.GetSettings() {
		if config.Named(key) {
			out.Settings = append(out.Settings, extensionsconfig.Of(e.Name, key))
		}
	}
	needs := spec.GetNeeds()
	out.Lacks = func(cfg *config.Config) string {
		if variable := extensions.Unset(cfg, needs); variable != "" {
			return fmt.Sprintf("Requires %s to be set for extension %s.", variable, title)
		}
		for _, guest := range s.host.Known(profile) {
			if guest.Extension().Name == e.Name {
				if held := guest.Held(); held != nil {
					return fmt.Sprintf("Extension %s crashed too often and is disabled until restarted with /extensions restart %s: %s",
						title, e.Name, strs.Lower(strs.Full(held.Error())))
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
				return ok && guest.Ask(context.Background(), kind(), item.Key, &protocolv1.MemoryToolCheck{Tool: def.Name}, &ready, checkLimit) == nil &&
					ready.GetOk()
			}
		}
		out.Tools = append(out.Tools, def)
	}
	// Build dynamic prompt sections only when the extension is already running.
	out.Prompt = func(cfg *config.Config) string {
		if !spec.GetPromptBuilt() {
			return spec.GetPrompt()
		}
		guest, ok := s.host.Runs(cfg.Profile(), e.Name)
		if !ok {
			return spec.GetPrompt()
		}
		var built protocolv1.Text
		if err := guest.Ask(context.Background(), kind(), item.Key, &protocolv1.MemoryPrompt{}, &built, promptLimit); err != nil {
			s.told("prompt", time.Now(), err)
			return spec.GetPrompt()
		}
		return built.GetText()
	}
	// Open asynchronously so profile initialization does not block. The extension handles lazy init on first call.
	out.Open = func(cfg *config.Config) (memory.Service, error) {
		opened := &service{of: s, config: cfg, extension: e.Name, key: item.Key, spec: spec}
		s.host.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), openLimit)
			defer cancel()
			opened.call(ctx, "open", &protocolv1.MemoryOpen{}, nil, openLimit)
		})
		// Wrap services that accept pre-compression checkpoints as Checkpointers.
		if spec.GetCheckpoints() || spec.GetPreCompress() {
			return checkpointing{opened}, nil
		}
		return opened, nil
	}
	return out
}

// service proxies memory operations to a profile extension by name.
type service struct {
	of        services
	config    *config.Config
	extension string
	key       string
	// Capabilities declared by the extension spec.
	spec *protocolv1.MemoryProvider
}

// checkpointing wraps service to implement memory.Checkpointer.
type checkpointing struct {
	*service
}

// call invokes the extension memory service, starting it if needed, and records metrics.
func (s *service) call(ctx context.Context, what string, request, result proto.Message, limit time.Duration) error {
	began := time.Now()
	guest, err := s.of.host.Up(s.config, s.extension)
	if err == nil {
		err = guest.Call(ctx, kind(), s.key, request, result, limit)
	}
	s.of.told(what, began, err)
	return err
}

// exchanges converts memory.Exchange slices to protobuf.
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

// Started notifies the extension at turn start if declared.
func (s *service) Started(ctx context.Context, session string, turn memory.Turn) error {
	if !s.spec.GetTurns() {
		return nil
	}
	return s.call(ctx, "turn", &protocolv1.MemoryTurn{Session: session, Number: int32(turn.Number), Message: turn.Message,
		AuthorId: turn.Author.ID, AuthorName: turn.Author.Name, AuthorBot: turn.Author.Bot, Model: turn.Model, PreviousMessage: turn.Previous}, nil,
		recallLimit)
}

// Queue schedules background recall for the next turn if declared.
func (s *service) Queue(ctx context.Context, session string, ask memory.Ask) error {
	if !s.spec.GetQueues() {
		return nil
	}
	return s.call(ctx, "queue", &protocolv1.MemoryQueue{Session: session, Query: ask.Query, Message: ask.Message}, nil, keepLimit)
}

// Delegated notifies the extension of completed subagent work if declared.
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

// Handle dispatches a memory tool call to the extension.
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

// Close closes the memory service if the extension is currently running.
func (s *service) Close() error {
	guest, ok := s.of.host.Runs(s.config.Profile(), s.extension)
	if !ok {
		return nil
	}
	began := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), keepLimit)
	defer cancel()
	err := guest.Ask(ctx, kind(), s.key, &protocolv1.MemoryClose{}, nil, keepLimit)
	s.of.told("close", began, err)
	return err
}

func (c checkpointing) Checkpoint(ctx context.Context, session string, conversation []memory.Exchange, required bool) (string, error) {
	var kept protocolv1.Text
	err := c.call(ctx, "checkpoint", &protocolv1.MemoryCheckpoint{Session: session, Conversation: exchanges(conversation), Required: required},
		&kept, keepLimit)
	return kept.GetText(), err
}

// told emits monitoring events for extension memory service calls.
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
	return []monitoring.Happening{{Name: called, About: "Extension memory service call completed", Severity: monitoring.Info,
		Labels: []monitoring.Label{{Name: "call", Values: calls}, {Name: "outcome", Values: []string{"ok", "failed"}}},
		Values: []string{"duration"}}}
}

func (services) Metrics() []monitoring.Metric {
	labels := []monitoring.Label{{Name: "call", Values: calls}, {Name: "outcome", Values: []string{"ok", "failed"}}}
	return []monitoring.Metric{
		{Name: "icebath.extensions.memory.calls", About: "Calls to extension memory services", Unit: "{call}", Kind: monitoring.Counter,
			Labels: labels, From: called},
		{Name: "icebath.extensions.memory.call.duration", About: "Duration of extension memory service calls", Unit: "s",
			Kind: monitoring.Histogram, Labels: labels, From: called, Value: "duration"},
	}
}
