// Package contexts registers extension-provided context engines and pairs each with icebath's built-in compressor as a fallback.
package contexts

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	contextsconfig "github.com/lotekrelay/icebath/v2/internal/contexts/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	installedtools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/installed/tools"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// kind identifies the ContextEngine extension spec.
var kind = sync.OnceValue(func() string { return extensions.KindOf(&protocolv1.ContextEngine{}) })

// Timeouts for engine queries, prepare calls, slash commands, and compaction heartbeats.
const (
	quick       = 5 * time.Second
	ahead       = 30 * time.Second
	commandWait = 2 * time.Minute
	// alive sets the heartbeat interval sent to the compaction watchdog while an extension compresses.
	alive = 15 * time.Second
)

// Monitoring event names and outcome labels for extension context engine calls.
const (
	called     = "icebath.extensions.engine.call"
	fellBack   = "icebath.extensions.engine.fallback"
	okOutcome  = "ok"
	badOutcome = "failed"
)

// calls lists monitored engine operations.
var calls = []string{"open", "bind", "turn", "observe", "due", "defer", "maintain", "compressible", "compress", "prune", "select", "prepare",
	"finished", "announce", "settled", "timed_out", "compressed", "end", "salvage", "snapshot", "restore", "tool", "command"}

type engines struct {
	host     *extensions.Extensions
	contexts *contexts.Registry
	measures *monitoring.Registry
}

func Register(registry *contexts.Registry, commands *slash.Registry, kinds *extensions.Registry, checks *doctor.Registry,
	measures *monitoring.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "context engine", Spec: &protocolv1.ContextEngine{}, Grant: "context",
		Trust: "Controls model request context, reading and compacting profile sessions."}}})
	e := engines{host: kinds.Host(), contexts: registry, measures: measures}
	registry.Register(e)
	commands.Register(e)
	checks.Register(e)
	measures.Register(e)
}

func (e engines) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "extensions.engine", Title: "Context engine of an extension", Area: doctor.AreaExtensions, Order: 60,
		Run: e.check}}
}

// check verifies that any extension context engine configured in settings is available and running.
func (e engines) check(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	host := e.contexts.Host()
	name := strings.TrimSpace(cfg.GetString(contextsconfig.Engine))
	if host == nil || name == "" {
		return nil, nil
	}
	if _, fixed := host.Kind(name); fixed {
		return nil, nil
	}
	back := func(context.Context) (string, error) {
		return "icebath's built-in compressor manages long sessions", cfg.Set(contextsconfig.Engine, contextsconfig.Compressor)
	}
	for _, o := range e.offered(cfg.Profile()) {
		if o.name != name {
			continue
		}
		title := o.extension.Title()
		for _, guest := range e.host.Known(cfg.Profile()) {
			if guest.Extension().Name != o.extension.Name {
				continue
			}
			if held := guest.Held(); held != nil {
				return []doctor.Finding{{Status: doctor.Fail, Text: "Context engine " + name + " from extension " + title + " stopped; " +
					"falling back to built-in compressor", Detail: doctor.Said(held), Key: "stopped",
					Fix: o.extension.Remedy(cfg),
					Repair: func(context.Context) (string, error) {
						return "Restarted " + title, e.host.Restart(cfg, o.extension.Name)
					}}}, nil
			}
		}
		return []doctor.Finding{{Status: doctor.Good, Text: "Extension " + title + " manages long sessions"}}, nil
	}
	return []doctor.Finding{{Status: doctor.Fail, Text: "No running extension provides context engine " + name + ", so falling back to built-in " +
		"compressor", Key: "missing",
		Fix: "Install or enable the extension that provides it with /extensions, or choose another engine with /settings " +
			contextsconfig.Engine + ".", Repair: back}}, nil
}

// Kinds returns nil because extension context engines are loaded dynamically via Live.
func (engines) Kinds() []contexts.Kind { return nil }

// offer describes a context engine registered by an extension.
type offer struct {
	extension *extensions.Extension
	key       string
	spec      *protocolv1.ContextEngine
	name      string
}

