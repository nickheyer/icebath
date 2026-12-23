package gateway

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/bwmarrin/discordgo"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// The /thread command creates a thread in the channel it is run in and, given a first message, starts a session there. Its options are
// the thread's name, that first message, and how many minutes of quiet archive the thread, from the four lengths Discord allows.
const (
	threadCommand  = "thread"
	threadNamed    = "name"
	threadOpening  = "message"
	threadArchive  = "auto_archive_duration"
	archiveDefault = 1440
)

// archiveChoice is one auto-archive length Discord accepts, in minutes, with its label.
type archiveChoice struct {
	minutes int
	label   string
}

// archiveChoices are the auto-archive lengths Discord accepts.
var archiveChoices = []archiveChoice{{60, "1 hour"}, {1440, "1 day"}, {4320, "3 days"}, {10080, "1 week"}}

// threadMenu returns the /thread command definition.
func threadMenu(hidden *int64) *discordgo.ApplicationCommand {
	var choices []*discordgo.ApplicationCommandOptionChoice
	for _, choice := range archiveChoices {
		choices = append(choices, &discordgo.ApplicationCommandOptionChoice{Name: choice.label + " of quiet", Value: choice.minutes})
	}
	return &discordgo.ApplicationCommand{Type: discordgo.ChatApplicationCommand, Name: threadCommand, DefaultMemberPermissions: hidden,
		Description: "Create a thread here and start a session in it",
		Options: []*discordgo.ApplicationCommandOption{
			{Type: discordgo.ApplicationCommandOptionString, Name: threadNamed, Description: "Name of the thread", Required: true,
				MaxLength: threadName},
			{Type: discordgo.ApplicationCommandOptionString, Name: threadOpening, Description: "First message, which starts a session"},
			{Type: discordgo.ApplicationCommandOptionInteger, Name: threadArchive, Description: "Archive the thread after this much quiet",
				Choices: choices},
		}}
}

// threadCommanded handles the bot's own /thread command: the access rules apply as for any command, then the thread is created in the
// channel (or a thread's parent channel), the person is told privately where it is, and a first message starts a session inside it.
func (b *bot) threadCommanded(i *discordgo.Interaction, user *discordgo.User, member *discordgo.Member,
	data discordgo.ApplicationCommandInteractionData) {
	name, opening, archive := "", "", archiveDefault
	for _, option := range data.Options {
		switch option.Name {
		case threadNamed:
			name = strings.TrimSpace(option.StringValue())
		case threadOpening:
			opening = strings.TrimSpace(option.StringValue())
		case threadArchive:
			archive = int(option.IntValue())
		}
	}
	ctx, cancel := context.WithTimeout(b.link.Context(), pressWait)
	err := b.session.InteractionRespond(i, &discordgo.InteractionResponse{Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{Flags: discordgo.MessageFlagsEphemeral}}, discordgo.WithContext(ctx))
	cancel()
	acked := err == nil
	if !acked {
		b.link.Log().Warn().Err(err).Msg("Failed to acknowledge /thread in time; creating the thread without a reply")
	}
	place := b.place(i.ChannelID, i.GuildID)
	from := b.person(user, member, place.Kind == gateway.Direct, true)
	from.Roles = b.roleNames(i.GuildID, from.Roles)
	if !b.link.Lets(place, from) {
		b.refuseCommand(i, user, place, "/"+threadCommand+" "+name, acked)
		return
	}
	ctx, cancel = context.WithTimeout(b.link.Context(), callLimit)
	defer cancel()
	tell := func(note string) {
		if acked {
			b.acknowledged(ctx, i, []string{note})
		}
	}
	thread, err := b.startThread(ctx, place, name, opening, archive, from.Name)
	if err != nil {
		tell(err.Error())
		return
	}
	b.session.State.ChannelAdd(thread)
	tell("Created the thread <#" + thread.ID + ">.")
	if opening == "" {
		return
	}
	inside := place
	inside.Thread, inside.Topic = thread.ID, thread.Name
	b.link.Receive(gateway.Message{ID: i.ID, Chat: inside, From: from, Text: opening, Mentioned: true, Joined: true})
}

