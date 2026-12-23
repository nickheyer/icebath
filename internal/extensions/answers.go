package extensions

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Answer defines a host request type handled by an icebath feature for extensions, subject to manifest grants and rate/concurrency limits.
type Answer struct {
	// Request message identifying the wire request by its protobuf type.
	Request proto.Message
	// Lowercase identifier used in logs and metrics, such as ask_user.
	Name string
	// Grant token required under manifest grants.requests, or empty if unrestricted. Answers sharing a Grant should share Noun and Trust.
	Grant string
	// Plural user-facing label used in permission lists, such as "questions to you".
	Noun string
	// Single-sentence description of what this grant allows, shown in install reviews, in the extension's details, and in audits.
	Trust string
	// Strong marks high-privilege grants (such as injecting messages as the user) for install warnings and audit severity.
	Strong bool
	// Starts marks requests that initiate work (agent turns, subagents, model or tool calls) and are blocked while the profile is paused.
	Starts bool
	// Default request timeout (falls back to extension call limit if zero) and maximum allowed client-requested timeout (defaults to Limit).
	Limit, Most time.Duration
	// Rate and concurrency caps per extension (requests per minute and in-flight requests); zero means unlimited.
	Often, Together int
	// Per-extension allowlist settings exposed under the extension's Allowed section and read via Asker.Allowed.
	Allow []config.Setting
	// Optional check returning a user-facing reason if the profile configuration cannot satisfy the grant, or nil if no check applies.
	Lacks func(cfg *config.Config, e *Extension) string
	// Handler for a single extension request; ctx is canceled when the extension cancels or the timeout expires.
	Serve func(ctx context.Context, asker Asker, request proto.Message) (proto.Message, error)
}

// Type returns the full protobuf message name for this request.
func (a Answer) Type() string { return KindOf(a.Request) }

// Answerer is implemented by registrants that handle extension requests to icebath.
type Answerer interface {
	Answers() []Answer
}

// Answers returns all registered request handlers in registration order.
func (r *Registry) Answers() []Answer {
	var out []Answer
	for _, registrant := range r.registrants {
		if answerer, ok := registrant.(Answerer); ok {
			out = append(out, answerer.Answers()...)
		}
	}
	return out
}

// answer looks up the handler for the full protobuf message name.
func (h *Extensions) answer(name string) (Answer, bool) {
	for _, answer := range h.Answers() {
		if answer.Type() == name {
			return answer, true
		}
	}
	return Answer{}, false
}

// Granted returns the unique granted Answer handlers declared in m.Grants.Requests, in registration order.
func (h *Extensions) Granted(m *Manifest) []Answer {
	if m == nil {
		return nil
	}
	var out []Answer
	seen := map[string]bool{}
	for _, answer := range h.Answers() {
		if answer.Grant == "" || seen[answer.Grant] || !slices.Contains(m.Grants.Requests, answer.Grant) {
			continue
		}
		seen[answer.Grant] = true
		out = append(out, answer)
	}
	return out
}

// Allowances returns the unique per-extension allowlist settings for the extension's granted requests, keyed under Allowed.
func (h *Extensions) Allowances(e *Extension) []config.Setting {
	if e.Manifest == nil {
		return nil
	}
	var out []config.Setting
	seen := map[string]bool{}
	for _, answer := range h.Answers() {
		if answer.Grant == "" || !slices.Contains(e.Manifest.Grants.Requests, answer.Grant) {
			continue
		}
		for _, setting := range answer.Allow {
			if seen[setting.Key] {
				continue
			}
			seen[setting.Key] = true
			setting.Key = extensionsconfig.Allow(e.Name, setting.Key)
			out = append(out, setting)
		}
	}
	return out
}

// Lacking returns user-facing descriptions of granted requests that cannot be satisfied under cfg.
func (h *Extensions) Lacking(cfg *config.Config, e *Extension) []string {
	if e.Manifest == nil {
		return nil
	}
	var out []string
	for _, answer := range h.Answers() {
		if answer.Lacks == nil || answer.Grant == "" || !slices.Contains(e.Manifest.Grants.Requests, answer.Grant) {
			continue
		}
		if lack := answer.Lacks(cfg, e); lack != "" && !slices.Contains(out, lack) {
			out = append(out, lack)
		}
	}
	return out
}

// Asker provides context about the extension making a host request.
type Asker struct {
	Extension *Extension
	// Profile configuration for the extension.
	Config *config.Config
	host   *Extensions
	guest  *Guest
	// Session the extension's current call serves, or empty for a request from its own background work.
	session string
}

// Readable resolves path if the extension's manifest and profile file guards permit reading it.
func (a Asker) Readable(path string) (string, error) {
	return a.guest.granted(a.Config, path, false)
}

// Title returns the extension's display title.
func (a Asker) Title() string { return a.Extension.Title() }

// Owned returns an error if session does not belong to the asker's profile.
func (a Asker) Owned(ctx context.Context, session string) error {
	return a.host.owned(ctx, a.Config, session)
}