// offered returns context engines from known profile extensions in extension name order.
func (e engines) offered(profile string) []offer {
	guests := e.host.Known(profile)
	slices.SortFunc(guests, func(a, b *extensions.Guest) int { return strings.Compare(a.Extension().Name, b.Extension().Name) })
	var out []offer
	taken := map[string]bool{}
	for _, guest := range guests {
		for _, item := range extensions.Specs[protocolv1.ContextEngine](guest) {
			name := strings.ToLower(strings.TrimSpace(cmp.Or(item.Spec.GetName(), item.Key)))
			if !config.Named(name) || taken[name] {
				continue
			}
			taken[name] = true
			out = append(out, offer{extension: guest.Extension(), key: item.Key, spec: item.Spec, name: name})
		}
	}
	return out
}

func (e engines) Live(profile string) []contexts.Kind {
	var out []contexts.Kind
	for _, o := range e.offered(profile) {
		title := o.extension.Title()
		k := contexts.Kind{Name: o.name, Title: cmp.Or(o.spec.GetTitle(), o.name), About: cmp.Or(o.spec.GetAbout(), "From "+title+" extension")}
		k.New = func() contexts.Engine {
			return &engine{of: e, profile: profile, extension: o.extension.Name, title: title, key: o.key, spec: o.spec, fallback: e.fallback()}
		}
		for _, tool := range o.spec.GetTools() {
			if def := installedtools.Definition(tool, tool.GetName()); def.Name != "" {
				def.Extension = o.extension.Name
				k.Tools = append(k.Tools, def)
			}
		}
		out = append(out, k)
	}
	return out
}

// fallback instantiates icebath's built-in compressor as a fallback engine, or returns nil if unavailable.
func (e engines) fallback() contexts.Engine {
	host := e.contexts.Host()
	if host == nil {
		return nil
	}
	kind, ok := host.Kind(contextsconfig.Compressor)
	if !ok || kind.New == nil {
		return nil
	}
	return kind.New()
}

// engine wraps a session's extension context engine and forwards events to the fallback compressor.
type engine struct {
	of        engines
	profile   string
	extension string
	title     string
	key       string
	spec      *protocolv1.ContextEngine
	// Built-in compressor kept in sync with the extension engine.
	fallback contexts.Engine
	// Serializes opening or rebinding the extension engine.
	opening sync.Mutex
	mu      sync.Mutex
	env     *contexts.Env
	// Extension engine handle (empty until opened) and whether it has the latest env.
	handle string
	bound  bool
	// Latest status reported by the extension engine.
	state  contexts.Status
	stated bool
	// True when the fallback compressor ran the last compression.
	standing bool
	// True when the fallback compressor ran the last prune.
	pruning bool
	// Tracks whether the user was notified of an extension engine failure in this session.
	told bool
}

// config returns the session's config or the profile config before binding.
func (g *engine) config() *config.Config {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.env != nil && g.env.Config != nil {
		return g.env.Config
	}
	return g.of.host.Config(g.profile)
}

// carried converts a contexts.Env to its protobuf representation.
func carried(env *contexts.Env) *protocolv1.EngineEnv {
	if env == nil {
		return &protocolv1.EngineEnv{}
	}
	out := &protocolv1.EngineEnv{Session: env.Session, Provider: env.Route.Provider, Model: env.Route.Model, Window: int32(env.Window),
		Reserve: int32(env.Reserve), Native: env.Native, Ending: env.Ending, StartShare: env.StartShare}
	if env.Location != nil {
		out.Zone = env.Location.String()
	}
	return out
}

// take updates cached status from the extension engine and forwards notices.
func (g *engine) take(state *protocolv1.EngineState) {
	if state == nil {
		return
	}
	g.mu.Lock()
	g.state = contexts.Status{Prompt: int(state.GetPrompt()), Window: int(state.GetWindow()), Threshold: int(state.GetThreshold()),
		Percent: state.GetPercent(), Compressions: int(state.GetCompressions()), Savings: state.GetSavings(), Measured: state.GetMeasured(),
		Blocked: state.GetBlocked(), Awaiting: state.GetAwaiting(),
		After: int(state.GetAfter()), Target: state.GetTarget(), Lines: state.GetLines(),
		LastPrompt: int(state.GetPrompt()), Baseline: int(state.GetAfter()), Floor: int(float64(state.GetThreshold()) * state.GetTarget()),
		Cooldown: state.GetCooldown()}
	g.stated = true
	env := g.env
	g.mu.Unlock()
	if env != nil && env.Notify != nil {
		for _, notice := range state.GetNotices() {
			if notice = strings.TrimSpace(notice); notice != "" {
				env.Notify(notice)
			}
		}
	}
}

