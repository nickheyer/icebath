package failure

import (
	"errors"
	"io"
	"strings"
	"syscall"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Failure layers used by clients to categorize failures and offer remediation.
const (
	// LayerProvider indicates the upstream model provider refused or failed the request.
	LayerProvider = "provider"
	// LayerEndpoint indicates a network failure reaching a user-configured server address.
	LayerEndpoint = "endpoint"
	// LayerStreaming indicates the reply stream dropped mid-response.
	LayerStreaming = "streaming"
	// LayerAuth indicates rejected account credentials.
	LayerAuth = "auth"
	// LayerBilling indicates insufficient account credit or usage limits.
	LayerBilling = "billing"
	// LayerGateway indicates an internal icebath failure.
	LayerGateway = "gateway"
	// LayerDisk indicates the session storage disk is full.
	LayerDisk = "disk"
)

// Credential remediation kinds.
const (
	authSignIn = string(provider.AuthOAuth)
	authKey    = string(provider.AuthAPIKey)
)

// Surface codes without a matching provider.Reason or failure.Code.
const (
	codeDiskFull        = "disk_full"
	codeStreamDrop      = "stream_drop"
	codeInvalidProvider = "invalid_provider"
)

// Surface describes why a turn failed, and gives the words that say it and the actions that can remedy it.
type Surface struct {
	Layer, Code string
	Retryable   bool
	// Provider ID, display title, and model ID.
	Provider, Title, Model string
	// Credential remediation type ("oauth" or "api_key") and optional API key env var.
	Auth, KeyEnv string
	// Rate-limit reset timestamp, or zero if unknown.
	Resets time.Time
	// Words of the failure itself that say why it failed, in place of the words its code has, or "" when the code's words say it
	Message string
}

// layerFor returns the layer responsible for handling or retrying a failure code or reason, and reports whether the code has a
// fixed layer.
func layerFor(code string) (string, bool) {
	switch code {
	case string(provider.ReasonAuth), string(provider.ReasonAuthPermanent):
		return LayerAuth, true
	case string(provider.ReasonBilling):
		return LayerBilling, true
	case string(Loop), string(Shutdown), string(Busy), string(Backend), string(Host), string(Persistence), string(Crashed),
		string(LocalError):
		return LayerGateway, true
	case string(Truncated), string(provider.ReasonEmpty), string(Invalid):
		return LayerProvider, true
	// A larger context window resolves overflow, so keep it on the provider layer.
	case string(provider.ReasonContextOverflow):
		return LayerProvider, true
	}
	return "", false
}

// transported reports whether reason is transport-level, attributed to LayerEndpoint when using a user-configured server.
func transported(reason provider.Reason) bool {
	return reason == provider.ReasonTimeout || reason == provider.ReasonCertificate
}

// NonRetryable reports whether reason is non-retryable by default: a reason or error kind used when a failure does not include an
// explicit retry flag.
func NonRetryable(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case string(provider.ReasonAuth), string(provider.ReasonAuthPermanent), string(provider.ReasonBilling),
		string(provider.ReasonEntitlement), string(provider.ReasonContentPolicy), string(provider.ReasonPolicyBlocked),
		string(provider.ReasonDataPolicy), string(provider.ReasonModelNotFound), string(provider.ReasonFormat),
		string(provider.ReasonRoleAlternation), string(provider.ReasonCertificate), string(provider.ReasonContextOverflow),
		string(provider.ReasonPayloadTooLarge), string(provider.ReasonImageTooLarge), string(provider.ReasonImageCorrupt),
		string(provider.ReasonUpstreamBlocked), string(provider.ReasonRegionBlocked), string(provider.ReasonGuardrail),
		string(provider.ReasonReasoningConfig), string(LocalError), string(provider.ErrQuota), string(provider.ErrContentFilter):
		return true
	}
	return false
}

// HasLimitReset reports whether failure represents a rate or quota limit with a reset window rather than transient server overload.
func HasLimitReset(failure *provider.APIError) bool {
	if failure == nil {
		return false
	}
	reason := ReasonOf(failure)
	if reason == provider.ReasonOverloaded {
		return false
	}
	if failure.Kind == provider.ErrRateLimit || failure.Kind == provider.ErrQuota {
		return true
	}
	switch reason {
	case provider.ReasonRateLimit, provider.ReasonUpstreamRateLimit, provider.ReasonBilling:
		return true
	}
	return false
}

// streamWords matches error strings indicating a mid-stream connection drop.
var streamWords = lazyRegexp(`(?i)stream connection|peer closed connection|incomplete chunked read|connection broken|` +
	`stream ended prematurely|\bsse\b|mid-stream|connection lost|connection reset|connection closed|network connection|network error|` +
	`terminated`)