// Allowed returns the user-configured allowlist entries for the named setting under the extension's Allowed section.
func (a Asker) Allowed(word string) []string {
	return a.Config.GetStringSlice(extensionsconfig.Allow(a.Extension.Name, word))
}

// Data returns the extension's data directory path.
func (a Asker) Data() string { return a.Extension.DataDir(a.Config) }

// Binder binds a tool execution environment to a session so extension-initiated tool runs inherit the session's working directory,
// approval gates, and rules. Without a session, it uses the extension directory with unattended approval denials. The returned cleanup
// releases environment resources after the run finishes.
type Binder interface {
	Bind(ctx context.Context, asker Asker, session, cwd string) (*tools.Env, func(), error)
}

// Env returns a tool execution environment for the given session and working directory, plus a cleanup function.
// Falls back to an unattended environment rooted at cwd or the extension data directory if no Binder is registered.
func (a Asker) Env(ctx context.Context, session, cwd string) (*tools.Env, func(), error) {
	if binder, ok := capability[Binder](&a.host.Registry); ok {
		return binder.Bind(ctx, a, session, cwd)
	}
	return &tools.Env{Cwd: cmp.Or(cwd, a.Data()), Config: a.Config}, func() {}, nil
}

// capability returns the first registrant implementing T, searching nested registries depth-first.
func capability[T any](r *Registry) (T, bool) {
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			if found, ok := capability[T](nested); ok {
				return found, true
			}
			continue
		}
		if found, ok := registrant.(T); ok {
			return found, true
		}
	}
	var zero T
	return zero, false
}

// capabilities returns every registrant implementing T, searching nested registries depth-first.
func capabilities[T any](r *Registry) []T {
	var out []T
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			out = append(out, capabilities[T](nested)...)
			continue
		}
		if found, ok := registrant.(T); ok {
			out = append(out, found)
		}
	}
	return out
}

// Request outcome constants reported to monitoring.
const (
	AnswerServed      = "ok"
	AnswerDenied      = "denied"
	AnswerUnknown     = "unknown"
	AnswerLimited     = "limited"
	AnswerUnavailable = "unavailable"
	AnswerTimeout     = "timeout"
	AnswerCancelled   = "cancelled"
	AnswerFailed      = "failed"
)

// AnswerOutcomes lists all monitoring outcome values for extension requests.
var AnswerOutcomes = []string{AnswerServed, AnswerDenied, AnswerUnknown, AnswerLimited, AnswerUnavailable, AnswerTimeout, AnswerCancelled,
	AnswerFailed}

// Answered records the result of a single extension host request.
type Answered struct {
	Profile, Extension string
	// Request name from Answer.Name, or empty if no handler matched.
	Request string
	Outcome string
	Took    time.Duration
}

// requests tracks request listeners, per-extension rate/concurrency limits, and profile pause state.
type requests struct {
	mu   sync.Mutex
	told []func(Answered)
	of   map[paceKey]*pace
	// paused returns the pause notice and whether work-starting requests are blocked for the profile.
	paused func(profile string) (string, bool)
}

// Pausing registers a callback that checks whether a profile is paused and returns the pause notice.
func (h *Extensions) Pausing(paused func(profile string) (string, bool)) {
	h.requests.mu.Lock()
	defer h.requests.mu.Unlock()
	h.requests.paused = paused
}

// held returns the active pause notice for the profile, or false if not paused.
func (r *requests) held(profile string) (string, bool) {
	r.mu.Lock()
	paused := r.paused
	r.mu.Unlock()
	if paused == nil {
		return "", false
	}
	return paused(profile)
}

type paceKey struct{ profile, extension, request string }

// pace tracks request timestamps in the last minute and active concurrent requests.
type pace struct {
	starts []time.Time
	held   int
}

// Answering registers fn to be notified after each extension host request completes.
func (h *Extensions) Answering(fn func(Answered)) {
	h.requests.mu.Lock()
	defer h.requests.mu.Unlock()
	h.requests.told = append(h.requests.told, fn)
}

// tell notifies all registered request listeners that a request completed.
func (r *requests) tell(answered Answered) {
	r.mu.Lock()
	told := slices.Clone(r.told)
	r.mu.Unlock()
	for _, fn := range told {
		fn(answered)
	}
}

