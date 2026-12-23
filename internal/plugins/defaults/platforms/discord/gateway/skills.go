package gateway

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/bwmarrin/discordgo"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	discordconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/discord/config"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// The /skill command picks a skill from an autocomplete list instead of spending one of Discord's 100 command slots per skill. Discord
// shows at most 25 autocomplete choices, and a choice's label and value hold at most 100 characters.
const (
	skillCommand = "skill"
	skillOption  = "name"
	mostChoices  = 25
	choiceLimit  = 100
)

// skillChoice is one skill offered by /skill: its command name clamped to Discord's 32 characters, its description, the name that
// loads it, and its category.
type skillChoice struct {
	name, help, load, category string
}

// listedSkills returns the skills loadable on Discord for the profile, or nil when no skill registry is available.
func (b *bot) listedSkills() []skills.Entry {
	if b.skills == nil {
		return nil
	}
	scope := b.skills.Scope(b.link.Config, "")
	scope.Platform, scope.Peek = discordconfig.Name, true
	return slices.DeleteFunc(scope.Loadable(false), func(entry skills.Entry) bool { return !entry.Visible || entry.Load == "" })
}

// skillsByCategory groups the skills for /skill. A skill nested two or more folders below its root groups under its top folder, and a
// skill at its root is uncategorized. hidden counts skills dropped because their 32-character clamp collides with a reserved command
// name or an earlier skill; each collision is logged so the skill can be renamed.
func (b *bot) skillsByCategory(entries []skills.Entry, reserved map[string]bool) (categories map[string][]skillChoice,
	loose []skillChoice, hidden int) {
	categories = map[string][]skillChoice{}
	used := map[string]string{}
	for _, entry := range entries {
		load := strings.TrimPrefix(entry.Load, "/")
		name := strs.Head(strings.ToLower(load), 32)
		prior, taken := used[name]
		switch {
		case reserved[name]:
			b.link.Log().Warn().Str("skill", load).Str("name", name).Msg("A skill's first 32 characters match a Discord command name, so " +
				"it is left out of /skill. Rename the skill so its first 32 characters differ.")
			hidden++
			continue
		case taken:
			b.link.Log().Warn().Str("skill", load).Str("kept", prior).Str("name", name).Msg("Two skills share their first 32 " +
				"characters, so only the first appears in /skill. Rename one so their first 32 characters differ.")
			hidden++
			continue
		}
		used[name] = load
		choice := skillChoice{name: name, help: strs.Fit(strs.Line(entry.Description), choiceLimit, "..."), load: load,
			category: entry.Category}
		if entry.Category != "" {
			categories[entry.Category] = append(categories[entry.Category], choice)
		} else {
			loose = append(loose, choice)
		}
	}
	return categories, loose, hidden
}

// skillMenu returns the /skill command definition and the names of the commands that load a skill or skill bundle, which stay out of the
// flat command list. A built-in command never counts as one, even when a skill shares its name.
func (b *bot) skillMenu(hidden *int64) (*discordgo.ApplicationCommand, map[string]bool) {
	names := map[string]bool{}
	if b.catalog != nil {
		for _, command := range b.catalog.Commands(b.link.Config) {
			if command.Skill && !slices.Contains(command.Off, discordconfig.Name) {
				names[strings.ToLower(command.Name)] = true
			}
		}
	}
	if len(names) == 0 || len(b.listedSkills()) == 0 {
		return nil, names
	}
	return &discordgo.ApplicationCommand{Type: discordgo.ChatApplicationCommand, Name: skillCommand, DefaultMemberPermissions: hidden,
		Description: "Load a skill, chosen by name or category",
		Options: []*discordgo.ApplicationCommandOption{
			{Type: discordgo.ApplicationCommandOptionString, Name: skillOption, Description: "Skill to load", Required: true,
				Autocomplete: true},
			{Type: discordgo.ApplicationCommandOptionString, Name: argsOption, Description: "What to do with the skill"},
		}}, names
}

// skillPicked returns the command text for a /skill invocation, or false when data is not the /skill command this bot registered.
func skillPicked(data discordgo.ApplicationCommandInteractionData) (string, bool) {
	if data.Name != skillCommand {
		return "", false
	}
	var name, args string
	for _, option := range data.Options {
		if option.Type != discordgo.ApplicationCommandOptionString {
			continue
		}
		switch option.Name {
		case skillOption:
			name = strings.TrimPrefix(strings.TrimSpace(option.StringValue()), "/")
		case argsOption:
			args = strings.TrimSpace(option.StringValue())
		}
	}
	if name == "" {
		return "", false
	}
	return strings.TrimSpace("/" + name + " " + args), true
}

// suggested answers a /skill autocomplete request with up to 25 skills matching what the person typed, uncategorized skills first and
// then each category in order. A person the chat's access rules turn away gets no choices, and nothing else happens.
func (b *bot) suggested(i *discordgo.Interaction) {
	if i == nil || i.Type != discordgo.InteractionApplicationCommandAutocomplete {
		return
	}
	data := i.ApplicationCommandData()
	if data.Name != skillCommand {
		return
	}
	typed := ""
	for _, option := range data.Options {
		if option.Focused {
			typed = strings.ToLower(strings.TrimSpace(option.StringValue()))
		}
	}
	choices := []*discordgo.ApplicationCommandOptionChoice{}
	if b.suggestable(i) {
		reserved := map[string]bool{}
		for _, command := range b.registered() {
			reserved[command] = true
		}
		categories, loose, _ := b.skillsByCategory(b.listedSkills(), reserved)
		ordered := slices.Clone(loose)
		for _, category := range slices.Sorted(maps.Keys(categories)) {
			ordered = append(ordered, categories[category]...)
		}
		for _, choice := range ordered {
			label := choice.name
			if choice.category != "" {
				label = choice.category + " / " + choice.name
			}
			if typed != "" && !strings.Contains(strings.ToLower(label+" "+choice.help), typed) {
				continue
			}
			if choice.help != "" {
				label += ": " + choice.help
			}
			choices = append(choices, &discordgo.ApplicationCommandOptionChoice{Name: strs.Fit(label, choiceLimit, "..."),
				Value: strs.Head(choice.load, choiceLimit)})
			if len(choices) == mostChoices {
				break
			}
		}
	}
	ctx, cancel := context.WithTimeout(b.link.Context(), pressWait)
	defer cancel()
	if err := b.session.InteractionRespond(i, &discordgo.InteractionResponse{Type: discordgo.InteractionApplicationCommandAutocompleteResult,
		Data: &discordgo.InteractionResponseData{Choices: choices}}, discordgo.WithContext(ctx)); err != nil {
		b.link.Log().Debug().Err(err).Msg("Could not answer a /skill autocomplete request in time")
	}
}

// suggestable reports whether the person typing passes the chat's access rules, without any reply or side effect.
func (b *bot) suggestable(i *discordgo.Interaction) bool {
	user, member := i.User, i.Member
	if member != nil {
		user = member.User
	}
	if user == nil {
		return false
	}
	place := b.place(i.ChannelID, i.GuildID)
	person := b.person(user, member, place.Kind == gateway.Direct, false)
	person.Roles = b.roleNames(i.GuildID, person.Roles)
	return b.link.Lets(place, person)
}

// registered returns the command names last synced to Discord, other than /skill.
func (b *bot) registered() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(b.synced), func(name string) bool { return name == skillCommand })
}