// ready opens or rebinds the extension engine if needed and returns its handle.
func (g *engine) ready(ctx context.Context, guest *extensions.Guest) (string, error) {
	g.opening.Lock()
	defer g.opening.Unlock()
	g.mu.Lock()
	handle, bound, env := g.handle, g.bound, g.env
	g.mu.Unlock()
	if handle != "" && bound {
		return handle, nil
	}
	if handle != "" {
		var state protocolv1.EngineState
		err := guest.Call(ctx, kind(), g.key, &protocolv1.EngineBind{Handle: handle, Env: carried(env)}, &state, quick)
		if err == nil {
			g.mu.Lock()
			g.bound = g.handle == handle
			g.mu.Unlock()
			g.take(&state)
			return handle, nil
		}
		if !unknown(err) {
			return "", err
		}
	}
	var opened protocolv1.EngineOpened
	if err := guest.Call(ctx, kind(), g.key, &protocolv1.EngineOpen{Env: carried(env)}, &opened, quick); err != nil {
		return "", err
	}
	if opened.GetHandle() == "" {
		return "", fmt.Errorf("extension %s did not return a context engine handle", g.title)
	}
	g.mu.Lock()
	g.handle, g.bound = opened.GetHandle(), true
	g.mu.Unlock()
	g.take(opened.GetState())
	return opened.GetHandle(), nil
}

// unknown reports whether err is a protocol CODE_UNKNOWN error (e.g., stale handle after restart).
func unknown(err error) bool {
	answered, ok := errors.AsType[*wire.Error](err)
	return ok && answered.Code == protocolv1.Code_CODE_UNKNOWN
}

// ask invokes the extension engine, starting it and reopening stale handles if needed.
func (g *engine) ask(ctx context.Context, what string, made func(handle string) proto.Message, result proto.Message,
	limit time.Duration) error {
	began := time.Now()
	err := g.asked(ctx, made, result, limit)
	g.of.told(called, what, began, err)
	return err
}

func (g *engine) asked(ctx context.Context, made func(handle string) proto.Message, result proto.Message, limit time.Duration) error {
	guest, err := g.of.host.Up(g.config(), g.extension)
	if err != nil {
		return err
	}
	for tries := 0; ; tries++ {
		handle, err := g.ready(ctx, guest)
		if err != nil {
			return err
		}
		err = guest.Call(ctx, kind(), g.key, made(handle), result, limit)
		if err == nil || !unknown(err) || tries > 0 {
			return err
		}
		g.mu.Lock()
		if g.handle == handle {
			g.handle, g.bound = "", false
		}
		g.mu.Unlock()
	}
}

// stoodIn logs and notifies the user once per session when the fallback compressor handles a failed call.
func (g *engine) stoodIn(what string, err error) {
	g.of.told(fellBack, what, time.Now(), err)
	g.mu.Lock()
	told, env := g.told, g.env
	g.told = true
	g.mu.Unlock()
	log.Warn().Str("extension", g.extension).Str("call", what).Err(err).
		Msg("Extension context engine failed, falling back to built-in compressor")
	if told || env == nil || env.Notify == nil {
		return
	}
	env.Notify(fmt.Sprintf("Context engine from extension %s failed: %s Falling back to built-in compressor until the extension recovers.",
		g.title, strs.Full(err.Error())))
}

func (g *engine) Bind(env *contexts.Env) {
	g.mu.Lock()
	g.env, g.bound = env, false
	g.mu.Unlock()
	if g.fallback != nil {
		g.fallback.Bind(env)
	}
}

func (g *engine) Start(env *contexts.Env) {
	g.mu.Lock()
	g.env = env
	g.mu.Unlock()
	if g.fallback != nil {
		g.fallback.Start(env)
	}
}

func (g *engine) Turn(messages []*sessionsv1.Message) {
	if g.fallback != nil {
		g.fallback.Turn(messages)
	}
	var state protocolv1.EngineState
	err := g.ask(context.Background(), "turn", func(handle string) proto.Message {
		return &protocolv1.EngineTurn{Handle: handle, Messages: messages}
	}, &state, quick)
	if err != nil {
		g.stoodIn("turn", err)
		return
	}
	g.take(&state)
}

