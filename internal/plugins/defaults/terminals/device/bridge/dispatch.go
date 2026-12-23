package bridge

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	devicev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/device/v1"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
)

// Results a device="user" call gets when nothing may run on the user's computer.
const (
	notConnectedError = "The user's computer is not connected right now: the app that offers it must be open, with execution on that computer " +
		`turned on, and connected to this chat. Ask the user to open it, or use device="agent".`
	withdrawnError = "The user turned off execution on their computer in their app, so nothing can run there right now. Tell them they can " +
		`turn it back on in the app's settings, or use device="agent".`
	unreachedError = "The user's computer cannot be reached from this call, so nothing ran there. Tell the user the server did not route " +
		`the call to their computer, or use device="agent".`
	movedError = "The user moved this chat to another computer they own after this turn began, so nothing ran. Tell the user, and act " +
		`on that computer in your next turn, or use device="agent".`
)

// failure is the result of a device="user" call that did not run.
func failure(message string) string {
	return tools.JSON(map[string]any{"success": false, "error": message})
}

// Route runs one device="user" tool call on the user's computer. The device argument is already removed and next runs the same tool
// handler. The session's device must be connected and the user must allow the action: a live session grant is reused, otherwise the
// client is asked with summary and detail, which show every hidden or control character as a visible escape. The call then runs bound
// to the device environment, so the terminal and every file tool act through the device's shell. A once grant is released when the
// call ends, unless a background process the call started still runs and its output is read under the grant later. screen marks a tool
// that drives the computer's desktop, which only a device that can do so takes.
func (b *Bridge) Route(ctx context.Context, call *tools.Call, screen bool, summary, detail string, next func(ctx context.Context) string) string {
	if call.Env == nil || call.Env.Config == nil {
		return tools.ErrorResult(fmt.Errorf(`device="user" is not available for %s here. Use device="agent".`, call.Name))
	}
	cfg := call.Env.Config
	profile := cfg.Profile()
	parent := ""
	if call.Env.Delegated != nil {
		parent = call.Env.Delegated.Parent
	}
	route := b.route(profile, call.SessionID, parent)
	if route == nil || screen && !route.Device().ComputerUse || tools.HostedProfile(cfg) || call.Env.Device == nil {
		return tools.ErrorResult(fmt.Errorf(`device="user" is not available for %s in this session: none of the user's computers is `+
			`connected to it. Use device="agent".`, call.Name))
	}
	// The turn's tools and prompt describe one computer: a call never reaches another one the session moved to after the turn began.
	if route.Device().ID != call.Env.Device.ID {
		return failure(movedError)
	}
	// Off is answered here, before any request reaches the client.
	if route.Withdrawn() {
		return failure(withdrawnError)
	}
	if !route.Connected() {
		return failure(notConnectedError)
	}
	b.mu.Lock()
	key := route.device.ID + ":" + route.key.session
	b.mu.Unlock()
	b.bindEnv(profile, key, route)
	grant, once, refusal := route.authorize(ctx, call.Name, summary, detail, call.ToolCallID)
	if refusal != "" {
		return refusal
	}
	var mu sync.Mutex
	var renewed []string
	held := &callGrant{grant: grant, active: true}
	held.again = func(ctx context.Context) string {
		fresh, freshOnce, refusal := route.authorize(ctx, call.Name, summary, detail, call.ToolCallID)
		if refusal != "" {
			return ""
		}
		if freshOnce {
			mu.Lock()
			renewed = append(renewed, fresh)
			mu.Unlock()
		}
		return fresh
	}
	ctx = withBinding(ctx, &binding{profile: profile, key: key, route: route, call: held})
	settle := func(keep bool) {
		held.end()
		mu.Lock()
		used := append([]string(nil), renewed...)
		mu.Unlock()
		if once {
			used = append([]string{grant}, used...)
		}
		for _, g := range used {
			if keep {
				route.grants.keepForBackground(g)
			} else {
				route.release(g)
			}
		}
	}
	// The environment the call will use must be the user's computer: a call meant for it never runs on the agent's machine.
	lease, err := b.terminal.Acquire(ctx, cfg, call.SessionID, call.Env.Cwd)
	if err != nil {
		settle(false)
		return failure("The user's computer could not be reached: " + err.Error())
	}
	reached := lease.Backend.Bound && lease.Backend.Name == Name
	lease.Release()
	if !reached {
		settle(false)
		log.Error().Str("tool", call.Name).Str("backend", lease.Backend.Name).Msg("A device call was not routed to the user's computer")
		return failure(unreachedError)
	}
	before := b.running(call.SessionID)
	result := next(ctx)
	// A process the call left running (a background command, or a trailing & the terminal moved to the background) is polled and
	// stopped later under the call's grant, so the grant is kept whatever the arguments said.
	settle(b.startedBackground(cfg, call.SessionID, call.ToolCallID, before))
	return result
}

// running returns the IDs of session's background processes running now.
func (b *Bridge) running(session string) map[string]bool {
	ids := map[string]bool{}
	for _, view := range b.terminal.Jobs.Views(session) {
		if view.Status == "running" {
			ids[view.ID] = true
		}
	}
	return ids
}

// startedBackground reports whether a background process of session that call started, and that was not running before, still runs.
func (b *Bridge) startedBackground(cfg *config.Config, session, call string, before map[string]bool) bool {
	for _, view := range b.terminal.Jobs.Views(session) {
		if view.Status != "running" || before[view.ID] {
			continue
		}
		if job := b.terminal.Jobs.Get(cfg, session, view.ID); job != nil && job.Call == call {
			return true
		}
	}
	return false
}

