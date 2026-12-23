package server

import (
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/relay"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	botsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/bots/v1"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// Converts a time.Time to a protobuf Timestamp, returning nil when unset.
func stamp(at time.Time) *timestamppb.Timestamp {
	if at.IsZero() {
		return nil
	}
	return timestamppb.New(at)
}

// Converts a Listed bot entry to its protobuf representation, with reasons in said's language.
func toBot(said *lang.Language, listed Listed) *botsv1.Bot {
	bot := listed.Bot
	out := &botsv1.Bot{Handle: bot.Handle, Profile: bot.Profile, Peer: bot.Peer, Name: bot.Name, Title: bot.Title, Role: bot.Role,
		Description: bot.Description, Own: bot.Own, Teammate: bot.Teammate, Self: listed.Self, Link: bot.Link, LinkLabel: bot.LinkLabel,
		Online: bot.Online}
	if bot.Peer != "" || bot.Link != "" {
		return out
	}
	if listed.Chat != nil {
		out.Chat = &botsv1.Chat{Session: listed.Chat.GetId(), Active: listed.Chat.GetUpdated(), Messages: listed.Chat.GetMessages(),
			Busy: listed.Busy, Preview: listed.Preview, Title: listed.Chat.GetTitle(), State: listed.State}
	}
	if newest := listed.Newest; newest != nil {
		out.Newest = &botsv1.Chat{Session: newest.GetId(), Active: newest.GetUpdated(), Messages: newest.GetMessages(),
			Preview: newest.GetPreview(), Title: newest.GetTitle()}
	}
	out.Standing = &botsv1.Standing{Queued: int32(listed.Standing.Queued), Running: int32(listed.Standing.Running),
		Paused: stamp(listed.Standing.Paused), Working: listed.Working}
	if listed.Standing.Last != nil {
		out.Standing.Last = toMessage(said, *listed.Standing.Last)
	}
	return out
}

// Converts a mail.Delivery record to its protobuf representation, with its reason in said's language.
func toMessage(said *lang.Language, d mail.Delivery) *botsv1.Message {
	return &botsv1.Message{Id: d.ID, To: d.To(), From: d.From(), FromKind: d.Author.Kind, Category: d.Category, Text: d.Message,
		Status: d.Status, Reason: d.Reason, Error: d.Error, Reply: d.Reply, Silent: d.Silent, Tries: int32(d.Tries), Session: d.Session,
		Target: d.Target, Peer: d.Peer, Author: d.Author.Profile, Answered: d.Answered, Stop: d.Stop, Created: stamp(d.Created),
		Started: stamp(d.Started), Ended: stamp(d.Ended), Until: stamp(d.Until), Fan: d.Fan, Link: d.Link, Via: d.Author.Via,
		ReasonWords: reasoned(said, d.Reason)}
}

// Converts a mail.Delivery record to its protobuf representation with its target's live state, with its reason in said's language.
func toStated(said *lang.Language, d mail.Delivery, states map[string]string) *botsv1.Message {
	out := toMessage(said, d)
	out.State = states[d.ID]
	return out
}

// Converts a slice of mail.Delivery records to protobuf messages with their targets' live states, with reasons in said's language.
func toMessages(said *lang.Language, found []mail.Delivery, states map[string]string) []*botsv1.Message {
	out := make([]*botsv1.Message, len(found))
	for i, d := range found {
		out[i] = toStated(said, d, states)
	}
	return out
}

// Converts a delivery strip row to its protobuf representation, with its reason in said's language.
func toDelivery(said *lang.Language, row Waiting) *botsv1.Delivery {
	d := row.Delivery
	return &botsv1.Delivery{Id: d.ID, Target: d.Target, TargetHandle: mail.HandleOf(d.Target), State: row.State, Since: stamp(d.Updated),
		Preview: row.Preview, WaitingOn: row.WaitingOn, Reason: row.Reason, Error: row.Error, ReasonWords: reasoned(said, row.Reason)}
}

// Converts the roster, the peers that did not answer, and the local profiles without a bot to a RosterResponse, with reasons in said's
// language.
func toRoster(said *lang.Language, listed []Listed, unreached []roster.Unreached, others []string) *botsv1.RosterResponse {
	out := &botsv1.RosterResponse{Bots: make([]*botsv1.Bot, len(listed)), Others: others}
	for i, bot := range listed {
		out.Bots[i] = toBot(said, bot)
	}
	for _, peer := range unreached {
		out.Unreached = append(out.Unreached, &botsv1.Unreached{Peer: peer.Peer, Why: peer.Why})
	}
	return out
}

// Converts a relayed delivery handed to a client to its envelope.
func toEnvelope(c relay.Carried) *botsv1.Envelope {
	d := c.Delivery
	return &botsv1.Envelope{Id: d.ID, Created: stamp(d.Created), FromProfile: d.Author.Profile, FromHandle: d.Author.Handle,
		FromName: d.Author.Name, TargetConnection: d.Link, TargetProfile: c.Profile, TargetHandle: d.Bot, Message: d.Message,
		Hops: int32(d.Author.Hops), Quiet: strings.Contains(d.Message, roster.NoReply), Stop: d.Stop, Replayed: c.Replayed}
}

// Converts a relayed roster row from a client.
func fromAgent(agent *botsv1.Agent) mail.Link {
	return mail.Link{Connection: agent.GetConnection(), Label: agent.GetConnectionLabel(), Profile: agent.GetProfile(),
		Handle: agent.GetHandle(), Title: agent.GetTitle(), Description: agent.GetDescription(), Online: agent.Online}
}
