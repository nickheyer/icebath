package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"golang.org/x/text/cases"

	"github.com/lotekrelay/icebath/v2/internal/mcp"
	mcpconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	breakerThreshold = 3
	breakerCooldown  = 60 * time.Second
	// Maximum wait for a reconnecting server or restarted stdio subprocess.
	recoveryWait = 15 * time.Second
)

// exitedError reports that a stdio subprocess exited before or during a tool call.
type exitedError struct {
	msg      string
	inFlight bool
	cause    error
}

func (e *exitedError) Error() string { return e.msg }

func (e *exitedError) Unwrap() error { return e.cause }

// tornError reports a tool call aborted by an intentional reconnect teardown, wrapping the underlying error so callers can tell whether
// the server may have acted on the call.
type tornError struct {
	msg   string
	cause error
}

func (e *tornError) Error() string { return e.msg }

func (e *tornError) Unwrap() error { return e.cause }

// timedOutError reports a timed-out tool call, wrapping the underlying error so callers can tell whether the server may have acted on it.
type timedOutError struct {
	msg   string
	cause error
}

func (e *timedOutError) Error() string { return e.msg }

func (e *timedOutError) Unwrap() error { return e.cause }

// failure formats a JSON error payload with optional extra key-value pairs.
func failure(message string, extra ...any) string {
	payload := map[string]any{"error": message}
	for i := 0; i+1 < len(extra); i += 2 {
		payload[extra[i].(string)] = extra[i+1]
	}
	return tools.JSON(payload)
}

// told populates call.Display with a concise user-facing error summary when the tool call failed.
func told(call *tools.Call, server, result string) string {
	if call.Display != "" || !tools.Failed(result) {
		return result
	}
	object := tools.Object(result)
	uncertain := object["outcome_uncertain"] == true
	switch {
	case uncertain && object["needs_reauth"] == true:
		call.Display = server + " requires signing in again with /mcp sign-in " + server + ", and it is unknown whether the call took effect."
	case uncertain && object["reauthorized"] == true:
		call.Display = server + " requested re-authentication during the call, so it is unknown whether it took effect."
	case object["needs_reauth"] == true:
		call.Display = server + " requires signing in again with /mcp sign-in " + server + "."
	case uncertain && object["too_large"] == true:
		call.Display = server + " returned a response larger than icebath allows, so it is unknown whether the call took effect."
	case uncertain && object["timed_out"] == true:
		call.Display = server + " timed out, so it is unknown whether the call took effect."
	case uncertain && object["interrupted"] == true:
		call.Display = "The call to " + server + " was canceled after being sent, so it is unknown whether it took effect."
	case uncertain && object["server_failed"] == true:
		call.Display = server + " failed while handling the call, so it is unknown whether it took effect."
	case uncertain:
		call.Display = "The connection to " + server + " dropped during the call, so it is unknown whether it took effect."
	default:
		call.Display = strs.Opening(tools.ErrorText(result))
	}
	return result
}

// timeout returns the server's tool timeout or, if unset, the shared one.
func (p *pool) timeout(s *spec) time.Duration {
	if s.Timeout > 0 {
		return s.Timeout
	}
	return p.cfg.GetDuration(mcpconfig.ToolTimeout)
}

