package gateway

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	discordconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/discord/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Discord's documented limits: 100 commands listed for a bot, and 100 characters in a command or option description, which can't be split,
// so a longer one is cut at the limit with "...". argsOption is the name of the option a command's arguments go in, and answersFor is how
// long Discord accepts answers to a command.
const (
	mostCommands = 100
	commandHelp  = 100
	argsOption   = "args"
	answersFor   = 15 * time.Minute
)

// A name Discord takes for a command: letters, digits, dashes and underscores, 32 at most
var commandShape = regexp.MustCompile(`^[-_\p{L}\p{N}]{1,32}$`)

// Codes of Discord's refusals of an answer to a command it no longer takes: the command is too old, or its answers are gone
var expired = map[int]bool{10015: true, 10062: true, 50027: true}

// Puts the commands of the profile in the menu Discord shows under the slash, as the profile has it: only those that differ from what
// Discord lists are changed, every one is written again at once, or the menu is left as Discord has it. The menu holds none where the
// profile turned slash commands off, and shows them to the people who run a server alone where the profile has it so
func (b *bot) Menu(ctx context.Context, commands []gateway.Command) error {
	cfg := b.link.Config
	policy := cfg.GetString(discordconfig.CommandSync)
	if policy == discordconfig.SyncOff {
		return nil
	}
	app := b.application()
	if app == "" {
		return errors.New("Discord has not told the bot's application yet, so its commands were not put in the menu.")
	}
	var wanted []*discordgo.ApplicationCommand
	if cfg.GetBool(discordconfig.SlashCommands) {
		wanted = b.menu(commands)
	}
	if policy == discordconfig.SyncBulk {
		if wanted == nil {
			wanted = []*discordgo.ApplicationCommand{}
		}
		_, err := b.session.ApplicationCommandBulkOverwrite(app, "", wanted, discordgo.WithContext(ctx))
		return settled(err)
	}
	listed, err := b.session.ApplicationCommands(app, "", discordgo.WithContext(ctx))
	if err != nil {
		return settled(err)
	}
	var failed []error
	for _, have := range listed {
		if !slices.ContainsFunc(wanted, func(want *discordgo.ApplicationCommand) bool { return want.Name == have.Name }) {
			failed = append(failed, settled(b.session.ApplicationCommandDelete(app, "", have.ID, discordgo.WithContext(ctx))))
		}
	}
	for _, want := range wanted {
		at := slices.IndexFunc(listed, func(have *discordgo.ApplicationCommand) bool { return have.Name == want.Name })
		switch {
		case at < 0:
			_, err = b.session.ApplicationCommandCreate(app, "", want, discordgo.WithContext(ctx))
		case !same(listed[at], want):
			_, err = b.session.ApplicationCommandEdit(app, "", listed[at].ID, want, discordgo.WithContext(ctx))
		default:
			err = nil
		}
		failed = append(failed, settled(err))
	}
	return errors.Join(failed...)
}

// The id of the bot's application, which its commands belong to: the one Discord told as the bot became ready, otherwise the bot's own,
// which is the same for a bot of its own application. Empty while neither is known
func (b *bot) application() string {
	b.session.State.RLock()
	defer b.session.State.RUnlock()
	if app := b.session.State.Application; app != nil && app.ID != "" {
		return app.ID
	}
	if self := b.session.State.User; self != nil {
		return self.ID
	}
	return ""
}

// The commands as Discord lists them: each by its name in small letters, with what it does and with one text that follows it where it
// takes anything, as many as Discord lists. A name Discord takes in no form is left out, and so is a second command of the same name
func (b *bot) menu(commands []gateway.Command) []*discordgo.ApplicationCommand {
	var hidden *int64
	if b.link.Config.GetBool(discordconfig.HideCommands) {
		none := int64(0)
		hidden = &none
	}
	var out []*discordgo.ApplicationCommand
	for _, command := range commands {
		name := strings.ToLower(strings.TrimSpace(command.Name))
		if len(out) >= mostCommands || !commandShape.MatchString(name) ||
			slices.ContainsFunc(out, func(known *discordgo.ApplicationCommand) bool { return known.Name == name }) {
			continue
		}
		made := &discordgo.ApplicationCommand{Type: discordgo.ChatApplicationCommand, Name: name, DefaultMemberPermissions: hidden,
			Description: strs.Fit(strs.Filled(strs.Line(command.Help), "/"+name), commandHelp, "..."),
			Options:     []*discordgo.ApplicationCommandOption{}}
		if usage := strs.Line(command.Usage); usage != "" {
			made.Options = append(made.Options, &discordgo.ApplicationCommandOption{Type: discordgo.ApplicationCommandOptionString,
				Name: argsOption, Description: strs.Fit(usage, commandHelp, "...")})
		}
		out = append(out, made)
	}
	return out
}

// Whether the command Discord lists is the one wanted: what it does, who sees it and what follows it
func same(have, want *discordgo.ApplicationCommand) bool {
	shown := func(command *discordgo.ApplicationCommand) int64 {
		if command.DefaultMemberPermissions == nil {
			return -1
		}
		return *command.DefaultMemberPermissions
	}
	if have.Description != want.Description || shown(have) != shown(want) || len(have.Options) != len(want.Options) {
		return false
	}
	for i, option := range have.Options {
		if other := want.Options[i]; option.Name != other.Name || option.Type != other.Type || option.Description != other.Description ||
			option.Required != other.Required {
			return false
		}
	}
	return true
}