// Classify err via Of into a Surface describing failure layer, code, retryability, and credential context, or return false if err is nil.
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
	if crash, ok := errors.AsType[*Crash](err); ok {
		s.Layer, s.Code, s.Retryable, s.Message = LayerGateway, string(Crashed), true, crash.Error()
		return s, true
	}
	// A panic in the provider stream reader ends the request with the transport's own crash error.
	if crash, ok := errors.AsType[*transport.CrashError](err); ok {
		s.Layer, s.Code, s.Retryable, s.Message = LayerGateway, string(Crashed), true, crash.Error()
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
		if failure.RetryAfter > 0 && HasLimitReset(failure) {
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

// signIn classifies credential and OAuth renewal errors into a Surface.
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
		s.Message = strs.Filled(strs.Full(failure.Message), "This sign-in can no longer be renewed. Connect the provider another way in "+
			"/providers.")
		s.Auth = authSignIn
	case credentials.Entitlement(failure.Code):
		s.Layer, s.Code, s.Message = LayerBilling, string(provider.ReasonBilling), credentials.Explain(err, "")
	case failure.Code == "temporarily_unavailable" || failure.RetryAfter > 0 && !failure.Relogin:
		// Preserve specific transient codes except generic/firewall ones that would hide retry advice.
		s.Layer, s.Code, s.Retryable = LayerProvider, failure.Code, true
		switch failure.Code {
		case "", "temporarily_unavailable", string(provider.ReasonUpstreamBlocked):
			s.Code = string(provider.ReasonOverloaded)
		}
	default:
		s.Layer, s.Code = LayerAuth, string(provider.ReasonAuthPermanent)
		s.Auth, s.KeyEnv = authOf(route, instance, credential)
	}
	return s
}

// unready classifies credential and account-pool exhaustion errors into a Surface.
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

// layerOf maps a failure code, reason, and route to its failure layer.
func layerOf(code string, reason provider.Reason, err error, route provider.Route, instance provider.Instance) string {
	if layer, ok := layerFor(code); ok {
		return layer
	}
	switch {
	case code == codeStreamDrop:
		return LayerStreaming
	case transported(reason) && own(route, instance):
		return LayerEndpoint
	case cut(err):
		return LayerStreaming
	}
	return LayerProvider
}

// own reports whether the route targets a user-configured server address.
func own(route provider.Route, instance provider.Instance) bool {
	if route.Local || instance.Own || instance.ID != "" && instance.Spec.Own() {
		return true
	}
	return route.Resolved != nil && (route.Resolved.Owned || route.Resolved.Own())
}

// cut reports whether err represents a mid-stream connection drop without an HTTP status.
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
	return streamWords().MatchString(text)
}

// stored reports whether a storage failure is transient and safe to retry.
func stored(err error) bool {
	switch fault.CauseOf(err) {
	case fault.CauseCorrupt, fault.CauseIndex, fault.CauseReplaced, fault.CauseDeletedWAL:
		return false
	}
	return !errors.Is(err, fault.ErrPermanent) && !errors.Is(err, fault.ErrReplaced)
}

// authOf determines the credential remediation type ("oauth" or "api_key") and optional API key env var.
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

// Primary remaps a fallback auth failure back to the primary provider instance so the user re-authenticates the primary.
func (s Surface) Primary(instance provider.Instance) Surface {
	if s.Layer != LayerAuth || instance.ID == "" {
		return s
	}
	primary := Surface{Layer: LayerAuth, Code: string(provider.ReasonAuth), Provider: instance.ID, Title: instance.Label()}
	primary.Auth, primary.KeyEnv = authOf(provider.Route{}, instance, credentials.Credential{})
	return primary
}

// Surface converts an exit-derived verdict into a Surface for route and provider instance.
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
	if layer, ok := layerFor(e.Code); ok {
		s.Layer = layer
	}
	return s
}

// Proto returns the failure as its wire message, with the words and the remedies written for now. Times are written in loc, or in the
// server's local time when loc is nil.
func (s Surface) Proto(now time.Time, loc *time.Location) *agentv1.Failure {
	failure := &agentv1.Failure{Layer: s.Layer, Code: s.Code, Retryable: s.Retryable, Provider: s.Provider, ProviderTitle: s.Title,
		Model: s.Model, Auth: s.Auth, KeyEnv: s.KeyEnv, Message: s.Words(now, loc), Remedies: s.Remedies(now, loc)}
	if !s.Resets.IsZero() {
		failure.Resets = timestamppb.New(s.Resets)
	}
	return failure
}