func (g *engine) Observe(usage *provider.Usage) bool {
	confirmed := false
	if g.fallback != nil {
		confirmed = g.fallback.Observe(usage)
	}
	observe := &protocolv1.EngineObserve{}
	if usage != nil {
		observe.Usage = &protocolv1.EngineUsage{Input: usage.Input, CacheRead: usage.CacheRead, CacheWrite: usage.CacheWrite, Output: usage.Output,
			Reasoning: usage.Reasoning, Tier: usage.Tier}
	}
	var observed protocolv1.EngineObserved
	err := g.ask(context.Background(), "observe", func(handle string) proto.Message {
		observe.Handle = handle
		return observe
	}, &observed, quick)
	if err != nil {
		g.stoodIn("observe", err)
		return confirmed
	}
	g.take(observed.GetState())
	return observed.GetConfirmed()
}

// verdict runs a boolean engine check and falls back to the built-in compressor on failure.
func (g *engine) verdict(ctx context.Context, what string, made func(handle string) proto.Message, fallback func() (bool, string)) (bool,
	string) {
	var verdict protocolv1.EngineVerdict
	if err := g.ask(ctx, what, made, &verdict, quick); err != nil {
		// Context cancellation is not an engine failure.
		if ctx.Err() != nil {
			return false, ""
		}
		g.stoodIn(what, err)
		if fallback == nil {
			return false, ""
		}
		return fallback()
	}
	g.take(verdict.GetState())
	return verdict.GetYes(), verdict.GetWhy()
}

func (g *engine) Due(ctx context.Context, tokens int) (bool, string) {
	due := func(handle string) proto.Message { return &protocolv1.EngineDue{Handle: handle, Tokens: int32(tokens)} }
	return g.verdict(ctx, "due", due, g.backing(func(f contexts.Engine) (bool, string) { return f.Due(ctx, tokens) }))
}

func (g *engine) Defer(tokens int) bool {
	deferred := func(handle string) proto.Message {
		return &protocolv1.EngineDefer{Handle: handle, Tokens: int32(tokens)}
	}
	yes, _ := g.verdict(context.Background(), "defer", deferred, g.backing(func(f contexts.Engine) (bool, string) { return f.Defer(tokens), "" }))
	return yes
}

func (g *engine) Maintain(messages []*sessionsv1.Message) bool {
	if !g.spec.GetMaintains() {
		return false
	}
	yes, _ := g.verdict(context.Background(), "maintain", func(handle string) proto.Message {
		return &protocolv1.EngineMaintain{Handle: handle, Messages: messages}
	}, nil)
	return yes
}

func (g *engine) Compressible(messages []*sessionsv1.Message) bool {
	yes, _ := g.verdict(context.Background(), "compressible", func(handle string) proto.Message {
		return &protocolv1.EngineCompressible{Handle: handle, Messages: messages}
	}, g.backing(func(f contexts.Engine) (bool, string) { return f.Compressible(messages), "" }))
	return yes
}

// backing wraps a fallback engine callback, returning nil if no fallback is configured.
func (g *engine) backing(answer func(f contexts.Engine) (bool, string)) func() (bool, string) {
	if g.fallback == nil {
		return nil
	}
	return func() (bool, string) { return answer(g.fallback) }
}

// compressLimit returns the timeout for a full compaction step.
func compressLimit(cfg *config.Config) time.Duration {
	return cfg.GetDuration(contextsconfig.TotalCeiling)
}

// living periodically invokes env.Progress while a long engine call runs, returning a stop function.
func living(env *contexts.Env) func() {
	if env == nil || env.Progress == nil {
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(alive)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				env.Progress()
			}
		}
	}()
	return func() { close(done) }
}

