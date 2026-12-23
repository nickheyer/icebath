package api

import (
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/api"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/relay"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/server"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// BotChat answers a session create that names the Bot Session title for cfg's profile: it returns the Bot Session, created the way a
// delivery creates it, or the create fields it refuses because the Bot Session runs on the profile's own model and prompt.
func (s served) BotChat(ctx context.Context, cfg *config.Config, fields []string) (*sessionsv1.Session, []string, error) {
	return s.verbs.BotChat(ctx, server.From{Profile: cfg.Profile(), Scoped: true}, fields)
}

// BotTurn admits text sent to a session's chat route through the bot delivery door when the session is cfg's profile's Bot Session or one
// of its continuations, attributed to author, and waits up to wait for the outcome (wait 0 admits only). It reports false when the session
// is not the Bot Session. A refused delivery, or a message the bots plugin refuses to admit, is a receipt with status refused and the
// refusal code as its reason; the error is only for a failure to read or write the delivery store.
func (s served) BotTurn(ctx context.Context, cfg *config.Config, session, text string, author tools.Author, wait time.Duration) (api.BotReceipt,
	bool, error) {
	d, ok, err := s.verbs.BotTurn(ctx, server.From{Profile: cfg.Profile(), Scoped: true}, session, text, author, wait)
	if code := server.Code(err); code != "" && ok {
		return api.BotReceipt{Session: session, Status: mail.Refused, Reason: code, Error: err.Error()}, true, nil
	}
	if err != nil || !ok {
		return api.BotReceipt{}, ok, err
	}
	return receipt(d), true, nil
}

// BotWait waits up to wait for the delivery to end and returns its receipt.
func (s served) BotWait(ctx context.Context, cfg *config.Config, delivery string, wait time.Duration) (api.BotReceipt, error) {
	d, err := s.verbs.Message(ctx, server.From{Profile: cfg.Profile(), Scoped: true}, delivery, min(wait, relay.MostWait))
	if err != nil {
		return api.BotReceipt{}, err
	}
	return receipt(d), nil
}

// BotStop cancels a queued or running delivery and returns its receipt; a delivery that already ended answers with its final receipt.
func (s served) BotStop(ctx context.Context, cfg *config.Config, delivery, why string) (api.BotReceipt, error) {
	d, err := s.verbs.Stop(ctx, server.From{Profile: cfg.Profile(), Scoped: true}, delivery, why)
	if err != nil && (d.ID == "" || !mail.Ended(d.Status)) {
		return api.BotReceipt{}, err
	}
	return receipt(d), nil
}

// receipt converts a delivery into the receipt the sessions HTTP API reports.
func receipt(d mail.Delivery) api.BotReceipt {
	return api.BotReceipt{Delivery: d.ID, Session: d.Session, Status: d.Status, Reason: d.Reason, Error: d.Error, Reply: d.Reply,
		Silent: d.Silent}
}
