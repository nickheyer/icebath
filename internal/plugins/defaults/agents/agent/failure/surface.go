package failure

import (
	"errors"
	"io"
	"regexp"
	"strings"
	"syscall"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/transport"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Where a failure happened, the part of the way to a model a client draws its card for
const (
	// The provider refused the request or failed it
	LayerProvider = "provider"
	// The network on the way to a server whose address the user gave
	LayerEndpoint = "endpoint"
	// The stream of the reply dropped while it came
	LayerStreaming = "streaming"
	// The provider did not accept the account's credential
	LayerAuth = "auth"
	// The account is out of credit or usage
	LayerBilling = "billing"
	// icebath itself failed
	LayerGateway = "gateway"
	// The disk that holds the sessions is full
	LayerDisk = "disk"
)

// How a client fixes a refused credential: signing in again, or a new key
const (
	authSignIn = string(provider.AuthOAuth)
	authKey    = string(provider.AuthAPIKey)
)

// Codes a surface carries that are neither a reason nor a Code: a full disk, a stream that dropped with no reason given, and a provider
// the profile no longer has
const (
	codeDiskFull        = "disk_full"
	codeStreamDrop      = "stream_drop"
	codeInvalidProvider = "invalid_provider"
)

// Surface is why a turn failed, for a client to draw its card and offer the fix
type Surface struct {
	Layer, Code string
	Retryable   bool
	// Provider of the profile by its name there and as a user knows it, and the model
	Provider, Title, Model string
	// For the auth layer: oauth for a sign-in, api_key for a key, and the variable the key is read from
	Auth, KeyEnv string
	// When the provider takes requests again, zero when it named no time
	Resets time.Time
	// Words for the card in place of the client's own
	Message string
}

// The layer of each code and reason that has one of its own: a code that is no provider's verdict is icebath's, so a client offers no
// other provider for it, and the ones the model or the provider caused stay with the provider
var layers = map[string]string{
	string(provider.ReasonAuth): LayerAuth, string(provider.ReasonAuthPermanent): LayerAuth, string(provider.ReasonBilling): LayerBilling,
	string(Loop): LayerGateway, string(Shutdown): LayerGateway, string(Busy): LayerGateway, string(Backend): LayerGateway,
	string(Host): LayerGateway, string(Persistence): LayerGateway,
	string(Truncated): LayerProvider, string(provider.ReasonEmpty): LayerProvider, string(Invalid): LayerProvider,
	// A model with a bigger context window is the fix, so another provider helps
	string(provider.ReasonContextOverflow): LayerProvider,
}

// Reasons that come from the network on the way to the server, and so from the user's own server when its address is theirs
var transports = map[provider.Reason]bool{provider.ReasonTimeout: true, provider.ReasonCertificate: true}

// Reasons and codes the same request never gets past, which the retry verdict of a failure that carries none is read from. The failure
// kinds that always mean one of them are here too
var nonRetryable = strs.Set(string(provider.ReasonAuth), string(provider.ReasonAuthPermanent), string(provider.ReasonBilling),
	string(provider.ReasonContentPolicy), string(provider.ReasonPolicyBlocked), string(provider.ReasonDataPolicy),
	string(provider.ReasonModelNotFound), string(provider.ReasonFormat), string(provider.ReasonCertificate),
	string(provider.ReasonContextOverflow), string(provider.ReasonUpstreamBlocked), string(provider.ReasonRegionBlocked),
	string(provider.ReasonGuardrail), string(provider.ReasonReasoningConfig), string(provider.ErrQuota), string(provider.ErrContentFilter))

// NonRetryable reports whether a failure of the reason, kind or code is one the same request never gets past, for a failure that carries
// no retry verdict of its own
func NonRetryable(reason string) bool {
	return nonRetryable[strings.ToLower(strings.TrimSpace(reason))]
}

// Words of a stream the network, a proxy or the provider cut while the reply came
var streamWords = regexp.MustCompile(`(?i)stream connection|peer closed connection|incomplete chunked read|connection broken|` +
	`stream ended prematurely|\bsse\b|mid-stream|connection lost|connection reset|connection closed|network connection|network error|` +
	`terminated`)

// Of returns why a turn failed with the error, for the route it failed on, the provider of the profile the route is of (zero when the
// profile no longer has it) and the credential the route carried (zero when it carried none known). false for no error
func Of(err error, route provider.Route, instance provider.Instance, credential credentials.Credential) (Surface, bool) {
	if err == nil {
		return Surface{}, false
	}
	s := Surface{Provider: strings.TrimSpace(route.Provider), Model: strings.TrimSpace(route.Model)}
	if s.Provider == "" {
		s.Provider = instance.ID
	}
	s.Title = s.Provider
	if instance.ID != "" {
		s.Title = instance.Label()
	}
	gone := s.Provider != "" && (instance.ID == "" || !instance.Known)
	switch {
	case errors.Is(err, fault.ErrDiskFull) || errors.Is(err, syscall.ENOSPC):
		s.Layer, s.Code = LayerDisk, codeDiskFull
		return s, true
	case fault.CauseOf(err) != fault.CauseUnknown || errors.Is(err, fault.ErrPersistence):
		s.Layer, s.Code, s.Retryable = LayerGateway, string(Persistence), stored(err)
		s.Message = strs.Sentence(strs.Line(err.Error()))
		return s, true
	case errors.Is(err, contexts.ErrExhausted):
		s.Layer, s.Code = LayerProvider, string(provider.ReasonContextOverflow)
		return s, true
	}
	if signIn, ok := errors.AsType[*credentials.AuthError](err); ok {
		return s.signIn(signIn, err, route, instance, credential), true
	}
	if unready, ok := errors.AsType[*credentials.Unready](err); ok {
		return s.unready(unready, gone, route, instance, credential), true
	}
	if missing, ok := errors.AsType[*credentials.NotConfigured](err); ok {
		s = Surface{Layer: LayerAuth, Code: string(provider.ReasonAuthPermanent), Model: s.Model, Message: strs.Sentence(missing.Text)}
		return s, true
	}
	failure, refused := errors.AsType[*provider.APIError](err)
	switch {
	case refused:
		reason := ReasonOf(failure)
		s.Code, s.Retryable = string(reason), failure.Retryable()
		if failure.Reason == "" && cut(err) {
			s.Code, s.Retryable = codeStreamDrop, true
		}
		s.Layer = layerOf(s.Code, reason, err, route, instance)
		if s.Model == "" {
			s.Model = failure.Model
		}
		if failure.RetryAfter > 0 {
			s.Resets = time.Now().Add(failure.RetryAfter)
		}
		if s.Layer == LayerAuth {
			s.Auth, s.KeyEnv = authOf(route, instance, credential)
		}
	case gone:
		s.Layer, s.Code, s.Message = LayerProvider, codeInvalidProvider, strs.Sentence(strs.Line(err.Error()))
	case cut(err), credentials.Unreachable(err):
		s.Code, s.Retryable = string(provider.ReasonTimeout), true
		s.Layer = layerOf(s.Code, provider.ReasonTimeout, err, route, instance)
	default:
		s.Layer, s.Code, s.Retryable = LayerGateway, string(Host), true
	}
	return s, true
}

// The surface of a sign-in or its renewal that failed: a limit as a limit, an account that lacks a subscription or credit as billing, a
// passing outage as an overload, a sign-in that can't be renewed any more with its remedy, and any other as a credential to sign in again
func (s Surface) signIn(failure *credentials.AuthError, err error, route provider.Route, instance provider.Instance,
	credential credentials.Credential) Surface {
	switch {
	case credentials.Limited(err):
		s.Layer, s.Code, s.Retryable = LayerProvider, string(provider.ReasonRateLimit), true
		if failure.RetryAfter > 0 {
			s.Resets = time.Now().Add(failure.RetryAfter)
		}
	case failure.Code == credentials.Discontinued:
		s.Layer, s.Code = LayerAuth, string(provider.ReasonAuthPermanent)
		s.Message = strs.Filled(strs.Full(failure.Message), "This sign-in can't be renewed any more. Connect the provider another way in "+
			"/providers.")
		s.Auth = authSignIn
	case credentials.Entitlement(failure.Code):
		s.Layer, s.Code, s.Message = LayerBilling, string(provider.ReasonBilling), credentials.Explain(err, "")
	case failure.Code == "temporarily_unavailable" || failure.RetryAfter > 0 && !failure.Relogin:
		// A passing failure keeps its own code, unless it names none, the outage itself or a firewall, whose card would hide the retry
		s.Layer, s.Code, s.Retryable = LayerProvider, failure.Code, true
		switch failure.Code {
		case "", "temporarily_unavailable", string(provider.ReasonUpstreamBlocked):
			s.Code = string(provider.ReasonOverloaded)
		}
		if failure.RetryAfter > 0 {
			s.Resets = time.Now().Add(failure.RetryAfter)
		}
	default:
		s.Layer, s.Code = LayerAuth, string(provider.ReasonAuthPermanent)
		s.Auth, s.KeyEnv = authOf(route, instance, credential)
	}
	return s
}

// The surface of a provider none of whose accounts can take the request: a wait as a limit with when the first account frees up, credit
// as billing, a provider the profile no longer has as gone, and accounts that can't sign in as a credential to fix
func (s Surface) unready(unready *credentials.Unready, gone bool, route provider.Route, instance provider.Instance,
	credential credentials.Credential) Surface {
	switch {
	case unready.Stop == credentials.StopWaiting:
		s.Layer, s.Code, s.Retryable, s.Resets = LayerProvider, string(provider.ReasonRateLimit), true, unready.Frees
		return s
	case unready.Stop == credentials.StopBilling:
		s.Layer, s.Code = LayerBilling, string(provider.ReasonBilling)
	case gone:
		s.Layer, s.Code = LayerProvider, codeInvalidProvider
	default:
		s.Layer, s.Code = LayerAuth, string(provider.ReasonAuthPermanent)
		s.Auth, s.KeyEnv = authOf(route, instance, credential)
	}
	s.Message = strs.Sentence(unready.Text)
	return s
}

// The layer of a failure with the code and its reason: the code's own, then a stream that dropped with no reason given, then a network
// failure on the way to the user's own server as theirs, then a stream that dropped while the reply came, and otherwise the provider's
func layerOf(code string, reason provider.Reason, err error, route provider.Route, instance provider.Instance) string {
	if layer, ok := layers[code]; ok {
		return layer
	}
	switch {
	case code == codeStreamDrop:
		return LayerStreaming
	case transports[reason] && own(route, instance):
		return LayerEndpoint
	case cut(err):
		return LayerStreaming
	}
	return LayerProvider
}

// Whether the route's server is one whose address the user gave, as a server of their own's is
func own(route provider.Route, instance provider.Instance) bool {
	if route.Local || instance.Own || instance.ID != "" && instance.Spec.Own() {
		return true
	}
	return route.Resolved != nil && (route.Resolved.Owned || route.Resolved.Own())
}

// Whether a failure is a stream cut while the reply came: a watch of the stream that cut it, a body that ended early, or a provider's
// failure in the words of a connection that dropped. A refusal that came with an HTTP status is none
func cut(err error) bool {
	failure, refused := errors.AsType[*provider.APIError](err)
	if refused && failure.StatusCode != 0 {
		return false
	}
	if _, ok := errors.AsType[*transport.StallError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*transport.QuietError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*transport.LifetimeError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*transport.CutError](err); ok {
		return true
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	if !refused {
		return false
	}
	text := failure.Message
	if failure.Err != nil {
		text += " " + failure.Err.Error()
	}
	return streamWords.MatchString(text)
}

// Whether a store failure is one the same message may get past: anything but damage, a replaced file, or a store that refuses every
// later write
func stored(err error) bool {
	switch fault.CauseOf(err) {
	case fault.CauseCorrupt, fault.CauseIndex, fault.CauseReplaced, fault.CauseDeletedWAL:
		return false
	}
	return !errors.Is(err, fault.ErrPermanent) && !errors.Is(err, fault.ErrReplaced)
}

// How the route's credential is fixed: oauth for a sign-in, including another program's, otherwise api_key with the variable the key is
// read from, the account's own or the first its kind reads
func authOf(route provider.Route, instance provider.Instance, credential credentials.Credential) (auth, keyEnv string) {
	kind := credential.Auth
	if kind == "" {
		kind = route.Auth
	}
	if kind == provider.AuthOAuth || kind == provider.AuthGCPOAuth || credential.Origin == credentials.External {
		return authSignIn, ""
	}
	if kind == "" && instance.ID != "" && instance.Spec.SignIn && !instance.Spec.Keyed() {
		return authSignIn, ""
	}
	if credential.Origin == credentials.Environment && credential.Source != "" {
		return authKey, credential.Source
	}
	spec := instance.Spec
	if instance.ID == "" && route.Resolved != nil {
		spec = *route.Resolved
	}
	if names := spec.KeyEnvNames(); len(names) > 0 {
		return authKey, names[0]
	}
	return authKey, ""
}

// Primary returns the surface of a failed fallback's refused credential as the main model's: when the session moved off its main model
// for a sign-in a new one fixes and the fallback was refused its credential too, signing the main provider in again is the fix, so the
// card names that provider. A surface of any other layer is kept
func (s Surface) Primary(instance provider.Instance) Surface {
	if s.Layer != LayerAuth || instance.ID == "" {
		return s
	}
	primary := Surface{Layer: LayerAuth, Code: string(provider.ReasonAuth), Provider: instance.ID, Title: instance.Label()}
	primary.Auth, primary.KeyEnv = authOf(provider.Route{}, instance, credentials.Credential{})
	return primary
}

// Surface returns why a turn failed on its exit, for a turn that ended without an error to read it from, on the route it ended on and the
// provider of the profile the route is of
func (e Exit) Surface(route provider.Route, instance provider.Instance) Surface {
	s := Surface{Code: e.Code, Retryable: e.Retryable, Provider: strings.TrimSpace(route.Provider), Model: strings.TrimSpace(route.Model)}
	if s.Provider == "" {
		s.Provider = instance.ID
	}
	s.Title = s.Provider
	if instance.ID != "" {
		s.Title = instance.Label()
	}
	s.Layer = LayerProvider
	if layer, ok := layers[e.Code]; ok {
		s.Layer = layer
	}
	return s
}

// Proto returns the surface as the event a client reads
func (s Surface) Proto() *agentv1.Failure {
	failure := &agentv1.Failure{Layer: s.Layer, Code: s.Code, Retryable: s.Retryable, Provider: s.Provider, ProviderTitle: s.Title,
		Model: s.Model, Auth: s.Auth, KeyEnv: s.KeyEnv, Message: s.Message}
	if !s.Resets.IsZero() {
		failure.Resets = timestamppb.New(s.Resets)
	}
	return failure
}