// result converts a protobuf EngineResult into a contexts.Result, or nil if None is set.
func result(answered *protocolv1.EngineResult) *contexts.Result {
	if answered.GetNone() {
		return nil
	}
	record := answered.GetRecord()
	return &contexts.Result{Messages: answered.GetMessages(), Aborted: answered.GetAborted(), Fallback: answered.GetFallback(),
		Dropped: int(answered.GetDropped()), Skipped: answered.GetSkipped(), Failure: answered.GetFailure(), AuxModel: answered.GetAuxModel(),
		AuxFailure: answered.GetAuxFailure(), Pruned: int(answered.GetPruned()), Cooldown: answered.GetCooldown(),
		Record: contexts.Record{Attempt: record.GetAttempt(), Trigger: record.GetTrigger(), Method: record.GetMethod(), Failure: record.GetFailure(),
			Window: int(record.GetWindow()), Threshold: int(record.GetThreshold()), Before: int(record.GetBefore()), After: int(record.GetAfter()),
			Middle: int(record.GetMiddle()), Head: int(record.GetHead()), Tail: int(record.GetTail()), Messages: int(record.GetMessages()),
			Left: int(record.GetLeft()), Prepared: record.GetPrepared(), AuxModel: record.GetAuxModel(), AuxProvider: record.GetAuxProvider(),
			MainProvider: record.GetMainProvider(), MainModel: record.GetMainModel(), Estimated: int(record.GetEstimated()),
			Overflow: record.GetOverflow(), Skips: int(record.GetSkips()), Dropped: int(record.GetDropped()), Reasoning: int(record.GetReasoning()),
			Focus: record.GetFocus(), Fallback: record.GetFallback(), AuxPrompt: int(record.GetAuxPrompt()), AuxReserve: int(record.GetAuxReserve()),
			AuxWindow: int(record.GetAuxWindow()), FitMargin: int(record.GetFitMargin()), AuxCall: record.GetAuxCall().AsDuration(),
			PromptBuild: record.GetPromptBuild().AsDuration(), FirstProgress: record.GetFirstProgress().AsDuration(),
			Generation: record.GetGeneration().AsDuration(), QueueWait: record.GetQueueWait().AsDuration(), Commit: record.GetCommit().AsDuration(),
			Input: int(record.GetInput()), Sampled: int(record.GetSampled()), Omitted: int(record.GetOmitted()), Records: int(record.GetRecords()),
			SampledRecords: int(record.GetSampledRecords()), Elided: int(record.GetElided())}}
}

// kept fills in given messages if out returned an empty message slice.
func kept(out *contexts.Result, given []*sessionsv1.Message) *contexts.Result {
	if out != nil && len(out.Messages) == 0 {
		out.Messages = given
	}
	return out
}

func (g *engine) Compress(ctx context.Context, env *contexts.Env, request *contexts.Request) (*contexts.Result, error) {
	limit := compressLimit(g.config())
	stop := living(env)
	var answered protocolv1.EngineResult
	err := g.ask(ctx, "compress", func(handle string) proto.Message {
		return &protocolv1.EngineCompress{Handle: handle, Env: carried(env), Request: &protocolv1.EngineRequest{Messages: request.Messages,
			Tokens: int32(request.Tokens), Focus: request.Focus, Force: request.Force, Bypass: request.Bypass, Aggressive: request.Aggressive,
			Memory: request.Memory, Entry: request.Entry, Deterministic: request.Deterministic}}
	}, &answered, limit)
	stop()
	// Ignore aborted compactions without altering state or notifying.
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err == nil {
		g.mu.Lock()
		g.standing = false
		g.mu.Unlock()
		g.take(answered.GetState())
		out := kept(result(&answered), request.Messages)
		if out == nil {
			out = &contexts.Result{Messages: request.Messages, Skipped: true}
		}
		return out, nil
	}
	if g.fallback == nil {
		return nil, err
	}
	g.stoodIn("compress", err)
	g.mu.Lock()
	g.standing = true
	g.mu.Unlock()
	return g.fallback.Compress(ctx, env, request)
}

// Prune trims old tool results via the extension engine or fallback, preserving the active turn.
func (g *engine) Prune(ctx context.Context, env *contexts.Env, messages []*sessionsv1.Message, tokens int, how contexts.Pruning) (
	[]*sessionsv1.Message, int, map[string]any) {
	g.mu.Lock()
	g.pruning = false
	g.mu.Unlock()
	if !g.spec.GetPrunes() {
		return messages, 0, nil
	}
	var pruned protocolv1.EnginePruned
	err := g.ask(ctx, "prune", func(handle string) proto.Message {
		return &protocolv1.EnginePrune{Handle: handle, Env: carried(env), Messages: messages, Tokens: int32(tokens), Cold: how.Cold,
			TurnStart: int32(how.TurnStart)}
	}, &pruned, quick)
	if err != nil {
		// Context cancellation is not an engine failure.
		if ctx.Err() != nil {
			return messages, 0, nil
		}
		g.stoodIn("prune", err)
		if g.fallback == nil {
			return messages, 0, nil
		}
		out, count, patch := g.fallback.Prune(ctx, env, messages, tokens, how)
		g.mu.Lock()
		g.pruning = count > 0
		g.mu.Unlock()
		return out, count, patch
	}
	g.take(pruned.GetState())
	if pruned.GetPruned() == 0 {
		return messages, 0, nil
	}
	out, restored, known := how.Running(messages, pruned.GetMessages())
	if count := int(pruned.GetPruned()) - restored; known && count > 0 {
		return out, count, nil
	}
	return messages, 0, nil
}

