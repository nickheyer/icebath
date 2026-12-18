package transport

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/appserver"
	codexappconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/pkg/acp"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Auth error substrings matched in turn errors or exited process stderr to detect expired Codex credentials.
var signInWords = []string{
	"invalid_grant", "invalid grant",
	"refresh token failed", "token refresh failed", "failed to refresh token", "invalid refresh token",
	"refresh token expired", "refresh_token_reused", "refresh_token_expired", "refresh_token_invalid",
	"token has expired", "expired_token", "token_expired", "expired token",
	"not authenticated", "unauthenticated", "re-authenticate", "reauthenticate",
	"please log in", "please login", "no auth profile", "401 unauthorized",
}

// failureKinds maps codexErrorInfo error types to provider ErrorKind values, built on first use.
var failureKinds = sync.OnceValue(func() map[string]provider.ErrorKind {
	return map[string]provider.ErrorKind{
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
})

// failed translates a Codex TurnError into a provider.APIError with retry timing and auth detection.
func (p *pass) failed(e *appserver.TurnError) error {
	kind, status := e.Kind()
	message := strings.TrimSpace(e.Message)
	if details := strings.TrimSpace(e.Details); details != "" && !strings.Contains(message, details) {
		message = strings.TrimSpace(message + "\n" + details)
	}
	failure := &provider.APIError{Provider: p.route.Provider, Model: p.request.Model, StatusCode: status, Kind: cmp.Or(failureKinds()[kind],
		provider.ErrUnknown), Message: cmp.Or(message, "Codex failed without an error message."), Type: kind}
	switch kind {
	case "serverOverloaded", "flexUnavailable", "policyCapacityUnavailable":
		failure.Kind, failure.Reason, failure.Hints = provider.ErrServer, provider.ReasonOverloaded, provider.Hints{Retry: true}
	case "sandboxError":
		failure.Kind, failure.Own = provider.ErrInvalidRequest, true
		failure.Message = "Codex sandbox failed: " + strs.Full(failure.Message) + " Change Sandbox in Codex app settings in /providers."
	case "tooManyDenials":
		failure.Kind, failure.Own = provider.ErrInvalidRequest, true
		failure.Message = "Codex stopped because too many requested actions were declined."
	}
	if (failure.Kind == provider.ErrUnknown || kind == "httpConnectionFailed" || kind == "responseTooManyFailedAttempts" ||
		kind == "other" || kind == "") && status >= 400 {
		var kinds *provider.Registry
		if p.t != nil && p.t.c != nil {
			kinds = p.t.c.providers
		}
		classified := transport.Refused{Route: p.route, Model: p.request.Model, Kinds: kinds}.HTTP(status, []byte(message), nil)
		classified.Type = kind
		if message != "" {
			classified.Message = message
		}
		failure = classified
	}
	if failure.Kind == provider.ErrRateLimit && failure.RetryAfter == 0 {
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

// lifts returns the remaining duration until exhausted rate-limit windows reset.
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

// limitsOf converts a Codex rate-limit snapshot into percentage-based provider rate limits.
func limitsOf(snapshot *appserver.RateLimitSnapshot, name string, at time.Time) *provider.RateLimits {
	if snapshot == nil {
		return nil
	}
	limits := &provider.RateLimits{Captured: at, Provider: name}
	for i, window := range []*appserver.RateLimitWindow{snapshot.Primary, snapshot.Secondary} {
		if window == nil {
			continue
		}
		bucket := provider.Bucket{Name: windowName(window.Minutes, i == 0), Limit: 100, Remaining: min(max(100-window.UsedPercent, 0), 100),
			Captured: at, Share: true}
		if window.ResetsAt != nil {
			bucket.Reset = max(time.Unix(*window.ResetsAt, 0).Sub(at).Seconds(), 0)
		}
		limits.Buckets = append(limits.Buckets, bucket)
	}
	if len(limits.Buckets) == 0 {
		return nil
	}
	return limits
}

// windowName formats a rate-limit window label from its duration in minutes.
func windowName(minutes *int64, first bool) string {
	switch {
	case minutes == nil && first:
		return "5-hour window"
	case minutes == nil:
		return "Weekly window"
	case *minutes == 300:
		return "5-hour window"
	case *minutes == 10080:
		return "Weekly window"
	}
	return fmt.Sprintf("%d-minute window", *minutes)
}

// signInFailed reports whether message (or exited process stderr output) matches known authentication failure phrases.
func (p *pass) signInFailed(message string) bool {
	text := strings.ToLower(message)
	if p.prog != nil && !p.prog.Alive() {
		text += "\n" + strings.ToLower(p.prog.Tail(40))
	}
	for _, word := range signInWords {
		if strings.Contains(text, word) {
			return true
		}
	}
	return false
}

// signedOut marks authentication failures and provides user-actionable sign-in instructions when using Codex's own account.
func (p *pass) signedOut(failure *provider.APIError) error {
	failure.Kind = provider.ErrAuth
	if p.cfg.GetString(codexappconfig.SignIn) == codexappconfig.ByCodex {
		failure.Own = true
		failure.Message = "Codex sign-in failed or expired. Run /codex signin, or switch Sign-in to Provider account in Codex app settings in /providers for " +
			p.route.Provider + "."
	}
	return failure
}

// refused formats an RPC failure or process exit during an app server call. A call that failed because icebath's own code handling the
// app server's messages panicked ends the request with that crash, which is not retried.
func (p *pass) refused(doing string, err error) error {
	if failure := fromCrash(p.route, p.request.Model, err); failure != nil {
		return failure
	}
	if ended, ok := errors.AsType[*appserver.Ended](err); ok {
		return own(p.route, provider.ErrServer, ended.Error())
	}
	if refusal, ok := errors.AsType[*acp.Error](err); ok {
		message := "Codex failed to " + doing + ": " + strs.Full(refusal.Message)
		if p.signInFailed(refusal.Message) {
			return p.signedOut(own(p.route, provider.ErrAuth, message))
		}
		return own(p.route, provider.ErrInvalidRequest, message)
	}
	return own(p.route, provider.ErrServer, "Codex failed to "+doing+": "+strs.Full(err.Error()))
}

// settingsRefused reports whether err is a protocol or config rejection from the app server.
func settingsRefused(err error) (*acp.Error, bool) {
	refusal, ok := errors.AsType[*acp.Error](err)
	if !ok {
		return nil, false
	}
	return refusal, refusal.Code == appserver.CodeInvalidParams || refusal.Code == appserver.CodeInvalidRequest ||
		strings.Contains(strings.ToLower(refusal.Message), "config")
}

// quoted redacts potential secrets from Codex output before storing or displaying it.
func quoted(cfg *config.Config, text string) string {
	return redact.Text(cfg.Profile(), text, redact.Mode{Force: true})
}

// errandFailed wraps a short-lived app server error with secret redaction and timeout context.
func errandFailed(cfg *config.Config, doing string, err error) error {
	if refusal, ok := errors.AsType[*acp.Error](err); ok {
		return fmt.Errorf("Codex failed to %s: %s", doing, strs.Sentence(quoted(cfg, refusal.Error())))
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("Codex timed out while trying to %s. Check /codex status.", doing)
	}
	return err
}

// ended formats an error when the app server process terminates mid-turn. When icebath stopped it because its own code handling the
// app server's messages panicked, the turn ends with that crash, which is not retried.
func (p *pass) ended() error {
	if crash := p.prog.Crash(); crash != nil {
		return fromCrash(p.route, p.request.Model, crash)
	}
	said := p.prog.Said()
	message := "Codex app server exited during the turn."
	if said != "" {
		message += " Output: " + said
	}
	if p.signInFailed(said) {
		return p.signedOut(own(p.route, provider.ErrAuth, message))
	}
	return own(p.route, provider.ErrServer, message)
}
