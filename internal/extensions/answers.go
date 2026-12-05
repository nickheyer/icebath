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

	"github.com/nickheyer/icebath/v2/internal/config"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// A request extensions make of icebath that a feature answers, by the type of its message: the host names no feature, and serves each
// request a registrant of this build answers, under the grants of the asking extension's manifest and the bounds of its answer
type Answer struct {
	// Message of the request, whose type names it in the protocol
	Request proto.Message
	// Word of the code naming it in the log and in measures, lower case: ask_user
	Name string
	// Word grants.requests of a manifest names for its code to make the request. Empty for one every extension makes. Answers of one word
	// say the same Noun and Trust, the first registered speaking for them
	Grant string
	// What a user calls the right, plural, as a list of what an extension asks for says it: "questions to you"
	Noun string
	// What an extension granted the request may do, one sentence a user reads where it is installed, on its page and in the audit
	Trust string
	// A strong right, such as putting messages into chats as if a user wrote them: said as such where it is granted, audited as high
	Strong bool
	// It starts work, such as a message the agent answers, a subagent or a call of a model or a tool, which an emergency stop over the
	// extension's profile holds: refused as unavailable, with what the stop says, while one is in force
	Starts bool
	// Time one request gets when the timeout of its message is unset, and the most that timeout may ask: the extension's call limit when
	// Limit is zero, Limit when Most is
	Limit, Most time.Duration
	// Most requests of it one extension makes in a minute, and at once. Zero for no bound
	Often, Together int
	// What the user sets for each extension granted the request, such as the MCP servers it may call: the Key of each is the word under
	// the extension's section Allowed, which Asker.Allowed reads, and its copy is any setting's
	Allow []config.Setting
	// Why the request granted to the extension can't be answered as the profile of the settings is set up, such as an allowed MCP server the
	// profile does not have, a sentence a user reads. Empty when it can. Nil when the request has nothing to say of it
	Lacks func(cfg *config.Config, e *Extension) string
	// Serves one request of the extension, the context ending once the extension stops waiting or the time runs out
	Serve func(ctx context.Context, asker Asker, request proto.Message) (proto.Message, error)
}

// Name of the request in the protocol, the full name of the type of its message
func (a Answer) Type() string { return KindOf(a.Request) }

// Registrant that answers requests extensions make of icebath
type Answerer interface {
	Answers() []Answer
}

// Every request some registrant answers, in the order they were registered
func (r *Registry) Answers() []Answer {
	var out []Answer
	for _, registrant := range r.registrants {
		if answerer, ok := registrant.(Answerer); ok {
			out = append(out, answerer.Answers()...)
		}
	}
	return out
}

// Answer of the request whose message's type has the full name, false when no registrant answers it
func (h *Extensions) answer(name string) (Answer, bool) {
	for _, answer := range h.Answers() {
		if answer.Type() == name {
			return answer, true
		}
	}
	return Answer{}, false
}

// Requests of trust the manifest grants that a registrant of this build answers, the first answer of each word, in the order they were
// registered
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

// What the user sets for the extension through the requests its manifest grants, each setting once, its key under the extension's
// section Allowed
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

// What each request the extension is granted lacks as the profile of the settings is set up, a sentence each, none when nothing does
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

// Extension that asks, as an answer serves it
type Asker struct {
	Extension *Extension
	// Settings of the profile it runs for
	Config *config.Config
	host   *Extensions
	guest  *Guest
}

// Absolute path of a file the extension names, when the grants of its manifest let it read the file and the profile's guard of the tools
// allows that, as its own reads are checked. Refused in words otherwise
func (a Asker) Readable(path string) (string, error) {
	return a.guest.granted(a.Config, path, false)
}

// Name a user knows the extension by
func (a Asker) Title() string { return a.Extension.Title() }

// Refuses a session that is not one of the profile's, so an extension reaches the sessions of the profile it runs for alone
func (a Asker) Owned(ctx context.Context, session string) error {
	return a.host.owned(ctx, a.Config, session)
}

// What the user allows the extension to reach through the setting of the word an answer brings, the items of its list
func (a Asker) Allowed(word string) []string {
	return a.Config.GetStringSlice(extensionsconfig.Allow(a.Extension.Name, word))
}

// Data folder of the extension
func (a Asker) Data() string { return a.Extension.DataDir(a.Config) }

// Registrant that gives what an extension runs in a session the session's own environment, as the agent's own calls run there: its folder
// unless one is named, its approvals and rules asking the user where they would, what it asks shown as the extension's. With no session,
// the folder named under the extension's settings, where nobody is asked, so whatever would be asked is refused. Its second answer lets go
// of what the environment holds once the run ended
type Binder interface {
	Bind(ctx context.Context, asker Asker, session, cwd string) (*tools.Env, func(), error)
}

// Environment of what the extension runs in the session, or in none, with what lets it go once the run ended: as a registrant binds it,
// otherwise the folder named, its data folder for none, under its settings alone, where nothing that would ask goes ahead
func (a Asker) Env(ctx context.Context, session, cwd string) (*tools.Env, func(), error) {
	if binder, ok := capability[Binder](&a.host.Registry); ok {
		return binder.Bind(ctx, a, session, cwd)
	}
	return &tools.Env{Cwd: cmp.Or(cwd, a.Data()), Config: a.Config}, func() {}, nil
}