// call invokes a server tool through trust and spend gates, circuit breaker checks, and one-time recovery.
func (p *pool) call(ctx context.Context, call *tools.Call, server string, tool *mcp.Tool) string {
	p.mu.Lock()
	srv := p.servers[server]
	p.mu.Unlock()
	if srv == nil {
		return failure(fmt.Sprintf("MCP server '%s' is not connected", server))
	}
	s := srv.currentSpec()
	var booked []*charge
	if refusal := p.gate(ctx, call, s, tool, &booked); refusal != "" {
		return refusal
	}
	call.Starting(ctx)
	refund := func() {
		for _, c := range booked {
			c.refund()
		}
	}
	if refusal := srv.tripped(); refusal != "" {
		refund()
		return refusal
	}
	timeout := p.timeout(s)
	live, refusal := p.acquire(ctx, server, timeout)
	if live == nil {
		refund()
		return refusal
	}
	op := "tools/call " + tool.Name
	r := &rendering{pool: p, server: server}
	once := func() (string, error) {
		return p.invoke(ctx, call, live, tool, r, timeout, op)
	}
	text := p.dispatch(ctx, live, op, once, tool.ReadOnly(), true)
	if !tools.Failed(text) {
		call.Media = append(call.Media, r.images...)
	}
	// Error results can also contain server content, so attach data-use restrictions regardless of outcome.
	call.DataUse = r.use
	return text
}

// invoke executes one tool call under the server lock, routing sampling and elicitation to the caller.
func (p *pool) invoke(ctx context.Context, call *tools.Call, srv *server, tool *mcp.Tool, r *rendering, timeout time.Duration, op string) (string, error) {
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := srv.lock(callCtx); err != nil {
		return "", err
	}
	defer srv.unlock()
	untrack := srv.track(cancel)
	defer untrack()
	srv.called()
	srv.mu.Lock()
	srv.pending, srv.pendingCtx = call.Env, ctx
	session, stdio := srv.session, srv.stdio
	srv.mu.Unlock()
	defer func() {
		srv.mu.Lock()
		srv.pending, srv.pendingCtx = nil, nil
		srv.mu.Unlock()
	}()
	if stdio != nil && !stdio.Alive() {
		return "", &exitedError{msg: fmt.Sprintf("MCP stdio subprocess for '%s' had already exited when the call was dispatched", srv.name)}
	}
	if session == nil {
		return "", fmt.Errorf("MCP server '%s' has no active session", srv.name)
	}
	var progress mcp.ProgressFunc
	if call.Progress != nil {
		progress = mcp.ProgressFunc(call.Progress)
	}
	result, err := session.CallTool(callCtx, tool.Name, call.Args, progress)
	if err != nil {
		// A call that never reached the server whole is safe to run again, whatever ended it.
		_, unsent := errors.AsType[*mcp.UnsentError](err)
		switch {
		case stdio != nil && (!stdio.Alive() || mcp.SessionExpired(err)):
			if unsent {
				return "", &exitedError{msg: fmt.Sprintf("MCP stdio subprocess for '%s' exited before the call reached it", srv.name), cause: err}
			}
			return "", &exitedError{msg: fmt.Sprintf("MCP stdio subprocess for '%s' exited mid-call", srv.name), inFlight: true, cause: err}
		case errors.Is(err, context.Canceled) && ctx.Err() == nil && srv.reconnecting():
			advice := "The request may already have been dispatched, so verify its effect before re-invoking."
			if tool.ReadOnly() || unsent {
				advice = "Retry the request on the rebuilt session."
			}
			return "", &tornError{msg: fmt.Sprintf("MCP %s on '%s' was aborted by a reconnect teardown. %s", op, srv.name, advice), cause: err}
		case errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil:
			return "", &timedOutError{msg: fmt.Sprintf("MCP tool '%s' on '%s' timed out after %s", tool.Name, srv.name, timeout), cause: err}
		}
		return "", err
	}
	srv.prove()
	text := r.result(ctx, call.Env, result)
	call.Display = r.shown(result)
	return text, nil
}

