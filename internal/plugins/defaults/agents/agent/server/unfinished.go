package server

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// unfinishedStep represents the turn action after evaluating an incomplete response.
type unfinishedStep int

const (
	// Response is not incomplete, so proceed to standard checks.
	unfinishedKept unfinishedStep = iota
	// Prompt the model to continue.
	unfinishedAgain
	// Switched to a fallback model after consecutive reasoning-only stalls (no turn step consumed).
	unfinishedSwitched
	// End the turn on this response.
	unfinishedDone
)

const (
	// Consecutive reasoning-only replies before failing over to a fallback model.
	unfinishedStalls = 3
	// Turn exit reason when incomplete continuations exhaust retries.
	unfinishedExit = "incomplete_exhausted"
)

// unfinishing tracks incomplete response retries and consecutive reasoning-only stalls within a turn.
// cont receives increased token limits and disabled reasoning when a request runs out of output before producing text.
type unfinishing struct {
	tries, streak int
	cont          *continuation
}

// unfinished handles responses ending with FinishReason="incomplete" and no tool calls.
// It persists non-empty responses (replacing duplicate prior incomplete rows while merging provider carriers),
// fails over after unfinishedStalls consecutive reasoning-only replies, or prompts continuation up to unfinishedRetries.
func (a *Agent) unfinished(ctx context.Context, store sessions.Store, r *run, settings *config.Config, th *turning, u *unfinishing,
	route provider.Route, response *provider.Response, reply *sessionsv1.Message, history []*sessionsv1.Message) (unfinishedStep, error) {
	if len(reply.GetToolCalls()) > 0 || response.FinishReason != "incomplete" {
		return unfinishedKept, nil
	}
	u.tries++
	n := u.tries
	// Redact and tag finish reason consistently for persistence and duplicate detection.
	reply.FinishReason = response.FinishReason
	reply.Text = terminal.RedactReply(settings, reply.GetText())
	reply.Reasoning = terminal.RedactReply(settings, reply.GetReasoning())
	written := strings.TrimSpace(reply.GetText()) != ""
	alone := strings.TrimSpace(transport.StripReasoning(reply.GetText())) == ""
	keep := written || strings.TrimSpace(reply.GetReasoning()) != "" || holdsCarrier(reply)
	if alone {
		u.streak++
	} else {
		u.streak = 0
	}
	var last *sessionsv1.Message
	if len(history) > 0 {
		last = history[len(history)-1]
	}
	switch {
	case alone && u.streak >= unfinishedStalls:
		stalled := u.streak
		if keep {
			if _, err := a.keepUnfinished(ctx, store, r, settings, th, route, reply, last, false); err != nil {
				return unfinishedKept, err
			}
		} else {
			r.restart()
		}
		u.tries, u.streak = 0, 0
		if a.fallbackLeft(r, settings) {
			a.warn(r, "The model kept returning only reasoning, so a fallback model takes over.")
			failed := &provider.APIError{Provider: route.Provider, Model: route.Model, Kind: provider.ErrEmptyResponse,
				Reason: provider.ReasonIncomplete, Own: true, Message: "The model kept returning only reasoning."}
			if a.failover(ctx, r, settings, route, failed, "model stalled returning only reasoning") {
				log.Warn().Str("session", r.sessionID()).Str("model", route.Model).Str("provider", route.Provider).
					Msgf("Reasoning-only stall after %d attempts, switched to fallback model", stalled)
				return unfinishedSwitched, nil
			}
		}
		log.Warn().Str("session", r.sessionID()).Str("model", route.Model).Str("provider", route.Provider).
			Msgf("Reasoning-only stall after %d attempts with no fallback left, ending turn", stalled)
		a.tell(r, fmt.Sprintf("The model returned only reasoning %s in a row, and no fallback model is available.",
			strs.Count(stalled, "time")))
		th.exit, th.final = unfinishedExit, ""
		return unfinishedDone, nil
	case n < unfinishedRetries || alone:
		if keep {
			stored, err := a.keepUnfinished(ctx, store, r, settings, th, route, reply, last, false)
			if err != nil {
				return unfinishedKept, err
			}
			last = stored
		} else {
			r.restart()
		}
		// Append a hidden prompt nudge after an assistant message when a plain retry would resend an identical request.
		if (!written && !holdsCarrier(reply) || n >= 2) && last != nil && last.GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
			if err := a.append(store, r, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: unfinishedNudge, Display: "hidden",
				Category: scaffoldRow}); err != nil {
				return unfinishedKept, err
			}
		}
		// Disable reasoning and raise output cap so the next attempt has room to produce text.
		if !written && response.Exhausted && u.cont != nil {
			output := 0
			if response.Usage != nil {
				output = int(response.Usage.Output)
			}
			u.cont.noThinking = true
			u.cont.boost = boosted(0, cmp.Or(a.ownCap(r, route), output, boostBase), a.facts(ctx, settings, route).MaxOutput, n)
		}
		log.Info().Str("session", r.sessionID()).Str("model", route.Model).
			Msgf("Incomplete response, requesting continuation (%d/%d, %d reasoning-only)", n, unfinishedRetries,
				u.streak)
		if alone {
			a.tell(r, fmt.Sprintf("The model returned only reasoning, so it is asked to continue (%d of %d).", u.streak, unfinishedStalls))
		} else {
			a.tell(r, fmt.Sprintf("The model left its reply incomplete, so it is asked to continue (%d of %d).", n, unfinishedRetries-1))
		}
		return unfinishedAgain, nil
	}
	log.Warn().Str("session", r.sessionID()).Str("model", route.Model).Str("provider", route.Provider).
		Msgf("Response remained incomplete after %d continuation attempts, keeping the partial response", n-1)
	a.tell(r, fmt.Sprintf("The reply stayed incomplete after %s, so the partial output is kept.", strs.Count(n-1, "continuation attempt")))
	if _, err := a.keepUnfinished(ctx, store, r, settings, th, route, reply, last, true); err != nil {
		return unfinishedKept, err
	}
	u.tries, u.streak = 0, 0
	th.exit = unfinishedExit
	return unfinishedDone, nil
}

