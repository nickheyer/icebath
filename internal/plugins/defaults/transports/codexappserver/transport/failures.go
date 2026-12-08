package transport

import (
	"cmp"
	"errors"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/appserver"
	codexappconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/acp"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Words of a refused or broken sign-in, in what the program says of a failure or writes to its standard error
var signInWords = []string{"invalid_grant", "invalid grant", "refresh token", "refresh_token", "token refresh", "token_refresh", "token has expired",
	"expired_token", "token_expired", "expired token", "not authenticated", "unauthenticated", "re-authenticate", "reauthenticate", "please log in",
	"please login", "no auth profile", "401 unauthorized"}

// Kinds of failure the program makes of a turn's error, as the kinds of failure of a request
var failureKinds = map[string]provider.ErrorKind{
	"contextWindowExceeded":          provider.ErrContextOverflow,
	"usageLimitExceeded":             provider.ErrRateLimit,
	"rateLimitExceeded":              provider.ErrRateLimit,
	"sessionBudgetExceeded":          provider.ErrQuota,
	"apiKeySpendLimitExceeded":       provider.ErrQuota,
	"projectSpendLimitExceeded":      provider.ErrQuota,
	"organizationSpendLimitExceeded": provider.ErrQuota,
	"serverOverloaded":               provider.ErrServer,
	"internalServerError":            provider.ErrServer,
	"flexUnavailable":                provider.ErrServer,
	"policyCapacityUnavailable":      provider.ErrServer,
	"modelNotFound":                  provider.ErrModelNotFound,
	"unauthorized":                   provider.ErrAuth,
	"badRequest":                     provider.ErrInvalidRequest,
	"threadRollbackFailed":           provider.ErrInvalidRequest,
	"cyberPolicy":                    provider.ErrContentFilter,
	"bioPolicy":                      provider.ErrContentFilter,
	"misalignmentPolicyViolation":    provider.ErrContentFilter,
	"inferenceHookDenied":            provider.ErrContentFilter,
	"httpConnectionFailed":           provider.ErrNetwork,
	"responseStreamConnectionFailed": provider.ErrNetwork,
	"responseStreamDisconnected":     provider.ErrNetwork,
	"responseTooManyFailedAttempts":  provider.ErrNetwork,
}

// A turn's failure as the program said it, as a failure of the request the agent knows: its kind from what the program made of it, the
// program's own words, and for a limit of the account when it lifts
func (p *pass) failed(e *appserver.TurnError) error {
	kind, status := e.Kind()
	message := strings.TrimSpace(e.Message)
	if details := strings.TrimSpace(e.Details); details != "" && !strings.Contains(message, details) {
		message = strings.TrimSpace(message + "\n" + details)
	}
	failure := &provider.APIError{Provider: p.route.Provider, Model: p.request.Model, StatusCode: status, Kind: cmp.Or(failureKinds[kind],
		provider.ErrUnknown), Message: cmp.Or(message, "Codex said nothing of what went wrong."), Type: kind}
	switch kind {
	case "sandboxError":
		failure.Kind, failure.Own = provider.ErrInvalidRequest, true
		failure.Message = "The sandbox of Codex failed: " + strs.Full(failure.Message) + " Sandbox in Codex app settings in /providers chooses another."
	case "tooManyDenials":
		failure.Kind, failure.Own = provider.ErrInvalidRequest, true
		failure.Message = "Codex stopped, as too many of the actions it asked leave for were refused."
	}
	if failure.Kind == provider.ErrRateLimit {
		failure.RetryAfter = p.t.lifts()
	}
	if failure.Kind == provider.ErrUnknown && p.signInFailed(message) {
		return p.signedOut(failure)
	}
	if failure.Kind == provider.ErrAuth {
		return p.signedOut(failure)
	}
	return failure
}

// How long until the account's limit lifts, as the program last told the limits. Zero when it did not say
func (t *thread) lifts() time.Duration {
	t.mu.Lock()
	limits := t.limits
	t.mu.Unlock()
	if limits == nil {
		return 0
	}
	var wait time.Duration
	for _, window := range []*appserver.RateLimitWindow{limits.Primary, limits.Secondary} {
		if window == nil || window.ResetsAt == nil || window.UsedPercent < 100 {
			continue
		}
		wait = max(wait, time.Until(time.Unix(*window.ResetsAt, 0)))
	}
	return max(wait, 0)
}

// Whether the words of a failure, or what the program last wrote to its standard error, say its sign-in was refused or ran out
func (p *pass) signInFailed(message string) bool {
	text := strings.ToLower(message + "\n" + p.prog.Tail(40))
	for _, word := range signInWords {
		if strings.Contains(text, word) {
			return true
		}
	}
	return false
}

// A refused sign-in: with the provider's account icebath renews it, which the request's keeper does before it asks again. With Codex's own
// sign-in only the user can, which the words say
func (p *pass) signedOut(failure *provider.APIError) error {
	failure.Kind = provider.ErrAuth
	if p.cfg.GetString(codexappconfig.SignIn) == codexappconfig.ByCodex {
		failure.Own = true
		failure.Message = "Codex's own sign-in was refused or expired. Sign in again with /codex signin, or use the " + p.route.Provider +
			" account by setting Sign-in to The provider's account in Codex app settings in /providers."
	}
	return failure
}

// A request the program did not answer, in words: what it did not do and what it said
func (p *pass) refused(doing string, err error) error {
	if ended, ok := errors.AsType[*appserver.Ended](err); ok {
		return own(p.route, provider.ErrServer, ended.Error())
	}
	if refusal, ok := errors.AsType[*acp.Error](err); ok {
		message := "Codex did not " + doing + ": " + strs.Full(refusal.Message)
		if p.signInFailed(refusal.Message) {
			return p.signedOut(own(p.route, provider.ErrAuth, message))
		}
		return own(p.route, provider.ErrInvalidRequest, message)
	}
	return own(p.route, provider.ErrServer, "Codex did not "+doing+": "+strs.Full(err.Error()))
}

// The program ended under the turn, in its own last words
func (p *pass) ended() error {
	said := p.prog.Said()
	message := "The Codex app server ended in the middle of the work."
	if said != "" {
		message += " It said: " + said
	}
	if p.signInFailed(said) {
		return p.signedOut(own(p.route, provider.ErrAuth, message))
	}
	return own(p.route, provider.ErrServer, message)
}