// startThread creates a thread named name in place's channel that archives after archive minutes of quiet, posting opening in it when
// given. When Discord refuses a standalone thread, it posts opening (or a short seed line) in the channel and threads that message.
func (b *bot) startThread(ctx context.Context, place gateway.Chat, name, opening string, archive int, by string) (*discordgo.Channel,
	error) {
	switch {
	case name == "":
		return nil, errors.New("Give the thread a name.")
	case !slices.ContainsFunc(archiveChoices, func(choice archiveChoice) bool { return choice.minutes == archive }):
		return nil, errors.New("Choose an archive time of 1 hour, 1 day, 3 days or 1 week.")
	case place.Kind == gateway.Direct || place.Kind == gateway.Group:
		return nil, errors.New("Threads can only be created in a server channel.")
	case place.ID == "":
		return nil, errors.New("Could not tell which channel to create the thread in.")
	}
	title := strs.Fit(strs.Line(name), threadName, "...")
	reason := discordgo.WithAuditLogReason(strs.Head("Requested by "+strs.Filled(by, "a user")+" via /thread", 512))
	start := &discordgo.ThreadStart{Name: title, AutoArchiveDuration: archive, Type: discordgo.ChannelTypeGuildPublicThread}
	if channel, _ := b.channel(place.ID); channel != nil && (channel.Type == discordgo.ChannelTypeGuildForum ||
		channel.Type == discordgo.ChannelTypeGuildMedia) {
		start.Type = 0
		post, err := b.session.ForumThreadStartComplex(place.ID, start, &discordgo.MessageSend{Content: strs.Filled(opening, "**"+title+"**"),
			AllowedMentions: b.mentions()}, discordgo.WithContext(ctx), reason)
		if err != nil {
			return nil, fmt.Errorf("Discord did not create the thread: %s.", strings.TrimSuffix(refusedBecause(err), "."))
		}
		b.remember(post.ID)
		return post, nil
	}
	thread, direct := b.session.ThreadStartComplex(place.ID, start, discordgo.WithContext(ctx), reason)
	if direct == nil {
		if opening != "" {
			if posted, err := b.session.ChannelMessageSendComplex(thread.ID, &discordgo.MessageSend{Content: opening,
				AllowedMentions: b.mentions()}, discordgo.WithContext(ctx)); err == nil {
				b.remember(posted.ID)
			}
		}
		return thread, nil
	}
	seed, err := b.session.ChannelMessageSendComplex(place.ID, &discordgo.MessageSend{Content: strs.Filled(opening, "🧵 **"+title+"**"),
		AllowedMentions: b.mentions()}, discordgo.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("Discord did not create the thread: %s. Posting a message to start one also failed: %s.",
			strings.TrimSuffix(refusedBecause(direct), "."), strings.TrimSuffix(refusedBecause(err), "."))
	}
	b.remember(seed.ID)
	start.Type = 0
	thread, err = b.session.MessageThreadStartComplex(place.ID, seed.ID, start, discordgo.WithContext(ctx), reason)
	if err != nil {
		return nil, fmt.Errorf("Discord did not create the thread: %s. Starting it from a message also failed: %s.",
			strings.TrimSuffix(refusedBecause(direct), "."), strings.TrimSuffix(refusedBecause(err), "."))
	}
	return thread, nil
}

// refusedBecause returns Discord's own explanation of a failed request, or a plain description when it gave none.
func refusedBecause(err error) string {
	if refused, ok := errors.AsType[*discordgo.RESTError](err); ok && refused.Message != nil && refused.Message.Message != "" {
		return refused.Message.Message
	}
	return "Discord could not be reached"
}