// Hands a command picked in Discord's menu under the slash to the host as the text of the command. Discord waits three seconds for an
// answer, so the one who ran it is told at once that it runs, in a line only they see. What answers the command goes back to them the
// same way while Discord takes answers to it
func (b *bot) commanded(i *discordgo.Interaction) {
	if i == nil || i.Type != discordgo.InteractionApplicationCommand {
		return
	}
	user, member := i.User, i.Member
	if member != nil {
		user = member.User
	}
	if user == nil {
		return
	}
	data := i.ApplicationCommandData()
	text := "/" + data.Name
	for _, option := range data.Options {
		if option.Name == argsOption && option.Type == discordgo.ApplicationCommandOptionString {
			if args := strings.TrimSpace(option.StringValue()); args != "" {
				text += " " + args
			}
		}
	}
	// The full command is shown, its parts past Discord's message limit in ephemeral follow-up messages
	parts := gateway.Split("Running "+text+"...", messageLimit, plainText, utf8.RuneCountInString)
	ctx, cancel := context.WithTimeout(b.link.Context(), pressWait)
	running := &discordgo.InteractionResponseData{Content: parts[0],
		Flags: discordgo.MessageFlagsEphemeral, AllowedMentions: &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{}}}
	err := b.session.InteractionRespond(i, &discordgo.InteractionResponse{Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: running}, discordgo.WithContext(ctx))
	if err == nil && len(parts) > 1 {
		if failed := b.followups(ctx, i, parts[1:]); failed != nil {
			b.link.Log().Debug().Str("command", data.Name).Err(failed).Msg("A slash command's full text could not be shown")
		}
	}
	cancel()
	if err != nil {
		// The command still runs, its answers then posted in the chat
		b.link.Log().Warn().Str("command", data.Name).Err(err).Msg("A slash command could not be answered in time")
	} else {
		b.mu.Lock()
		if b.commands == nil {
			b.commands = map[string]*discordgo.Interaction{}
		}
		b.commands[i.ID] = i
		b.mu.Unlock()
		time.AfterFunc(answersFor, func() {
			b.mu.Lock()
			delete(b.commands, i.ID)
			for id, command := range b.privates {
				if command == i {
					delete(b.privates, id)
				}
			}
			b.mu.Unlock()
		})
	}
	place := b.place(i.ChannelID, i.GuildID)
	from := b.person(user, member, place.Kind == gateway.Direct)
	from.Roles = b.roleNames(i.GuildID, from.Roles)
	b.link.Receive(gateway.Message{ID: i.ID, Chat: place, From: from, Text: text, Mentioned: true, Private: err == nil})
}

// Answers a slash command the way it came, in a message only the one who ran it sees, false where Discord no longer takes answers to it,
// which leaves the answer to be posted in the chat
func (b *bot) privately(ctx context.Context, out gateway.Outgoing) (gateway.Sent, bool, error) {
	b.mu.Lock()
	command := b.commands[out.Reply]
	b.mu.Unlock()
	if command == nil {
		return gateway.Sent{}, false, nil
	}
	params := &discordgo.WebhookParams{Content: out.Text, Components: b.rows(out), Flags: discordgo.MessageFlagsEphemeral,
		AllowedMentions: b.mentions()}
	if params.Components == nil {
		params.Components = []discordgo.MessageComponent{}
	}
	for _, file := range out.Files {
		name := strs.Filled(file.Name, filepath.Base(file.Path), "file")
		body, _, err := b.link.Open(ctx, file)
		if err != nil {
			return gateway.Sent{}, true, err
		}
		defer body.Close()
		params.Files = append(params.Files, &discordgo.File{Name: name, ContentType: strs.Filled(file.MIME,
			mime.TypeByExtension(strings.ToLower(filepath.Ext(name)))), Reader: body})
	}
	posted, err := b.session.FollowupMessageCreate(command, true, params, discordgo.WithContext(ctx))
	if expired[rejection(err)] {
		b.mu.Lock()
		delete(b.commands, out.Reply)
		b.mu.Unlock()
		return gateway.Sent{}, false, nil
	}
	if err != nil {
		return gateway.Sent{}, true, settled(err)
	}
	b.mu.Lock()
	if b.privates == nil {
		b.privates = map[string]*discordgo.Interaction{}
	}
	b.privates[posted.ID] = command
	b.mu.Unlock()
	b.remember(posted.ID)
	return gateway.Sent{IDs: []string{posted.ID}}, true, nil
}

// Whether the id is that of a slash command Discord still takes answers to, which is no message of the chat
func (b *bot) command(id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return id != "" && b.commands[id] != nil
}

// The command a message only its runner sees answers, nil for a message of the chat
func (b *bot) answering(id string) *discordgo.Interaction {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.privates[id]
}

// Changes an answer only the one who ran the command sees
func (b *bot) editPrivate(ctx context.Context, command *discordgo.Interaction, id string, out gateway.Outgoing) error {
	rows := b.rows(out)
	if rows == nil {
		rows = []discordgo.MessageComponent{}
	}
	_, err := b.session.FollowupMessageEdit(command, id, &discordgo.WebhookEdit{Content: &out.Text, Components: &rows,
		AllowedMentions: b.mentions()}, discordgo.WithContext(ctx))
	if expired[rejection(err)] {
		return gateway.Refuse(fmt.Errorf("Discord no longer accepts changes to a command's answer: %w", err))
	}
	return settled(err)
}