// Pruned notifies the fallback compressor when it performed the fallback prune.
func (g *engine) Pruned(stored, kept bool) {
	g.mu.Lock()
	pruning := g.pruning
	g.pruning = false
	g.mu.Unlock()
	if pruning && g.fallback != nil {
		g.fallback.Pruned(stored, kept)
	}
}

func (g *engine) Select(request, conversation []*sessionsv1.Message, incoming *sessionsv1.Message, budget int) []*sessionsv1.Message {
	if !g.spec.GetSelects() {
		return nil
	}
	var selected protocolv1.EngineSelected
	err := g.ask(context.Background(), "select", func(handle string) proto.Message {
		return &protocolv1.EngineSelect{Handle: handle, Request: request, Conversation: conversation, Incoming: incoming, Budget: int32(budget)}
	}, &selected, quick)
	if err != nil {
		g.stoodIn("select", err)
		return nil
	}
	g.take(selected.GetState())
	if selected.GetKeep() {
		return nil
	}
	return selected.GetMessages()
}

func (g *engine) Prepare(ctx context.Context, env *contexts.Env, messages []*sessionsv1.Message, origin string) {
	if !g.spec.GetPrepares() {
		return
	}
	var state protocolv1.EngineState
	err := g.ask(ctx, "prepare", func(handle string) proto.Message {
		return &protocolv1.EnginePrepare{Handle: handle, Env: carried(env), Messages: messages, Origin: origin}
	}, &state, ahead)
	if err != nil {
		g.stoodIn("prepare", err)
		return
	}
	g.take(&state)
}

func (g *engine) Finished(ctx context.Context, env *contexts.Env, messages []*sessionsv1.Message) (*contexts.Result, error) {
	if !g.spec.GetFinishes() {
		return nil, nil
	}
	stop := living(env)
	var answered protocolv1.EngineResult
	err := g.ask(ctx, "finished", func(handle string) proto.Message {
		return &protocolv1.EngineFinished{Handle: handle, Env: carried(env), Messages: messages}
	}, &answered, compressLimit(g.config()))
	stop()
	// Context cancellation is not an engine failure.
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		g.stoodIn("finished", err)
		return nil, nil
	}
	g.take(answered.GetState())
	return kept(result(&answered), messages), nil
}

func (g *engine) Announce(phase, text string) string {
	var announced protocolv1.Text
	err := g.ask(context.Background(), "announce", func(handle string) proto.Message {
		return &protocolv1.EngineAnnounce{Handle: handle, Phase: phase, Text: text}
	}, &announced, quick)
	if err != nil {
		return text
	}
	return announced.GetText()
}

// heard routes post-compaction notifications to the fallback compressor when it handled the compaction, otherwise to the extension.
func (g *engine) heard(what string, made func(handle string) proto.Message, fallback func(f contexts.Engine)) {
	g.mu.Lock()
	standing := g.standing
	g.mu.Unlock()
	if standing && g.fallback != nil {
		fallback(g.fallback)
		return
	}
	g.tell(what, made)
}

// tell sends a notification to the extension engine.
func (g *engine) tell(what string, made func(handle string) proto.Message) {
	var state protocolv1.EngineState
	if err := g.ask(context.Background(), what, made, &state, quick); err != nil {
		g.stoodIn(what, err)
		return
	}
	g.take(&state)
}

