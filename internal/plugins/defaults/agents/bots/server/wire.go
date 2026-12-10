package server

import (
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	botsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/bots/v1"
)

// Converts a time.Time to a protobuf Timestamp, returning nil when unset.
func stamp(at time.Time) *timestamppb.Timestamp {
	if at.IsZero() {
		return nil
	}
	return timestamppb.New(at)
}

// Converts a Listed bot entry to its protobuf representation.
func toBot(listed Listed) *botsv1.Bot {
	bot := listed.Bot
	out := &botsv1.Bot{Handle: bot.Handle, Profile: bot.Profile, Peer: bot.Peer, Name: bot.Name, Title: bot.Title, Role: bot.Role,
		Description: bot.Description, Own: bot.Own, Teammate: bot.Teammate, Self: listed.Self}
	if bot.Peer != "" {
		return out
	}
	if listed.Chat != nil {
		out.Chat = &botsv1.Chat{Session: listed.Chat.GetId(), Active: listed.Chat.GetUpdated(), Messages: listed.Chat.GetMessages(),
			Busy: listed.Busy, Preview: listed.Preview, Title: listed.Chat.GetTitle()}
	}
	if newest := listed.Newest; newest != nil {
		out.Newest = &botsv1.Chat{Session: newest.GetId(), Active: newest.GetUpdated(), Messages: newest.GetMessages(),
			Preview: newest.GetPreview(), Title: newest.GetTitle()}
	}
	out.Standing = &botsv1.Standing{Queued: int32(listed.Standing.Queued), Running: int32(listed.Standing.Running),
		Paused: stamp(listed.Standing.Paused), Working: listed.Working}
	if listed.Standing.Last != nil {
		out.Standing.Last = toMessage(*listed.Standing.Last)
	}
	return out
}

// Converts a mail.Delivery record to its protobuf representation.
func toMessage(d mail.Delivery) *botsv1.Message {
	return &botsv1.Message{Id: d.ID, To: d.To(), From: d.From(), FromKind: d.Author.Kind, Category: d.Category, Text: d.Message,
		Status: d.Status, Reason: d.Reason, Error: d.Error, Reply: d.Reply, Silent: d.Silent, Tries: int32(d.Tries), Session: d.Session,
		Target: d.Target, Peer: d.Peer, Author: d.Author.Profile, Answered: d.Answered, Stop: d.Stop, Created: stamp(d.Created),
		Started: stamp(d.Started), Ended: stamp(d.Ended), Until: stamp(d.Until)}
}

// Converts a slice of mail.Delivery records to protobuf messages.
func toMessages(found []mail.Delivery) []*botsv1.Message {
	out := make([]*botsv1.Message, len(found))
	for i, d := range found {
		out[i] = toMessage(d)
	}
	return out
}
