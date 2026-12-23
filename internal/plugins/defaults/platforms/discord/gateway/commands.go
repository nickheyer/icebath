package gateway

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	discordconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/discord/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Discord limits bots to 100 global commands, 32 characters per command name and 100 per description (longer descriptions are truncated
// with "...").
// argsOption is the string option name for command arguments, and answersFor is how long Discord accepts follow-ups.
const (
	mostCommands = 100
	commandName  = 32
	commandHelp  = 100
	argsOption   = "args"
	answersFor   = 15 * time.Minute
)

// commandShaped reports whether name is a valid Discord command name: 1 to 32 characters, each a letter (L), a number (N), '-' or '_'.
// It is the regular expression ^[-_\p{L}\p{N}]{1,32}$ written as a loop, because compiling that expression copies the large letter and
// number class once for each of its 32 repetitions.
func commandShaped(name string) bool {
	n := 0
	for _, r := range name {
		if r != '-' && r != '_' && !unicode.In(r, unicode.L, unicode.N) {
			return false
		}
		n++
	}
	return n >= 1 && n <= commandName
}

// Discord error codes indicating an interaction or webhook token is expired or unknown.
var expired = []int{10015, 10062, 50027}

// Menu syncs slash commands with Discord according to the configured policy (off, bulk overwrite, or incremental diff).
// When slash commands are disabled, it clears registered commands. When HideCommands is set, it restricts them to admins.
func (b *bot) Menu(ctx context.Context, commands []gateway.Command) error {
	cfg := b.link.Config
	policy := cfg.GetString(discordconfig.CommandSync)
	if policy == discordconfig.SyncOff {
		return nil
	}
	app := b.application()
	if app == "" {
		return errors.New("Discord has not provided the bot's application ID yet, so slash commands could not be synced.")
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

// application returns the bot's application ID from the Ready state, falling back to the bot user ID.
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

// menu builds Discord application command definitions for unique, valid command names up to mostCommands.
func (b *bot) menu(commands []gateway.Command) []*discordgo.ApplicationCommand {
	var hidden *int64
	if b.link.Config.GetBool(discordconfig.HideCommands) {
		none := int64(0)
		hidden = &none
	}
	// Skills are picked through /skill, and /thread creates a thread; each keeps one command slot for itself unless a gateway command
	// already has its name.
	offered := func(name string) bool {
		return slices.ContainsFunc(commands, func(command gateway.Command) bool { return strings.EqualFold(strings.TrimSpace(command.Name), name) })
	}
	skill, skilled := b.skillMenu(hidden)
	most := mostCommands
	if skill != nil && !offered(skillCommand) {
		most--
	} else {
		skill = nil
	}
	var thread *discordgo.ApplicationCommand
	if !offered(threadCommand) {
		thread = threadMenu(hidden)
		most--
	}
	var out []*discordgo.ApplicationCommand
	taken := func(name string) bool {
		return slices.ContainsFunc(out, func(known *discordgo.ApplicationCommand) bool { return known.Name == name })
	}
	spelled := map[string]string{}
	for _, command := range commands {
		whole := strings.ToLower(strings.TrimSpace(command.Name))
		if skill != nil && skilled[whole] {
			continue
		}
		name := clampedName(whole, taken)
		if len(out) >= most || !commandShaped(name) || taken(name) {
			continue
		}
		if name != whole {
			spelled[name] = whole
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
	if skill != nil {
		out = append(out, skill)
	}
	if thread != nil {
		out = append(out, thread)
	}
	names := make([]string, len(out))
	for i, command := range out {
		names[i] = command.Name
	}
	b.mu.Lock()
	b.synced, b.spelled = names, spelled
	b.mu.Unlock()
	return out
}

// clampedName fits name to Discord's 32-character command names. A longer name is cut to 32 characters, or to its first 31 and a digit
// when the cut is taken, and is empty when all ten digits are taken too.
func clampedName(name string, taken func(string) bool) string {
	runes := []rune(name)
	if len(runes) <= commandName {
		return name
	}
	if cut := string(runes[:commandName]); !taken(cut) {
		return cut
	}
	for digit := '0'; digit <= '9'; digit++ {
		if cut := string(runes[:commandName-1]) + string(digit); !taken(cut) {
			return cut
		}
	}
	return ""
}

// unspelled returns the command name a clamped Discord command name stands for.
func (b *bot) unspelled(name string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strs.Filled(b.spelled[name], name)
}

// same reports whether two application commands match in description, permissions, and options.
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
			option.Required != other.Required || option.Autocomplete != other.Autocomplete {
			return false
		}
	}
	return true
}

// commanded forwards a slash command interaction to the host. Discord requires a first response within 3 seconds, before the access
// check may need Discord for the person's roles, so the command is acknowledged privately at once; the acknowledgment then says what
// happens, and later replies arrive as private follow-ups while the token is valid.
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
	// The bot's own /thread always carries its required name option, which no gateway command registered here has, so a menu kept
	// from an earlier sync still routes it.
	if data.Name == threadCommand && slices.ContainsFunc(data.Options, func(option *discordgo.ApplicationCommandInteractionDataOption) bool {
		return option.Name == threadNamed
	}) {
		b.threadCommanded(i, user, member, data)
		return
	}
	text := "/" + b.unspelled(data.Name)
	for _, option := range data.Options {
		if option.Name == argsOption && option.Type == discordgo.ApplicationCommandOptionString {
			if args := strings.TrimSpace(option.StringValue()); args != "" {
				text += " " + args
			}
		}
	}
	if picked, ok := skillPicked(data); ok {
		text = picked
	}
	ctx, cancel := context.WithTimeout(b.link.Context(), pressWait)
	err := b.session.InteractionRespond(i, &discordgo.InteractionResponse{Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{Flags: discordgo.MessageFlagsEphemeral}}, discordgo.WithContext(ctx))
	cancel()
	if err != nil {
		// Run the command anyway and post responses in the channel.
		b.link.Log().Warn().Str("command", data.Name).Err(err).Msg("Failed to acknowledge slash command in time")
	}
	acked := err == nil
	// The access rules apply before anything runs, on the person's roles as they are now. Someone they turn away is told privately
	// and the operators are alerted. In a direct chat the host still sees the command, so a stranger gets a pairing code privately.
	place := b.place(i.ChannelID, i.GuildID)
	from := b.person(user, member, place.Kind == gateway.Direct, true)
	from.Roles = b.roleNames(i.GuildID, from.Roles)
	if !b.link.Lets(place, from) {
		b.refuseCommand(i, user, place, text, acked)
		if acked && place.Kind == gateway.Direct {
			b.answer(i)
			b.link.Receive(gateway.Message{ID: i.ID, Chat: place, From: from, Text: text, Mentioned: true, Private: true})
		}
		return
	}
	if acked {
		b.answer(i)
		// Split long command echoes across ephemeral follow-up messages to stay within Discord's character limit.
		ctx, cancel := context.WithTimeout(b.link.Context(), callLimit)
		b.acknowledged(ctx, i, gateway.Split("Running "+text+"...", messageLimit, plainText, utf8.RuneCountInString))
		cancel()
	}
	b.link.Receive(gateway.Message{ID: i.ID, Chat: place, From: from, Text: text, Mentioned: true, Private: acked})
}

// acknowledged fills a deferred slash command acknowledgment with the first of parts and posts the rest as private follow-ups, with
// no mentions resolved.
func (b *bot) acknowledged(ctx context.Context, i *discordgo.Interaction, parts []string) {
	if len(parts) == 0 {
		return
	}
	quiet := &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{}}
	if _, err := b.session.InteractionResponseEdit(i, &discordgo.WebhookEdit{Content: &parts[0], AllowedMentions: quiet},
		discordgo.WithContext(ctx)); err != nil {
		b.link.Log().Debug().Err(err).Msg("Could not fill a Discord slash command acknowledgment")
		return
	}
	if err := b.followups(ctx, i, parts[1:]); err != nil {
		b.link.Log().Debug().Err(err).Msg("Failed to send full slash command echo")
	}
}

// answer keeps an acknowledged slash command interaction for private follow-up replies while Discord accepts them.
func (b *bot) answer(i *discordgo.Interaction) {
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

// privately sends an ephemeral follow-up reply to a slash command, returning false if the interaction expired so the caller can post in the channel.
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
	if slices.Contains(expired, rejection(err)) {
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

// command reports whether id belongs to an active slash command interaction.
func (b *bot) command(id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return id != "" && b.commands[id] != nil
}

// answering returns the active slash command interaction associated with an ephemeral reply message ID.
func (b *bot) answering(id string) *discordgo.Interaction {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.privates[id]
}

// editPrivate updates an ephemeral follow-up reply to a slash command.
func (b *bot) editPrivate(ctx context.Context, command *discordgo.Interaction, id string, out gateway.Outgoing) error {
	rows := b.rows(out)
	if rows == nil {
		rows = []discordgo.MessageComponent{}
	}
	_, err := b.session.FollowupMessageEdit(command, id, &discordgo.WebhookEdit{Content: &out.Text, Components: &rows,
		AllowedMentions: b.mentions()}, discordgo.WithContext(ctx))
	if slices.Contains(expired, rejection(err)) {
		return gateway.Refuse(fmt.Errorf("Discord no longer accepts edits to this command response: %w", err))
	}
	return settled(err)
}
