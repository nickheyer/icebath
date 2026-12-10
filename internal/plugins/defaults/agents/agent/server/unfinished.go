package server

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/transport"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What the turn does after a reply was weighed for being left unfinished
type unfinishedStep int

const (
	// The reply was not left unfinished, and goes on to the turn's other checks
	unfinishedKept unfinishedStep = iota
	// The model is asked to go on from it
	unfinishedAgain
	// A fallback model took over from a model that kept answering with reasoning alone, which takes no step of the turn's own
	unfinishedSwitched
	// The turn ended on it
	unfinishedDone
)

const (
	// Replies of reasoning alone in a row after which a fallback model takes over
	unfinishedStalls = 3
	// Why a turn ended on a reply its model left unfinished however often it was asked to go on
	unfinishedExit = "incomplete_exhausted"
)

// The replies of a turn that its model left unfinished: how many came, and how many in a row held reasoning alone. cont is the turn's
// continuation, whose next request asks for more room and no reasoning after a reply that ran out of output before it wrote any text
type unfinishing struct {
	tries, streak int
	cont          *continuation
}

// Answers a reply its model left unfinished with no call, such as one of reasoning or commentary alone. The reply is kept when it holds
// text, reasoning or a record of the provider's, in place of the last row when that is the same unfinished reply again, the records of
// both merged, as that row may hold the only checkpoint of the provider's compaction. Three replies of reasoning alone in a row hand the
// turn to a fallback model not tried yet. Otherwise the model is asked to go on while the turn had fewer than three such replies, and for
// as long as it answers with reasoning alone: the nudge to answer follows a reply of the model's once a bare retry would send the same
// request again, and a reply that ran out of output before it wrote any text has the next request ask for more room and no reasoning.
// Past that the turn ends on the reply. Any other reply goes on to the turn's other checks
func (a *Agent) unfinished(ctx context.Context, store sessions.Store, r *run, settings *config.Config, th *turning, u *unfinishing,
	route provider.Route, response *provider.Response, reply *sessionsv1.Message, history []*sessionsv1.Message) (unfinishedStep, error) {
	if len(reply.GetToolCalls()) > 0 || response.FinishReason != "incomplete" {
		return unfinishedKept, nil
	}
	u.tries++
	n := u.tries
	// The session keeps the reply as it keeps any, masked, with the reason it ended, which the next reply is matched against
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
			a.tell(r, "⚠ The model keeps answering with reasoning alone, so a fallback model takes over.")
			failed := &provider.APIError{Provider: route.Provider, Model: route.Model, Kind: provider.ErrEmptyResponse,
				Reason: provider.ReasonIncomplete, Own: true, Message: "The model kept answering with reasoning alone."}
			if a.failover(ctx, r, settings, route, failed, "the model kept answering with reasoning alone") {
				log.Warn().Str("session", r.sessionID()).Str("model", route.Model).Str("provider", route.Provider).
					Msgf("Reasoning-only stall after %d attempts, switched to a fallback model", stalled)
				return unfinishedSwitched, nil
			}
		}
		log.Warn().Str("session", r.sessionID()).Str("model", route.Model).Str("provider", route.Provider).
			Msgf("Reasoning-only stall after %d attempts and no fallback model left, ending the turn", stalled)
		a.tell(r, fmt.Sprintf("The model answered with reasoning alone %s in a row, and no fallback model is left to take over.",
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
		// A reply the next request would not carry, or a second one, would have the model sent the same request again, so the nudge goes
		// with it. Only after a reply of the model's, so the session never holds two messages of the user in a row
		if (!written && !holdsCarrier(reply) || n >= 2) && last != nil && last.GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
			if err := a.append(store, r, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: unfinishedNudge, Display: "hidden",
				Category: scaffoldRow}); err != nil {
				return unfinishedKept, err
			}
		}
		// The same output limit and reasoning would spend the output the same way again
		if !written && response.Exhausted && u.cont != nil {
			output := 0
			if response.Usage != nil {
				output = int(response.Usage.Output)
			}
			u.cont.noThinking = true
			u.cont.boost = boosted(0, cmp.Or(a.ownCap(r, route), output, boostBase), a.facts(ctx, settings, route).MaxOutput, n)
		}
		log.Info().Str("session", r.sessionID()).Str("model", route.Model).
			Msgf("The model left its reply unfinished, asking it to continue (%d/%d, %d with reasoning alone in a row)", n, unfinishedRetries,
				u.streak)
		if alone {
			a.tell(r, fmt.Sprintf("The model answered with reasoning alone, so it is asked to continue, %d of %d.", u.streak, unfinishedStalls))
		} else {
			a.tell(r, fmt.Sprintf("The model left its reply unfinished, so it is asked to continue, %d of %d.", n, unfinishedRetries-1))
		}
		return unfinishedAgain, nil
	}
	log.Warn().Str("session", r.sessionID()).Str("model", route.Model).Str("provider", route.Provider).
		Msgf("Response remained incomplete after %d continuation attempts, keeping the partial response", n-1)
	a.tell(r, fmt.Sprintf("The model's reply stayed unfinished after %s to continue it, so the partial reply is kept.", strs.Count(n-1, "try")))
	if _, err := a.keepUnfinished(ctx, store, r, settings, th, route, reply, last, true); err != nil {
		return unfinishedKept, err
	}
	u.tries, u.streak = 0, 0
	th.exit = unfinishedExit
	return unfinishedDone, nil
}

// Stores the unfinished reply, as the turn's answer when it ends on it, and gives the session's last row after it. A reply that is the
// last row's unfinished reply again takes that row's place: it is stored with the records of both merged, the row before is marked
// rewound and the windows stop showing it, so the model is sent the reply once and the only checkpoint of the provider's compaction stays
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
		// The row it takes the place of was shown as it was, or withheld for the hooks of a held turn to rewrite
		merged.Display = last.GetDisplay()
		err = a.append(store, r, merged)
	}
	if err != nil {
		return last, err
	}
	if err := a.retire(store, r, last); err != nil {
		return merged, err
	}
	log.Debug().Str("session", r.sessionID()).Int64("row", last.GetId()).Msg("An unfinished reply repeated the row before, which it replaced")
	return merged, nil
}

// retire marks a row rewound once the message that takes its place was stored, and the windows stop showing it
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

// Whether the row is the same unfinished reply as the new one: a stored reply of the model that ended unfinished, whose text the windows
// show as it works is the new one's, or with no such text on either, whose text and reasoning are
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

// Text of a reply the windows show while the model works: its commentary when it wrote any, otherwise its text without reasoning
func unfinishedText(m *sessionsv1.Message) string {
	if said := m.GetCommentary(); len(said) > 0 {
		return strings.TrimSpace(transport.StripReasoning(strings.Join(said, "\n\n")))
	}
	return strings.TrimSpace(transport.StripReasoning(m.GetText()))
}