// authorize returns the grant for one call and whether it covers that call alone, or the tool result that refuses the call.
func (r *Route) authorize(ctx context.Context, tool, summary, detail, callID string) (grant string, once bool, refusal string) {
	if grant := r.grants.sessionGrant(); grant != "" {
		return grant, false, ""
	}
	ask := authorizing(tool, summary, detail, callID)
	answer, err := r.ask(ctx, &devicev1.Ask{Request: &devicev1.Ask_Authorize{Authorize: ask}}, authorizeWait)
	if err != nil {
		if err.Code == 0 && !r.Connected() {
			return "", false, failure(notConnectedError)
		}
		return "", false, failure("The user's computer did not allow this action (" + err.Message + ").")
	}
	result := answer.GetAuthorize()
	if result == nil {
		return "", false, failure("The user's computer did not allow this action (its app gave no authorization).")
	}
	grant = result.GetGrant()
	if grant == "" || result.GetDenied() || utf8.RuneCountInString(grant) > grantMost {
		why := ""
		switch reason := result.GetReason(); {
		case reason == "off":
			why = " because execution on their computer is turned off in their app"
		case reason != "":
			why = " (" + told(reason, reasonMost) + ")"
		}
		return "", false, failure("The user declined to let you " + lowerFirst(ask.GetSummary()) + " on their computer" + why + ". Do not " +
			`retry the same action there unless the user asks. Ask them, or use device="agent".`)
	}
	if result.GetScope() == devicev1.Scope_SCOPE_SESSION {
		r.grants.keepSession(grant, result.GetExpiresInSeconds())
		return grant, false, ""
	}
	return grant, true, ""
}

// release drops a once grant when its call ends. A failure is left unanswered: the client forgets a once grant on its own when it
// expires.
func (r *Route) release(grant string) {
	ctx, cancel := context.WithTimeout(context.Background(), releaseWait)
	defer cancel()
	ask := &devicev1.Ask{Request: &devicev1.Ask_Release{Release: &devicev1.ReleaseRequest{Grant: grant}}}
	if _, err := r.ask(ctx, ask, releaseWait); err != nil {
		log.Debug().Str("reason", err.Message).Msg("Releasing a grant on the user's computer failed")
	}
}

// renewStanding asks the client for a fresh grant for work outside any tool call, a background command's polls and its kill, once the
// client forgot the last one. The grant is kept on the route. One ask is out at a time: a caller that waited behind another one takes
// the grant that one got. A user who declined, or let the consent prompt lapse, is not asked again until a call brings a grant or the
// device is declared again, so a background command's polls raise the prompt once and not on every tick.
func (r *Route) renewStanding(ctx context.Context) string {
	if r.Withdrawn() || !r.Connected() {
		return ""
	}
	r.grants.renewing.Lock()
	defer r.grants.renewing.Unlock()
	if standing := r.grants.standing(); standing != "" {
		return standing
	}
	if r.grants.declined() || ctx.Err() != nil {
		return ""
	}
	ask := authorizing("process_manage", "Keep checking on a background command already running on your computer", "", "")
	answer, err := r.ask(ctx, &devicev1.Ask{Request: &devicev1.Ask_Authorize{Authorize: ask}}, authorizeWait)
	if err != nil {
		// A prompt the user left unanswered for its whole wait counts as declined. An ask that was withdrawn with its command, or
		// that the app never took or dropped with its connection, says nothing about what the user wants.
		if err.Code != 0 || ctx.Err() == nil && r.Connected() {
			r.grants.refuse()
		}
		return ""
	}
	result := answer.GetAuthorize()
	grant := result.GetGrant()
	if result == nil || result.GetDenied() || grant == "" || utf8.RuneCountInString(grant) > grantMost {
		r.grants.refuse()
		return ""
	}
	if result.GetScope() == devicev1.Scope_SCOPE_SESSION {
		r.grants.keepSession(grant, result.GetExpiresInSeconds())
	} else {
		r.grants.keepForBackground(grant)
	}
	return grant
}

// authorizing returns the request that asks the client to allow one action. The tool, summary and detail come from the server's tools
// and the model, and allowing runs exactly what they describe, so every hidden or control character in them is revealed as a visible
// escape before they are cut to what the wire carries: a client in any language shows the user what they allow. hidden tells the
// client such characters were there, so its prompt can warn the user.
func authorizing(tool, summary, detail, callID string) *devicev1.AuthorizeRequest {
	shownTool, shownSummary, shownDetail := safetext.Reveal(tool), safetext.Reveal(summary), safetext.Reveal(detail)
	return &devicev1.AuthorizeRequest{Tool: clip(shownTool, toolMost), Summary: clipNoted(shownSummary, summaryMost),
		Detail: clipNoted(shownDetail, detailMost), ToolCallId: clip(callID, callIDMost),
		Hidden: shownTool != tool || shownSummary != summary || shownDetail != detail}
}

// clipNoted cuts text to limit characters, saying how much was left out.
func clipNoted(text string, limit int) string {
	count := utf8.RuneCountInString(text)
	if count <= limit {
		return text
	}
	return string([]rune(text)[:limit-80]) + "\n[" + strconv.Itoa(count-limit+80) + " more characters not shown]"
}

// lowerFirst lowercases the first letter of text.
func lowerFirst(text string) string {
	first, size := utf8.DecodeRuneInString(text)
	if size == 0 {
		return text
	}
	return string(unicode.ToLower(first)) + text[size:]
}
