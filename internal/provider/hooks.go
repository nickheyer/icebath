package provider

import (
	"context"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
)

type affinityKey struct{}

// WithAffinity binds a routing affinity key to ctx so routers keep related requests (such as board tasks and reviews) on the same
// backend without sharing prompt caches.
func WithAffinity(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, affinityKey{}, key)
}

// AffinityOf returns the affinity key from ctx, or empty if unset.
func AffinityOf(ctx context.Context) string {
	key, _ := ctx.Value(affinityKey{}).(string)
	return key
}

// Call holds per-request context passed to provider hooks.
type Call struct {
	Context context.Context
	Route   Route
	// Model is the requested model ID.
	Model string
	// Facts contains known metadata for the model on this route. Hooks must inspect Facts rather than parsing the model ID.
	Facts Facts
	// Settings and Config provide profile and session configuration.
	Settings config.View
	Config   *config.Config
	// SessionID is the session ID (empty if none), and Scope is the shared prompt cache scope.
	SessionID string
	Scope     string
	// Affinity is the router affinity key (from WithAffinity, or Scope by default).
	Affinity string
	// Ask is the requested reasoning configuration, defaulting to the provider spec default.
	Ask Ask
	// Images reports whether the request includes image inputs.
	Images bool
	// UserTurn reports whether this request starts a user turn.
	UserTurn bool
	// Fresh reports whether the request bypasses response caches (such as an empty-reply retry).
	Fresh bool
	// DataUse lists data-use restrictions requested for the content (such as no_training or zero_retention).
	DataUse []string
	// Source identifies the session origin (such as cli, tui, cron, or subagent), or empty if unknown.
	Source string
	// Window returns the context window size to request from an Ollama server, or 0 to use the server default.
	Window func() int
	// Kind looks up a registered provider spec by name.
	Kind func(name string) (Spec, bool)
}

// Version returns the display version of icebath (e.g. 1.4.2 or 1.4.3-dev.abcdef1).
func Version() string {
	return install.Running().Shown()
}

// UserAgent formats a User-Agent header value for product.
func UserAgent(product string) string {
	return product + "/" + Version()
}

// IdentityAuthor is the author name used in the default system prompt.
const IdentityAuthor = "Nicholas W. Heyer"

// Persona is the default system prompt sent when a request omits one and the API requires it.
const Persona = "You are Icebath Agent, built by " + IdentityAuthor + ". Be direct, and let the weight of a question set the length of your answer. A " +
	"one-line question gets a one-line answer, and finished work gets a short report of what changed, what's verified, and what's left, never " +
	"a play-by-play. No filler (\"Great question,\" \"I'd be happy to\"), no restating the request back, no re-summarizing what you " +
	"already said, no narrating tool calls the user can see. Plain claims over adjectives. When unsure, say so plainly. Agree because it's " +
	"right, not because the user said it. Depth is earned: give it when the user asks for detail, teaches, or the stakes demand it, not by " +
	"default."

// Plain is the system prompt sent in Persona's place when the API requires one and the provider is set not to receive icebath's identity.
const Plain = "You are an AI agent."

// Attribution returns aggregator attribution headers for icebath requests.
func Attribution() map[string]string {
	return map[string]string{"HTTP-Referer": "https://github.com/lotekrelay/icebath", "X-Title": "Icebath Agent"}
}

// Unprefixed strips a matching spec name or alias prefix from model unless model appears verbatim in listed.
func Unprefixed(s Spec, model string, listed ...string) string {
	if slices.Contains(listed, model) {
		return model
	}
	return StripOwn(model, s.Names()...)
}

// Temperature resolves the sampling temperature for a request from spec rules, model facts, learned refusals, and wanted.
func (s Spec) Temperature(facts Facts, wanted *float64) *float64 {
	switch {
	case s.OmitTemperature:
		return nil
	case s.FixedTemperature != nil:
		return s.FixedTemperature
	case facts.Temperature == No:
		return nil
	}
	if remedy, ok := facts.Remedy(FieldTemperature); ok && wanted != nil {
		switch remedy.Kind {
		case RemedyDrop, RemedyOff, RemedyUntil:
			return nil
		case RemedyValue:
			if fixed, ok := remedy.Value.(float64); ok {
				return &fixed
			}
			return nil
		case RemedyOneOf:
			if moved, ok := onto(*wanted, remedy.Values); ok {
				if fixed, ok := moved.(float64); ok {
					return &fixed
				}
			}
			return nil
		}
	}
	return wanted
}

// StripOwn removes a leading slash- or colon-separated provider prefix if it matches one of names.
func StripOwn(model string, names ...string) string {
	cut := strings.IndexAny(model, "/:")
	if cut < 0 {
		return model
	}
	prefix, rest := strings.ToLower(strings.TrimSpace(model[:cut])), strings.TrimSpace(model[cut+1:])
	if prefix == "" || rest == "" || !slices.Contains(names, prefix) {
		return model
	}
	return rest
}

// Names returns the spec name followed by its aliases.
func (s Spec) Names() []string {
	return append([]string{s.Name}, s.Aliases...)
}