// Settled notifies the appropriate engine(s) when a turn rewrite or compaction completes.
func (g *engine) Settled(outcome contexts.Outcome) {
	made := func(handle string) proto.Message {
		return &protocolv1.EngineSettled{Handle: handle, Outcome: &protocolv1.EngineOutcome{Stored: outcome.Stored, Refused: outcome.Refused,
			Unchanged: outcome.Unchanged, Failure: outcome.Failure, Tokens: int32(outcome.Size.Tokens), Stale: outcome.Stale,
			Finished: outcome.Finished, Elsewhere: outcome.Elsewhere}}
	}
	switch {
	case outcome.Finished:
		g.tell("settled", made)
		// Sync the fallback compressor when the extension stored a turn-end rewrite.
		if outcome.Stored && g.fallback != nil {
			g.fallback.Settled(contexts.Outcome{Stored: true, Size: outcome.Size, Elsewhere: true})
		}
	case outcome.Elsewhere:
		if g.fallback != nil {
			g.fallback.Settled(outcome)
		}
		g.tell("settled", made)
	default:
		g.mu.Lock()
		standing := g.standing
		g.mu.Unlock()
		g.heard("settled", made, func(f contexts.Engine) { f.Settled(outcome) })
		// Notify the fallback compressor that another engine replaced its summary.
		if !standing && outcome.Stored && g.fallback != nil {
			g.fallback.Settled(contexts.Outcome{Stored: true, Size: outcome.Size, Elsewhere: true})
		}
	}
}

func (g *engine) TimedOut(failure, kind string, idle time.Duration) {
	g.heard("timed_out", func(handle string) proto.Message {
		return &protocolv1.EngineTimedOut{Handle: handle, Failure: failure, Kind: kind, Idle: durationpb.New(idle)}
	}, func(f contexts.Engine) { f.TimedOut(failure, kind, idle) })
}

func (g *engine) Compressed(previous, next string) {
	if g.fallback != nil {
		g.fallback.Compressed(previous, next)
	}
	var state protocolv1.EngineState
	err := g.ask(context.Background(), "compressed", func(handle string) proto.Message {
		return &protocolv1.EngineCompressed{Handle: handle, Previous: previous, Next: next}
	}, &state, quick)
	if err != nil {
		g.stoodIn("compressed", err)
		return
	}
	g.take(&state)
}

// End closes the extension engine if the extension is currently running.
func (g *engine) End(messages []*sessionsv1.Message) {
	if g.fallback != nil {
		g.fallback.End(messages)
	}
	g.mu.Lock()
	handle := g.handle
	g.handle, g.bound = "", false
	g.mu.Unlock()
	guest, ok := g.of.host.Runs(g.profile, g.extension)
	if handle == "" || !ok {
		return
	}
	began := time.Now()
	err := guest.Ask(context.Background(), kind(), g.key, &protocolv1.EngineEnd{Handle: handle, Messages: messages}, nil, quick)
	g.of.told(called, "end", began, err)
}

// Status returns the latest extension engine status, or the fallback status when standing in.
func (g *engine) Status() contexts.Status {
	g.mu.Lock()
	state, stated, standing := g.state, g.stated, g.standing
	g.mu.Unlock()
	if (!stated || standing) && g.fallback != nil {
		return g.fallback.Status()
	}
	return state
}

// Salvage trims an oversized compaction using whichever engine produced it.
func (g *engine) Salvage(original, candidate []*sessionsv1.Message, budget int) []*sessionsv1.Message {
	g.mu.Lock()
	standing := g.standing
	g.mu.Unlock()
	if standing {
		if salvager, ok := g.fallback.(contexts.Salvager); ok {
			return salvager.Salvage(original, candidate, budget)
		}
		return nil
	}
	if !g.spec.GetSalvages() {
		return nil
	}
	var selected protocolv1.EngineSelected
	err := g.ask(context.Background(), "salvage", func(handle string) proto.Message {
		return &protocolv1.EngineSalvage{Handle: handle, Original: original, Candidate: candidate, Budget: int32(budget)}
	}, &selected, quick)
	if err != nil || selected.GetKeep() {
		return nil
	}
	g.take(selected.GetState())
	return selected.GetMessages()
}

// Snapshot captures rollback hooks for both the fallback and extension engines.
func (g *engine) Snapshot() func() {
	var restores []func()
	if snapshotter, ok := g.fallback.(contexts.Snapshotter); ok {
		if restore := snapshotter.Snapshot(); restore != nil {
			restores = append(restores, restore)
		}
	}
	if g.spec.GetSnapshots() {
		var taken protocolv1.EngineSnapshotted
		err := g.ask(context.Background(), "snapshot", func(handle string) proto.Message { return &protocolv1.EngineSnapshot{Handle: handle} },
			&taken, quick)
		if err == nil && taken.GetSnapshot() != "" {
			snapshot := taken.GetSnapshot()
			restores = append(restores, func() {
				var state protocolv1.EngineState
				if err := g.ask(context.Background(), "restore", func(handle string) proto.Message {
					return &protocolv1.EngineRestore{Handle: handle, Snapshot: snapshot}
				}, &state, quick); err == nil {
					g.take(&state)
				}
			})
		}
	}
	return func() {
		for _, restore := range restores {
			restore()
		}
	}
}

