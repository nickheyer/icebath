package api

import (
	"context"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

type checkingBot struct {
	*mockBots
	host   *API
	active int
}

func (b *checkingBot) BotTurn(context.Context, *config.Config, string, string, tools.Author, time.Duration) (BotReceipt, bool, error) {
	b.active, _ = b.host.Attached()
	return BotReceipt{Status: BotSettled}, true, nil
}

func TestBotDeliveryKeepsTheAPIActive(t *testing.T) {
	a, cfg, _, _ := answering(t)
	bot := &checkingBot{mockBots: &mockBots{}, host: a}
	a.Register(bot)
	started := time.Now()
	if _, _, ours, err := a.botAdmit(t.Context(), cfg, "bot", asking{text: "Hello"}, botWait); err != nil || !ours {
		t.Fatalf("Bot delivery returned %v, %v", ours, err)
	}
	if active, last := a.Attached(); bot.active < 1 || active != 0 || last.Before(started) {
		t.Fatalf("active during delivery = %d, after = %d, last activity = %v", bot.active, active, last)
	}
}