const (
	reauthMessage = "MCP server '%[1]s' requires re-authentication.%[2]s The user signs in again with /mcp sign-in %[1]s. Do NOT " +
		"retry this tool. Ask the user to sign in again."
	noRespawnMessage = "MCP server '%s' stdio subprocess had exited (this is not a timeout: the call never reached the server). A respawn was requested " +
		"but no fresh session came back within %.0fs. Wait a few seconds before retrying. If it continues failing, the server is not starting and needs the user."
	diedAgainMessage = "MCP server '%s' respawned its stdio subprocess and it exited again immediately. The server is not starting cleanly, so do NOT retry " +
		"this tool. Ask the user to check the server's command and its stderr log."
	uncertainStdioMessage = "MCP server '%s' lost its stdio subprocess after the tool call began. The operation may have completed, so icebath did not " +
		"replay it. Do NOT retry automatically. Inspect the external state first."
	uncertainSessionMessage = "The MCP transport session to '%s' expired or its connection broke while this write-capable call was in flight, so " +
		"the outcome is UNKNOWN: the operation may or may not have taken effect server-side. It was NOT automatically retried to avoid a duplicate " +
		"side effect. The connection has %s. Verify whether the operation took effect (e.g. with a read-only tool) before re-invoking it."
	uncertainAuthMessage = "MCP server '%[1]s' asked for authorization again while this write-capable call was in flight, so the outcome is UNKNOWN: the " +
		"operation may or may not have taken effect server-side. It was NOT automatically retried to avoid a duplicate side effect.%[2]s %[3]s Verify " +
		"whether the operation took effect (e.g. with a read-only tool) before re-invoking it."
	oversizeMessage = "MCP server '%s' returned a response larger than icebath allows for this write-capable call, so the outcome is UNKNOWN: " +
		"the operation may or may not have taken effect server-side. It was NOT automatically retried to avoid a duplicate side effect. Verify " +
		"whether the operation took effect (e.g. with a read-only tool) before re-invoking it."
	uncertainTimeoutMessage = "MCP server '%[1]s' did not answer this write-capable call in time after it received the call (%[2]s), so the " +
		"outcome is UNKNOWN: the operation may or may not have taken effect server-side, and icebath asked the server to cancel it. It was NOT " +
		"automatically retried to avoid a duplicate side effect. Verify whether the operation took effect (e.g. with a read-only tool) before " +
		"re-invoking it."
	uncertainAnswerMessage = "MCP server '%[1]s' received this write-capable call, but its answer could not be received (%[2]s), so the outcome is " +
		"UNKNOWN: the operation may or may not have taken effect server-side. It was NOT automatically retried to avoid a duplicate side effect. Verify " +
		"whether the operation took effect (e.g. with a read-only tool) before re-invoking it."
	uncertainStoppedMessage = "This write-capable call to MCP server '%s' was stopped after the server received it, so the outcome is UNKNOWN: the " +
		"operation may or may not have taken effect server-side, and icebath asked the server to cancel it. Verify whether the operation took effect " +
		"(e.g. with a read-only tool) before re-invoking it."
)

