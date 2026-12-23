package doctor

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/relay"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Duration before an unclaimed queued message is flagged by doctor.
const unattended = 2 * time.Minute

// checks implements doctor diagnostics for bot message storage, Bot Sessions, and peer bots.
type checks struct {
	store *mail.Store
	bots  *roster.Roster
	relay *relay.Relay
}

func Register(registry *doctor.Registry, store *mail.Store, bots *roster.Roster, messages *relay.Relay) {
	registry.Register(checks{store: store, bots: bots, relay: messages})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "bots.messages", Title: "Bot messages", Area: doctor.AreaChats, Order: 50, Run: c.messages},
		{Name: "bots.chat", Title: "Bot Session", Area: doctor.AreaChats, Order: 51, Run: c.chat},
		{Name: "bots.peers", Title: "Peer bots", Area: doctor.AreaChats, Order: 52, Reach: doctor.Online, Run: c.peers},
	}
}

// messages checks bot mail store readability, stalled deliveries, and recent ambiguous outcomes.
func (c checks) messages(ctx context.Context, _ *config.Config) ([]doctor.Finding, error) {
	kept, err := c.store.Count(ctx)
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "Bot messages cannot be read", Detail: doctor.Said(err),
			Fix: "Check that " + c.store.Folder() + " is readable and writable by your user and has free disk space.",
			Key: "unreadable"}}, nil
	}
	findings := []doctor.Finding{{Status: doctor.Good, Text: "Bot messages are readable", Detail: strs.Count(int(kept), "message") +
		" stored in " + c.store.Path(), Key: "read"}}
	going, err := c.store.List(ctx, mail.Filter{Statuses: []string{mail.Queued, mail.Running}, Limit: 500})
	if err != nil {
		return nil, err
	}
	now := time.Now()
	stuck := 0
	for _, d := range going {
		if !d.Held(now) && now.Sub(d.Updated) > unattended {
			stuck++
		}
	}
	if stuck > 0 {
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "Bot messages are queued with no icebath process claiming them",
			Detail: strs.Count(stuck, "message"),
			Fix:    "Start the bots service with /services up bots to process them. Run /bots messages to list them.",
			Key:    "unattended"})
	}
	unknown, err := c.store.List(ctx, mail.Filter{Statuses: []string{mail.Ambiguous}, Limit: 500})
	if err != nil {
		return nil, err
	}
	recent := 0
	for _, d := range unknown {
		if now.Sub(d.Ended) < 24*time.Hour {
			recent++
		}
	}
	if recent > 0 {
		findings = append(findings, doctor.Finding{Status: doctor.Note, Text: "Some bot messages from the last 24 hours have an unknown " +
			"outcome", Detail: strs.Count(recent, "message"), Fix: "Run /bots messages to inspect the reasons. Check the Bot Session " +
			"before resending to avoid duplicates.", Key: "unknown"})
	}
	return findings, nil
}

// chat checks the profile's Bot Session readiness, teammate prompt currency, and loop guard status.
func (c checks) chat(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	name := cfg.Profile()
	bot, ok := c.bots.Here(name)
	if !ok {
		return nil, nil
	}
	chat, err := c.relay.Chat(ctx, name, false)
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The Bot Session for @" + bot.Handle + " cannot be read", Detail: doctor.Said(err),
			Fix: "Check the profile's session storage in /doctor sessions.", Key: "unreadable"}}, nil
	}
	if chat == nil {
		return []doctor.Finding{{Status: doctor.Note, Text: "@" + bot.Handle + " has no Bot Session yet",
			Detail: "Created on first message", Key: "none"}}, nil
	}
	findings := []doctor.Finding{{Status: doctor.Good, Text: "The Bot Session for @" + bot.Handle + " is ready", Detail: chat.GetId(),
		Key: "ready"}}
	ruled, err := c.relay.Ruled(ctx, name)
	if err != nil {
		return nil, err
	}
	if !ruled {
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "The session prompt for @" + bot.Handle +
			" has outdated teammate information", Fix: "It refreshes within 30 seconds while icebath runs. Run Repair to refresh it on the next message.", Key: "teammates", Repair: func(ctx context.Context) (string, error) {
			if err := c.relay.Rule(ctx, name); err != nil {
				return "", err
			}
			return "The bot's session prompt will refresh on the next message.", nil
		}})
	}
	standing, err := c.store.Standing(ctx, name)
	if err != nil {
		return nil, err
	}
	if !standing.Paused.IsZero() {
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "The loop guard for @" + bot.Handle +
			" is rejecting bot messages", Detail: "until " + standing.Paused.Local().Format("15:04"),
			Fix: "Send instructions in its Bot Session, or lift the pause with /bots unpause " + bot.Handle + ".", Key: "paused",
			Repair: func(ctx context.Context) (string, error) {
				if _, err := c.store.Unpause(ctx, name); err != nil {
					return "", err
				}
				return "The loop guard accepts messages from bots again.", nil
			}})
	}
	return findings, nil
}

// peers checks whether configured peers report their available bots.
func (c checks) peers(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if len(c.bots.Peers(cfg)) == 0 {
		return nil, nil
	}
	abroad, unreached := c.bots.Abroad(ctx, cfg)
	var findings []doctor.Finding
	for _, peer := range unreached {
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "Bots on peer " + peer.Peer + " cannot be read",
			Detail: strs.Line(peer.Why), Fix: "Check the peer address and key in /peers, and verify it runs an icebath version with bots.",
			Key: peer.Peer})
	}
	if len(findings) == 0 {
		handles := make([]string, len(abroad))
		for i, bot := range abroad {
			handles[i] = "@" + bot.Handle
		}
		findings = append(findings, doctor.Finding{Status: doctor.Good, Text: fmt.Sprintf("Peers report %s", strs.Count(len(abroad),
			"bot")), Detail: strings.Join(handles, ", "), Key: "read"})
	}
	return findings, nil
}
