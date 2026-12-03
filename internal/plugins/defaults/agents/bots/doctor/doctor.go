package doctor

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/relay"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How long a message may wait with no icebath taking it up before the doctor says so
const unattended = 2 * time.Minute

// What the doctor checks of the bots: that their messages read and none waits with nothing taking it up, that the Bot Session of the bot of
// the profile knows its teammates as they stand and takes the messages of bots, and that the bots of its peers can be read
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
		{Name: "bots.messages", Title: "Messages of the bots", Area: doctor.AreaChats, Order: 50, Run: c.messages},
		{Name: "bots.chat", Title: "Bot Session", Area: doctor.AreaChats, Order: 51, Run: c.chat},
		{Name: "bots.peers", Title: "Bots of the peers", Area: doctor.AreaChats, Order: 52, Reach: doctor.Online, Run: c.peers},
	}
}

// Whether the messages of the bots read, and whether some wait with no icebath taking them up, or ended not knowing what came of them
func (c checks) messages(ctx context.Context, _ *config.Config) ([]doctor.Finding, error) {
	kept, err := c.store.Count(ctx)
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The messages of the bots can't be read", Detail: doctor.Said(err),
			Fix: "Check that the folder " + c.store.Folder() + " can be read and written by your user, and that its disk has room.",
			Key: "unreadable"}}, nil
	}
	findings := []doctor.Finding{{Status: doctor.Good, Text: "The messages of the bots read", Detail: strs.Count(int(kept), "message") +
		" kept in " + c.store.Path(), Key: "read"}}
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
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "Messages of the bots wait with no icebath taking them up",
			Detail: strs.Count(stuck, "message"),
			Fix:    "Start icebath server, or open icebath, so they are delivered. /bots messages lists them.", Key: "unattended"})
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
		findings = append(findings, doctor.Finding{Status: doctor.Note, Text: "Messages of the bots ended in the last day with what came of " +
			"them not known", Detail: strs.Count(recent, "message"), Fix: "/bots messages lists them; each says why. Send one again only " +
			"once its Bot Session shows it got no answer.", Key: "unknown"})
	}
	return findings, nil
}

// Whether the Bot Session of the bot of the profile is marked as one, knows its teammates as they stand, and takes the messages of bots
func (c checks) chat(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	name := cfg.Profile()
	bot, ok := c.bots.Here(name)
	if !ok {
		return nil, nil
	}
	chat, err := c.relay.Chat(ctx, name, false)
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The Bot Session of @" + bot.Handle + " can't be read", Detail: doctor.Said(err),
			Fix: "Check the session storage of the profile in /doctor sessions.", Key: "unreadable"}}, nil
	}
	if chat == nil {
		return []doctor.Finding{{Status: doctor.Note, Text: "@" + bot.Handle + " has no Bot Session yet",
			Detail: "its first message makes one", Key: "none"}}, nil
	}
	findings := []doctor.Finding{{Status: doctor.Good, Text: "The Bot Session of @" + bot.Handle + " is ready", Detail: chat.GetId(),
		Key: "ready"}}
	ruled, err := c.relay.Ruled(ctx, name)
	if err != nil {
		return nil, err
	}
	if !ruled {
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "The prompt of the Bot Session of @" + bot.Handle +
			" does not hold its teammates as they stand", Fix: "It is built again within half a minute while icebath runs; repair has it " +
			"built again at its next message now.", Key: "teammates", Repair: func(ctx context.Context) (string, error) {
			if err := c.relay.Rule(ctx, name); err != nil {
				return "", err
			}
			return "The prompt of the Bot Session is built again at its next message.", nil
		}})
	}
	standing, err := c.store.Standing(ctx, name)
	if err != nil {
		return nil, err
	}
	if !standing.Paused.IsZero() {
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "The loop guard of @" + bot.Handle +
			" refuses the messages of bots", Detail: "until " + standing.Paused.Local().Format("15:04"),
			Fix: "Say in its Bot Session what the bots should do, or lift the pause with /bots unpause " + bot.Handle + ".", Key: "paused",
			Repair: func(ctx context.Context) (string, error) {
				if _, err := c.store.Unpause(ctx, name); err != nil {
					return "", err
				}
				return "The loop guard lets the messages of bots in again.", nil
			}})
	}
	return findings, nil
}

// Whether the peers of the profile tell what bots they have
func (c checks) peers(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if len(c.bots.Peers(cfg)) == 0 {
		return nil, nil
	}
	abroad, unreached := c.bots.Abroad(ctx, cfg)
	var findings []doctor.Finding
	for _, peer := range unreached {
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "The bots of the peer " + peer.Peer + " can't be read",
			Detail: strs.Line(peer.Why), Fix: "Check its address and key in /peers, and that it runs a version of icebath with bots.",
			Key: peer.Peer})
	}
	if len(findings) == 0 {
		handles := make([]string, len(abroad))
		for i, bot := range abroad {
			handles[i] = "@" + bot.Handle
		}
		findings = append(findings, doctor.Finding{Status: doctor.Good, Text: fmt.Sprintf("The peers tell of %s", strs.Count(len(abroad),
			"bot")), Detail: strings.Join(handles, ", "), Key: "read"})
	}
	return findings, nil
}