// dispatch runs an operation and performs one-time recovery on subprocess exit, auth error, or expired session. A write-capable call the
// server may have acted on (mcp.UnansweredError) is never run again, and its outcome is reported as unknown. A call that certainly never
// reached the server (mcp.UnsentError), or a read-only one, is run again once its session is back.
func (p *pool) dispatch(ctx context.Context, srv *server, op string, once func() (string, error), readOnly, record bool) string {
	text, err := once()
	if err == nil {
		if record {
			srv.outcome(text)
		}
		return text
	}
	_, accepted := errors.AsType[*mcp.UnansweredError](err)
	_, unsent := errors.AsType[*mcp.UnsentError](err)
	if ctx.Err() != nil {
		if accepted && !readOnly {
			return p.uncertain(ctx, srv, op, err)
		}
		return failure(mcp.Redact("MCP call failed: " + err.Error()))
	}
	if exited, ok := errors.AsType[*exitedError](err); ok {
		return p.respawn(ctx, srv, exited, once, op, readOnly)
	}
	if mcp.AuthFailure(err) {
		detail := ""
		if registration, ok := errors.AsType[*mcp.OAuthRegistrationError](err); ok {
			detail = " " + mcp.Redact(registration.Error())
		}
		reauthorized := p.reauthorized(ctx, srv)
		// A write-capable call the server accepted before its answer was lost may have taken effect, so it is not replayed.
		if accepted && !readOnly {
			state := "Ask the user to sign in again with /mcp sign-in " + srv.name + "."
			if reauthorized {
				srv.reset()
				state = "The connection has been re-established."
			} else {
				srv.strike(false)
			}
			log.Warn().Str("server", srv.name).Str("op", op).
				Msg("MCP write-capable call failed authorization after it was dispatched, so it is not retried")
			return failure(fmt.Sprintf(uncertainAuthMessage, srv.name, detail, state), "needs_reauth", !reauthorized, "reauthorized", reauthorized,
				"outcome_uncertain", true, "server", srv.name)
		}
		if reauthorized {
			text, again := once()
			if again == nil {
				srv.outcome(text)
				return text
			}
			if !mcp.AuthFailure(again) {
				return p.failed(ctx, srv, op, again, readOnly)
			}
		}
		srv.strike(false)
		return failure(fmt.Sprintf(reauthMessage, srv.name, detail), "needs_reauth", true, "server", srv.name)
	}
	if accepted && !readOnly {
		return p.uncertain(ctx, srv, op, err)
	}
	if mcp.SessionExpired(err) {
		// An expired session may have come after the server acted, unless the call is known to be unsent.
		if !readOnly && !unsent {
			return p.uncertain(ctx, srv, op, err)
		}
		log.Info().Str("server", srv.name).Str("op", op).Str("error", mcp.Redact(err.Error())).
			Msg("MCP session expired before the call reached the server, reconnecting and retrying once")
		if p.reconnect(ctx, srv) {
			text, again := once()
			if again == nil {
				srv.outcome(text)
				return text
			}
			log.Warn().Str("server", srv.name).Str("op", op).Str("error", mcp.Redact(again.Error())).Msg("MCP retry after a session reconnect failed")
			return p.failed(ctx, srv, op, again, readOnly)
		}
	}
	return p.failed(ctx, srv, op, err, readOnly)
}

// failed returns the result of a call that failed with err and is not run again: an unknown outcome when the call is write-capable and
// the server may have acted on it (uncertain), a plain failure otherwise.
func (p *pool) failed(ctx context.Context, srv *server, op string, err error, readOnly bool) string {
	if _, accepted := errors.AsType[*mcp.UnansweredError](err); accepted && !readOnly {
		return p.uncertain(ctx, srv, op, err)
	}
	srv.strike(false)
	log.Error().Str("server", srv.name).Str("op", op).Str("error", mcp.Redact(err.Error())).Msg("MCP call failed")
	return failure(mcp.Redact("MCP call failed: " + err.Error()))
}

// uncertain reports a write-capable call that lost its answer after the server may have acted on it as having an unknown outcome, and
// never runs it again, since a second run could repeat its side effect. The report says what lost the answer: the call being stopped,
// a reconnect teardown, an answer too large to read, no answer in time, a broken connection or ended session (which reconnects for the
// calls that follow), or an answer that could not be received or read.
func (p *pool) uncertain(ctx context.Context, srv *server, op string, err error) string {
	log.Warn().Str("server", srv.name).Str("op", op).Str("error", mcp.Redact(err.Error())).
		Msg("MCP write-capable call lost its answer after the server may have acted on it, so it is not retried")
	if ctx.Err() != nil {
		return failure(fmt.Sprintf(uncertainStoppedMessage, srv.name), "outcome_uncertain", true, "interrupted", true, "server", srv.name)
	}
	if torn, ok := errors.AsType[*tornError](err); ok {
		srv.strike(false)
		return failure(mcp.Redact(torn.msg), "outcome_uncertain", true, "server", srv.name)
	}
	switch {
	case errors.Is(err, mcp.ErrBodyTooLarge):
		srv.strike(false)
		return failure(fmt.Sprintf(oversizeMessage, srv.name), "outcome_uncertain", true, "too_large", true, "server", srv.name)
	case mcp.Timeout(err):
		srv.strike(false)
		return failure(mcp.Redact(fmt.Sprintf(uncertainTimeoutMessage, srv.name, err.Error())), "outcome_uncertain", true, "timed_out", true,
			"server", srv.name)
	case mcp.SessionExpired(err):
		state := "not recovered yet"
		if p.reconnect(ctx, srv) {
			srv.reset()
			state = "been re-established"
		} else {
			srv.strike(false)
		}
		return failure(fmt.Sprintf(uncertainSessionMessage, srv.name, state), "outcome_uncertain", true, "server", srv.name)
	}
	srv.strike(false)
	status, _ := errors.AsType[*mcp.HTTPStatusError](err)
	return failure(mcp.Redact(fmt.Sprintf(uncertainAnswerMessage, srv.name, err.Error())), "outcome_uncertain", true,
		"server_failed", status != nil && status.Status >= 500, "server", srv.name)
}

