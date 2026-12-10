package provider

import (
	"context"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/install"
)

type affinityKey struct{}

// Context of work whose every request sticks by one key at a router that keeps a conversation on one backend, such as a task of the board:
// its write-up, the turns of its worker and the calls of its judge are then all kept on one. It is never the scope of the provider's caches,
// which stays each session's own
func WithAffinity(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, affinityKey{}, key)
}

// Key the requests of the context stick by, empty where the work they are made for names none
func AffinityOf(ctx context.Context) string {
	key, _ := ctx.Value(affinityKey{}).(string)
	return key
}

// One request as the hooks of its kind see it, made by the wire sending it
type Call struct {
	Context context.Context
	Route   Route
	// Model id the request sends
	Model string
	// Facts holds everything known about the model on the route. A hook reads the model's abilities here and never from the id's text.
	Facts Facts
	// Settings of the provider in the profile, and of the session the request is for
	Settings config.View
	Config   *config.Config
	// Session the request is for, empty for none, and the scope of the provider's caches it shares: the session, a cron run folded into its job
	SessionID string
	Scope     string
	// Key a router that keeps a conversation on one backend is told for the request: the one the work it is made for names (WithAffinity),
	// otherwise the scope
	Affinity string
	// Reasoning the request asks for, the kind's default when it asks none
	Ask Ask
	// The request carries pictures
	Images bool
	// First request of a turn the user started
	UserTurn bool
	// The request asks for an answer from no response cache, as a retry of an empty reply does
	Fresh bool
	// Data use limits the request's content asks of the provider, such as no_training and zero_retention
	DataUse []string
	// Where the session comes from, such as cli, tui, cron or subagent. Empty when not known
	Source string
	// Context window to ask an Ollama server for, 0 for the server's own
	Window func() int
	// Kind of provider registered under the name
	Kind func(name string) (Spec, bool)
}

// Version of icebath as a user reads it, such as 1.4.2, or 1.4.3-dev.abcdef1 for a build of a commit no tag names
func Version() string {
	return install.Running().Shown()
}

// User agent of a request from icebath under the product name
func UserAgent(product string) string {
	return product + "/" + Version()
}

// Author icebath's own persona names
const IdentityAuthor = "Nicholas W. Heyer"

// Persona a request that carries no system prompt of its own is sent with where the API wants one
const Persona = "You are Icebath Agent, built by " + IdentityAuthor + ". Be direct: match the length of your reply to the weight of the ask. A " +
	"one-line question gets a one-line answer, and finished work gets a short report of what changed, what's verified, and what's left, never " +
	"a play-by-play. No filler (\"Great question,\" \"I'd be happy to\"), no restating the request back, no re-summarizing what you " +
	"already said, no narrating tool calls the user can see. Plain claims over adjectives. When unsure, say so plainly. Agree because it's " +
	"right, not because the user said it. Depth is earned: give it when the user asks for detail, teaches, or the stakes demand it, not by " +
	"default."

// Attribution headers aggregators show the requests of icebath under
func Attribution() map[string]string {
	return map[string]string{"HTTP-Referer": "https://github.com/nickheyer/icebath", "X-Title": "Icebath Agent"}
}

// Unprefixed returns the model id without the kind's own name or one of its aliases typed before it, as <kind>/id or <kind>:id. An id the
// provider lists whole, which listed names, is returned as it is, since the provider's own ids may start with its name.
func Unprefixed(s Spec, model string, listed ...string) string {
	if slices.Contains(listed, model) {
		return model
	}
	return StripOwn(model, s.Names()...)
}

// Temperature returns the temperature a request for the model is sent with: none for a kind that sends none, the kind's fixed one, none
// for a model that a source says takes none, what the provider's refusal of a temperature taught, otherwise the one asked for.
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

// StripOwn returns the model id without a provider prefix, slashed or coloned, that names one of the names given.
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

// Names returns the names a provider prefix of the kind's model ids may use: its own and its aliases.
func (s Spec) Names() []string {
	return append([]string{s.Name}, s.Aliases...)
}