// keepUnfinished persists an incomplete reply (or answers with it), replacing a matching prior incomplete row while merging carriers.
func (a *Agent) keepUnfinished(ctx context.Context, store sessions.Store, r *run, settings *config.Config, th *turning, route provider.Route,
	reply, last *sessionsv1.Message, answering bool) (*sessionsv1.Message, error) {
	if !sameUnfinished(last, reply) {
		if answering {
			return reply, a.answer(ctx, store, r, settings, reply)
		}
		words := heldInterim(r, settings, th, reply)
		if err := a.append(store, r, reply); err != nil {
			return reply, err
		}
		a.interim(ctx, settings, th, route, words)
		return reply, nil
	}
	merged := contexts.Copy(reply)
	merged.Carriers = a.transports.Merge(route, last.GetCarriers(), reply.GetCarriers())
	var err error
	if answering {
		err = a.answer(ctx, store, r, settings, merged)
	} else {
		// Preserve display visibility or held status from the replaced row.
		merged.Display = last.GetDisplay()
		err = a.append(store, r, merged)
	}
	if err != nil {
		return last, err
	}
	if err := a.retire(store, r, last); err != nil {
		return merged, err
	}
	log.Debug().Str("session", r.sessionID()).Int64("row", last.GetId()).Msg("Replaced duplicate incomplete row")
	return merged, nil
}

// retire deactivates row after its replacement is stored and notifies watchers to hide it.
func (a *Agent) retire(store sessions.Store, r *run, row *sessionsv1.Message) error {
	r.writing.Lock()
	_, err := store.Deactivate(a.ctx, r.sessionID(), row.GetId())
	r.writing.Unlock()
	if err != nil {
		return err
	}
	gone := contexts.Copy(row)
	gone.Display, gone.Removed = "hidden", true
	cfg := a.settings(r)
	r.mu.Lock()
	r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Changed{Changed: a.showMessage(cfg, gone)}})
	r.mu.Unlock()
	return nil
}

// sameUnfinished reports whether reply duplicates last (an incomplete assistant message with identical visible text or reasoning).
func sameUnfinished(last, reply *sessionsv1.Message) bool {
	if last == nil || last.GetId() <= 0 || last.GetRole() != sessionsv1.Role_ROLE_ASSISTANT || last.GetFinishReason() != "incomplete" {
		return false
	}
	was, now := unfinishedText(last), unfinishedText(reply)
	if was != "" || now != "" {
		return was == now
	}
	return last.GetText() == reply.GetText() && last.GetReasoning() == reply.GetReasoning()
}

// unfinishedText returns the visible text of a reply while working (commentary if present, otherwise text without reasoning).
func unfinishedText(m *sessionsv1.Message) string {
	if said := m.GetCommentary(); len(said) > 0 {
		return strings.TrimSpace(transport.StripReasoning(strings.Join(said, "\n\n")))
	}
	return strings.TrimSpace(transport.StripReasoning(m.GetText()))
}