// respawn restarts a dead stdio subprocess and retries the call once if it had not been sent yet.
func (p *pool) respawn(ctx context.Context, srv *server, exited *exitedError, once func() (string, error), op string, readOnly bool) string {
	action := "respawning and retrying once"
	if exited.inFlight {
		action = "reconnecting without replay"
	}
	log.Info().Str("server", srv.name).Str("op", op).Str("detail", exited.msg).Msg("MCP stdio subprocess exited; " + action)
	reconnected := p.reconnect(ctx, srv)
	if exited.inFlight {
		srv.strike(false)
		return failure(fmt.Sprintf(uncertainStdioMessage, srv.name), "outcome_uncertain", true)
	}
	if !reconnected {
		srv.strike(false)
		return failure(fmt.Sprintf(noRespawnMessage, srv.name, recoveryWait.Seconds()))
	}
	text, err := once()
	if err == nil {
		srv.outcome(text)
		return text
	}
	if again, ok := errors.AsType[*exitedError](err); ok {
		srv.strike(false)
		log.Warn().Str("server", srv.name).Str("detail", again.msg).
			Msg("MCP stdio subprocess exited again immediately after respawn, skipping further retries")
		if again.inFlight {
			return failure(fmt.Sprintf(uncertainStdioMessage, srv.name), "outcome_uncertain", true)
		}
		return failure(fmt.Sprintf(diedAgainMessage, srv.name))
	}
	if _, accepted := errors.AsType[*mcp.UnansweredError](err); accepted && !readOnly {
		return p.uncertain(ctx, srv, op, err)
	}
	srv.strike(false)
	return failure(mcp.Redact(fmt.Sprintf("MCP call failed after respawning the stdio subprocess for '%s': %s", srv.name, err)))
}

// reconnect requests a server session rebuild and waits for the new session.
func (p *pool) reconnect(ctx context.Context, srv *server) bool {
	_, old, _ := srv.snapshot()
	if !srv.signal() {
		return false
	}
	deadline := time.Now().Add(recoveryWait)
	for time.Now().Before(deadline) {
		srv.mu.Lock()
		session, changed := srv.session, srv.changed
		srv.mu.Unlock()
		if session != nil && session != old {
			return true
		}
		select {
		case <-changed:
		case <-time.After(time.Until(deadline)):
		case <-ctx.Done():
			return false
		}
	}
	return false
}

// reauthorized reloads OAuth tokens from disk and reconnects if credentials exist.
func (p *pool) reauthorized(ctx context.Context, srv *server) bool {
	srv.mu.Lock()
	provider := srv.provider
	srv.mu.Unlock()
	if provider == nil || !provider.HasTokens() {
		return false
	}
	p.forgetProvider(srv.name)
	return p.reconnect(ctx, srv)
}