// begin enforces per-minute rate and concurrency limits for a request and returns a completion callback.
func (r *requests) begin(key paceKey, answer Answer, title string) (func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.of == nil {
		r.of = map[paceKey]*pace{}
	}
	p := r.of[key]
	if p == nil {
		p = &pace{}
		r.of[key] = p
	}
	now := time.Now()
	p.starts = slices.DeleteFunc(p.starts, func(at time.Time) bool { return now.Sub(at) >= time.Minute })
	what := cmp.Or(answer.Noun, answer.Name)
	if answer.Often > 0 && len(p.starts) >= answer.Often {
		return nil, wire.Limited("%s has already made %s %s requests in the last minute, which is the limit. Try again in a moment.",
			title, strs.Count(len(p.starts), "time"), what)
	}
	if answer.Together > 0 && p.held >= answer.Together {
		return nil, wire.Limited("%s already has %s %s requests in flight, which is the limit. Try again when an earlier request completes.",
			title, strs.Number(float64(p.held)), what)
	}
	p.starts = append(p.starts, now)
	p.held++
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		p.held--
		if p.held <= 0 && len(p.starts) > 0 && time.Since(p.starts[len(p.starts)-1]) >= time.Minute {
			delete(r.of, key)
		}
	}, nil
}

// requested extracts the protobuf timeout duration field from a request message, or returns zero if unset.
func requested(request proto.Message) time.Duration {
	message := request.ProtoReflect()
	field := message.Descriptor().Fields().ByName("timeout")
	if field == nil || field.Kind() != protoreflect.MessageKind || field.IsList() || !message.Has(field) {
		return 0
	}
	asked, ok := message.Get(field).Message().Interface().(*durationpb.Duration)
	if !ok {
		return 0
	}
	return asked.AsDuration()
}

// limit computes the effective request timeout from the client timeout, Answer.Limit/Most, and the manifest call limit.
func (a Answer) limit(asked time.Duration, m *Manifest) time.Duration {
	limit := cmp.Or(a.Limit, time.Duration(m.Limits.CallSeconds)*time.Second, defaultCallSeconds*time.Second)
	if asked <= 0 {
		return limit
	}
	return min(max(asked, time.Second), cmp.Or(a.Most, limit))
}

// answered dispatches a host request from a guest extension, enforcing grants, pause state, rate limits, and timeouts.
func (g *Guest) answered(ctx context.Context, cfg *config.Config, asked *anypb.Any) (proto.Message, error) {
	e := g.extension
	name := string(asked.MessageName())
	told := Answered{Profile: g.profile, Extension: e.Name, Outcome: AnswerFailed}
	began := time.Now()
	defer func() {
		told.Took = time.Since(began)
		g.host.requests.tell(told)
	}()
	answer, ok := g.host.answer(name)
	if !ok {
		told.Outcome = AnswerUnknown
		return nil, wire.Unknown("This icebath build does not support the request %s. Rebuild %s with this version's extensionsdk.", cmp.Or(name, "(missing type)"),
			e.Name)
	}
	told.Request = answer.Name
	if answer.Grant != "" && !slices.Contains(e.Manifest.Grants.Requests, answer.Grant) {
		told.Outcome = AnswerDenied
		return nil, wire.Denied("%s does not have the %s grant. Add %s under grants.requests in its manifest and reinstall or update to approve.",
			e.Title(), cmp.Or(answer.Noun, answer.Name), answer.Grant)
	}
	// Enforce trial-run and project-extension request restrictions.
	if err := g.requesting(answer); err != nil {
		told.Outcome = AnswerDenied
		return nil, err
	}
	if answer.Starts {
		if notice, held := g.host.requests.held(g.profile); held {
			told.Outcome = AnswerUnavailable
			return nil, wire.Unavailable("%s Extension requests that start work are blocked until the pause is lifted.", notice)
		}
	}
	request := answer.Request.ProtoReflect().New().Interface()
	if err := asked.UnmarshalTo(request); err != nil {
		return nil, fmt.Errorf("request %s is malformed: %w", name, err)
	}
	done, err := g.host.requests.begin(paceKey{g.profile, e.Name, answer.Name}, answer, e.Title())
	if err != nil {
		told.Outcome = AnswerLimited
		return nil, err
	}
	defer done()
	limit := answer.limit(requested(request), e.Manifest)
	bounded, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	asker := Asker{Extension: e, Config: cfg, host: g.host, guest: g, session: SessionServed(wire.Cause(ctx))}
	result, err := answer.Serve(bounded, asker, request)
	switch {
	case err == nil:
		told.Outcome = AnswerServed
		return result, nil
	case ctx.Err() != nil:
		told.Outcome = AnswerCancelled
		return nil, err
	case errors.Is(bounded.Err(), context.DeadlineExceeded):
		told.Outcome = AnswerTimeout
		return nil, fmt.Errorf("%s for %s exceeded the %s timeout.", answer.Request.ProtoReflect().Descriptor().Name(), e.Title(),
			strs.Span(limit))
	}
	if coded, ok := errors.AsType[*wire.Error](err); ok {
		switch coded.Code {
		case protocolv1.Code_CODE_DENIED:
			told.Outcome = AnswerDenied
		case protocolv1.Code_CODE_UNKNOWN:
			told.Outcome = AnswerUnknown
		case protocolv1.Code_CODE_LIMITED:
			told.Outcome = AnswerLimited
		case protocolv1.Code_CODE_UNAVAILABLE:
			told.Outcome = AnswerUnavailable
		}
	}
	return nil, err
}