// First registrant with the ability, those of the registries nested in this one looked at in their place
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

// How a request an extension made ended, as monitoring counts it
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

// Every way a request an extension made ends, as monitoring labels it
var AnswerOutcomes = []string{AnswerServed, AnswerDenied, AnswerUnknown, AnswerLimited, AnswerUnavailable, AnswerTimeout, AnswerCancelled,
	AnswerFailed}

// One request an extension made that a feature answers, as it ended
type Answered struct {
	Profile, Extension string
	// Name of the request, as its answer names it. Empty for one no registrant answers
	Request string
	Outcome string
	Took    time.Duration
}

// What the host keeps of the requests extensions make that features answer: who hears of each that ended, and how often and how many at
// once each extension of each profile asks each request
type requests struct {
	mu   sync.Mutex
	told []func(Answered)
	of   map[paceKey]*pace
	// What an emergency stop over the profile says while it holds the profile's work, false when none does. nil while nothing stops work
	paused func(profile string) (string, bool)
}

// Hands over whether an emergency stop holds the work of a profile and what a user is told of it, so the requests of its extensions that
// start work are refused while it does
func (h *Extensions) Pausing(paused func(profile string) (string, bool)) {
	h.requests.mu.Lock()
	defer h.requests.mu.Unlock()
	h.requests.paused = paused
}

// What the emergency stop over the profile says while it holds its work, false when none does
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

// How one extension asks one request: its starts within the last minute, and those that run
type pace struct {
	starts []time.Time
	held   int
}

// Has fn told of each request an extension made that a feature answers, as it ended, such as for the measures of monitoring
func (h *Extensions) Answering(fn func(Answered)) {
	h.requests.mu.Lock()
	defer h.requests.mu.Unlock()
	h.requests.told = append(h.requests.told, fn)
}

// Tells everyone who hears of requests that one ended
func (r *requests) tell(answered Answered) {
	r.mu.Lock()
	told := slices.Clone(r.told)
	r.mu.Unlock()
	for _, fn := range told {
		fn(answered)
	}
}

// Counts a request starting within the bounds of its answer, giving what counts it ended, or the refusal of one asked more often or more
// at once than the answer takes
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
		return nil, wire.Limited("%s asked for %s %s in the last minute, the most icebath answers, so this one was refused. Ask again in a "+
			"moment.", title, what, strs.Count(len(p.starts), "time"))
	}
	if answer.Together > 0 && p.held >= answer.Together {
		return nil, wire.Limited("%s already has %s %s waiting, which is the limit, so this request was refused. Ask again when an earlier "+
			"request finishes.", title, strs.Number(float64(p.held)), what)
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

// Time the request asks for in the field timeout of its message, a google.protobuf.Duration. Zero when it has none or leaves it unset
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

// Time one request gets: what its timeout asks, at least a second and at most what the answer allows, otherwise the answer's own, otherwise
// the extension's call limit
func (a Answer) limit(asked time.Duration, m *Manifest) time.Duration {
	limit := cmp.Or(a.Limit, time.Duration(m.Limits.CallSeconds)*time.Second, defaultCallSeconds*time.Second)
	if asked <= 0 {
		return limit
	}
	return min(max(asked, time.Second), cmp.Or(a.Most, limit))
}

// Serves a request a feature answers: the answer of its message's type, under the grant and the bounds of the answer, given the time its
// timeout asks. The extension's cancel of it ends the context as for any request. How it ended is told to those who hear of requests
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
		return nil, wire.Unknown("This icebath does not support the request %s. Build %s with this icebath's extensionsdk.", cmp.Or(name, "with no type"),
			e.Name)
	}
	told.Request = answer.Name
	if answer.Grant != "" && !slices.Contains(e.Manifest.Grants.Requests, answer.Grant) {
		told.Outcome = AnswerDenied
		return nil, wire.Denied("%s's manifest does not grant it %s: its grants must name %s under requests, which you agree to as it is "+
			"installed or updated.", e.Title(), cmp.Or(answer.Noun, answer.Name), answer.Grant)
	}
	// What a trial run or an extension of a project may not ask, and what each extension asks of its grants
	if err := g.requesting(answer); err != nil {
		told.Outcome = AnswerDenied
		return nil, err
	}
	if answer.Starts {
		if notice, held := g.host.requests.held(g.profile); held {
			told.Outcome = AnswerUnavailable
			return nil, wire.Unavailable("%s Nothing an extension asks starts work until the stop is lifted.", notice)
		}
	}
	request := answer.Request.ProtoReflect().New().Interface()
	if err := asked.UnmarshalTo(request); err != nil {
		return nil, fmt.Errorf("The request %s is malformed: %w", name, err)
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
	result, err := answer.Serve(bounded, Asker{Extension: e, Config: cfg, host: g.host, guest: g}, request)
	switch {
	case err == nil:
		told.Outcome = AnswerServed
		return result, nil
	case ctx.Err() != nil:
		told.Outcome = AnswerCancelled
		return nil, err
	case errors.Is(bounded.Err(), context.DeadlineExceeded):
		told.Outcome = AnswerTimeout
		return nil, fmt.Errorf("%s of %s took longer than %s, so it was stopped.", answer.Request.ProtoReflect().Descriptor().Name(), e.Title(),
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