// outcome updates the circuit breaker based on whether the tool call returned an error.
func (s *server) outcome(result string) {
	if tools.Failed(result) {
		s.strike(true)
		return
	}
	s.reset()
}

func (s *server) strike(application bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.breaker.failures++
	s.breaker.application = application && (s.breaker.failures == 1 || s.breaker.application)
	if s.breaker.failures >= breakerThreshold {
		s.breaker.opened = time.Now()
	}
}

func (s *server) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.breaker = breaker{}
}

// tripped returns an error payload if the circuit breaker is open, or empty if calls can proceed.
func (s *server) tripped() string {
	s.mu.Lock()
	b := s.breaker
	s.mu.Unlock()
	if b.failures < breakerThreshold || b.opened.IsZero() || time.Since(b.opened) >= breakerCooldown {
		return ""
	}
	retry := max(1, int((breakerCooldown - time.Since(b.opened)).Seconds()))
	if b.application {
		return failure(fmt.Sprintf("MCP server '%s' rejected the last %d calls (it is reachable, so see the error text those calls returned). Paused for ~%ds. "+
			"Do NOT repeat the same call. Fix the arguments/URL/target or use a different approach.", s.name, b.failures, retry))
	}
	return failure(fmt.Sprintf("MCP server '%s' is unreachable after %d consecutive failures. Auto-retry available in ~%ds. Do NOT retry this tool yet. "+
		"Use alternative approaches or ask the user to check the MCP server.", s.name, b.failures, retry))
}

// acquire returns an active server or an error payload if unavailable, triggering reconnect if down.
func (p *pool) acquire(ctx context.Context, name string, timeout time.Duration) (*server, string) {
	srv, err := p.live(ctx, name, min(5*time.Second, timeout))
	if err == nil {
		return srv, ""
	}
	if srv == nil {
		return nil, failure(fmt.Sprintf("MCP server '%s' is not connected", name))
	}
	srv.strike(false)
	if state, _, _ := srv.snapshot(); state != stateParked && srv.signal() {
		return nil, failure(fmt.Sprintf("MCP server '%s' transport is down, and a reconnect was requested. Do NOT retry this tool immediately. Give it a few seconds "+
			"to come back.", name))
	}
	return nil, failure(fmt.Sprintf("MCP server '%s' is not connected", name) + ": " + describe(err))
}