// Handle dispatches a tool call to the session's extension engine.
func (g *engine) Handle(ctx context.Context, call *tools.Call) string {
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
	run := &protocolv1.ToolRun{Args: args, Call: call.ToolCallID, Session: call.SessionID, Cwd: cwd}
	var answer protocolv1.ToolResult
	err := g.ask(ctx, "tool", func(handle string) proto.Message {
		return &protocolv1.EngineToolRun{Handle: handle, Tool: call.Name, Run: run}
	}, &answer, 0)
	if err != nil {
		return tools.ErrorResult(err)
	}
	call.Uses(answer.GetDataUse()...)
	return answer.GetText()
}

// Commands returns slash commands provided by the currently selected extension context engine.
func (e engines) Commands(cfg *config.Config) []slash.Command {
	host := e.contexts.Host()
	if host == nil {
		return nil
	}
	selected, _ := host.Selected(cfg)
	var out []slash.Command
	for _, o := range e.offered(cfg.Profile()) {
		if o.name != selected.Name {
			continue
		}
		for _, command := range o.spec.GetCommands() {
			out = append(out, e.command(cfg, o, command))
		}
	}
	return out
}

// command builds a slash.Command backed by an extension context engine.
func (e engines) command(listed *config.Config, o offer, command *protocolv1.Command) slash.Command {
	name := strings.TrimPrefix(strings.TrimSpace(command.GetName()), "/")
	return slash.Command{Name: name, Aliases: command.GetAliases(), Usage: command.GetUsage(),
		Help: cmp.Or(command.GetHelp(), "Run a command on "+o.extension.Title()+" context engine"), Extra: true,
		Run: func(ctx context.Context, call *slash.Call) (string, error) {
			cfg := call.Config
			if cfg == nil {
				cfg = listed
			}
			began := time.Now()
			guest, err := e.host.Up(cfg, o.extension.Name)
			var text protocolv1.Text
			if err == nil {
				err = guest.Call(ctx, kind(), o.key, &protocolv1.EngineCommand{Command: name, Argument: call.Argument, Session: call.SessionID,
					Cwd: call.Cwd}, &text, commandWait)
			}
			e.told(called, "command", began, err)
			return text.GetText(), err
		}}
}

// told records monitoring events for extension context engine calls.
func (e engines) told(name, what string, began time.Time, err error) {
	host := e.measures.Host()
	if host == nil {
		return
	}
	event := monitoring.Event{Name: name, Labels: map[string]string{"call": what, "outcome": okOutcome},
		Values: map[string]float64{"duration": time.Since(began).Seconds()}}
	if err != nil {
		event.Labels["outcome"], event.Cause = badOutcome, monitoring.Classify(err.Error())
	}
	host.Tell(event)
}

func (engines) Happenings() []monitoring.Happening {
	labels := []monitoring.Label{{Name: "call", Values: calls}, {Name: "outcome", Values: []string{okOutcome, badOutcome}}}
	return []monitoring.Happening{
		{Name: called, About: "Extension context engine call completed", Severity: monitoring.Info, Labels: labels,
			Values: []string{"duration"}},
		{Name: fellBack, About: "Built-in compressor handled fallback for extension context engine", Severity: monitoring.Warning,
			Labels: labels},
	}
}

func (engines) Metrics() []monitoring.Metric {
	labels := []monitoring.Label{{Name: "call", Values: calls}, {Name: "outcome", Values: []string{okOutcome, badOutcome}}}
	return []monitoring.Metric{
		{Name: "icebath.extensions.engine.calls", About: "Calls to extension context engines", Unit: "{call}", Kind: monitoring.Counter,
			Labels: labels, From: called},
		{Name: "icebath.extensions.engine.call.duration", About: "Duration of extension context engine calls", Unit: "s",
			Kind: monitoring.Histogram, Labels: labels, From: called, Value: "duration"},
		{Name: "icebath.extensions.engine.fallbacks", About: "Fallback answers from built-in compressor for extension context engines",
			Unit: "{answer}", Kind: monitoring.Counter, Labels: labels, From: fellBack},
	}
}