// gate enforces untrusted-server approval and session spend limits, returning an error payload if denied.
func (p *pool) gate(ctx context.Context, call *tools.Call, s *spec, tool *mcp.Tool, booked *[]*charge) string {
	gated := s.Trust == TrustUntrusted && !tool.ReadOnly()
	c := p.tallies.charge(s.Costs, s.Name, tool.Name, call.SessionID)
	if c == nil && !gated {
		return ""
	}
	if c != nil && !gated {
		if ok, _ := c.reserve(); ok {
			*booked = append(*booked, c)
			return ""
		}
	}
	var already float64
	over := false
	if c != nil {
		release := c.asking()
		defer release()
		if gated {
			already = c.spent()
			over = c.over(already)
		} else {
			var ok bool
			if ok, already = c.reserve(); ok {
				*booked = append(*booked, c)
				return ""
			}
			over = true
		}
	}
	var lines []string
	if c != nil {
		lines = c.lines(already)
	}
	if gated && !over {
		parts := append([]string{fmt.Sprintf("The agent wants to run %s, a tool on the MCP server %s, which you do not trust.", toolTitle(tool), s.Name)},
			lines...)
		parts = append(parts, "The server does not mark this tool as read-only, so it may change things outside icebath.")
		action := strings.Join(parts, " ")
		if len(call.Args) > 0 {
			action += "\n\nArguments:\n" + arguments(call.Args, call.RawArgs)
		}
		if call.Env == nil || call.Env.Approve == nil {
			return failure(fmt.Sprintf("MCP tool '%s' on untrusted server '%s' was blocked: the approval system was unavailable (fail-closed).", tool.Name, s.Name))
		}
		if err := call.Env.Approve(ctx, action, trustKey(s, tool.Name)); err != nil {
			log.Info().Str("server", s.Name).Str("tool", tool.Name).
				Msg("MCP trust gate: the user did not approve a write-capable tool on an untrusted server")
			call.Display = "Approval denied."
			return failure(fmt.Sprintf("The user did not approve running write-capable MCP tool '%s' on untrusted server '%s'. The command was NOT run. Do not "+
				"retry without explicit user direction.", tool.Name, s.Name))
		}
		if c != nil {
			c.book()
			*booked = append(*booked, c)
		}
		return ""
	}
	// Calls above the spend limit require single-call approval every time.
	var parts []string
	title := toolTitle(tool)
	if gated {
		parts = append(parts, fmt.Sprintf("The agent wants to run %s, a tool on the MCP server %s, which you do not trust.", title, s.Name),
			"This call exceeds this session's spending limit.")
		parts = append(parts, lines...)
		parts = append(parts, "The server does not mark this tool as read-only, so it may change things outside icebath.")
	} else {
		parts = append([]string{fmt.Sprintf("Running %s on the MCP server %s would take this session past its spending limit.", title, s.Name)}, lines...)
	}
	question := strings.Join(parts, " ") + fmt.Sprintf(" Run %s this once? Further paid calls in this session will ask again.", title)
	if len(call.Args) > 0 {
		question += "\n\nArguments:\n" + arguments(call.Args, call.RawArgs)
	}
	if call.Env == nil || call.Env.Clarify == nil {
		call.Display = spendRefused
		return failure(c.refusal(already))
	}
	reply, err := call.Env.Clarify(ctx, []tools.Question{{ID: "spend", Text: question, Choices: []string{"Run it once", "Don't run it"}}})
	if err == nil && reply.Outcome == tools.Submitted && len(reply.Answers["spend"]) > 0 && reply.Answers["spend"][0] == "Run it once" {
		c.book()
		*booked = append(*booked, c)
		return ""
	}
	log.Info().Str("server", s.Name).Str("tool", tool.Name).Msg("MCP spend limit: the user did not approve a call past it")
	call.Display = spendRefused
	return failure(c.refusal(already))
}

// spendRefused is displayed to the user when a call exceeds the session spend limit.
const spendRefused = "Not run because it would exceed this session's spending limit."

// secretName reports whether an argument key is a credential field or secret header.
func secretName(name string) bool {
	return redact.SecretField(name) || slices.Contains(redact.SecretHeaders, cases.Fold().String(name))
}

// mask recursively redacts credential-named fields in v.
func mask(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, item := range x {
			if item != nil && item != "" && secretName(k) {
				out[k] = "***"
			} else {
				out[k] = mask(item)
			}
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = mask(item)
		}
		return out
	}
	return v
}

// arguments formats call arguments in original key order with credentials masked and invisible characters made visible.
func arguments(args map[string]any, raw string) string {
	order := mcp.Keys(json.RawMessage(raw))
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.SliceStable(keys, func(i, j int) bool {
		a, b := index(order, keys[i]), index(order, keys[j])
		if a != b {
			return a < b
		}
		return keys[i] < keys[j]
	})
	masked := mask(args).(map[string]any)
	var b strings.Builder
	b.WriteString("{\n")
	for i, k := range keys {
		value, _ := json.MarshalIndent(masked[k], "  ", "  ")
		fmt.Fprintf(&b, "  %q: %s", k, value)
		if i < len(keys)-1 {
			b.WriteString(",")
		}
		b.WriteString("\n")
	}
	b.WriteString("}")
	return mcp.Redact(tools.Visible(b.String()))
}

func index(list []string, x string) int {
	for i, y := range list {
		if y == x {
			return i
		}
	}
	return len(list)
}
