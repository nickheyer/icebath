package slash

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/slashmatch"
)

// What a person completing a slash line asks of a command's holes: where the line is typed and the words of its argument
type Ask struct {
	Config *config.Config
	// Name of the command completed, without its slash
	Command string
	// Session the line is typed in, the folder it works in and the app it is shown on, empty where none
	Session, Folder, Platform string
	// Words of the argument done, the one being typed, and the hole of the usage it fills, as the usage names it: name, @profile, n
	Words  []string
	Typing string
	Hole   string
}

// One value a hole takes, and what it is, a phrase
type Value struct {
	Text, About string
}

// A registrant that fills a hole many commands share by its name in their usages, such as @profile, for the commands that fill it not
// themselves
type Filler interface {
	Fill(ctx context.Context, ask Ask) ([]Value, bool)
}

// Where a slash line is completed: the session, its folder and the app. And the usage of a command the place answers itself, such as a
// screen of the app, which completes its argument in place of a command of the profile: the words it writes and the holes every command
// shares
type Where struct {
	Session, Folder, Platform string
	Usage                     string
}

// One row a slash line offers: the text that replaces the line from the completion's place, what the row shows, what it is, and the heading
// it is listed under. A row with no text only tells, such as what a hole takes
type Offer struct {
	Text, Shown, About, Group string
}

// What a slash line offers, and the place in runes from which an offer's text replaces the line
type Completion struct {
	Offers []Offer
	From   int
}

// Longest the values of a hole are read for, so completing a line never waits on a slow feature
const valuesWait = 2 * time.Second

// Headings of the rows of commands, by what brought each
const (
	GroupCommands = "Commands"
	GroupOwn      = "Your commands"
	GroupExtras   = "Extensions"
	GroupProject  = "This project"
	GroupSkills   = "Skills"
	GroupBundles  = "Skill bundles"
)

// Heading the command is listed under
func (c Command) Group() string {
	switch {
	case c.Bundle:
		return GroupBundles
	case c.Skill:
		return GroupSkills
	case len(c.Folders) > 0:
		return GroupProject
	case c.Own:
		return GroupOwn
	case c.Extra:
		return GroupExtras
	}
	return GroupCommands
}

// The command as the ranking of the list sees it
func (c Command) Item() slashmatch.Item {
	item := slashmatch.Item{Name: c.Name, Aliases: c.Aliases, About: c.Help, Bundled: c.Bundled, Uses: c.Uses}
	switch {
	case c.Skill:
		item.Kind = slashmatch.Skill
	case c.Own || c.Extra || len(c.Folders) > 0:
		item.Kind = slashmatch.Extra
	}
	return item
}

// Commands of the profile a line typed where given may run: those of its folder, none the app turned off
func (r *Registry) visible(cfg *config.Config, where Where) []Command {
	return slices.DeleteFunc(r.Commands(cfg), func(c Command) bool {
		return where.Platform != "" && slices.Contains(c.Off, where.Platform) || !c.Of(where.Folder)
	})
}

// What the slash line offers as it is typed: commands its name finds anywhere, ranked as alpha ranks them, an alias said with the command it
// stands for. After the name, the skills a skill's line stacks, otherwise the words its usage writes for the next place and the values its
// holes take, each found by the word being typed
func (r *Registry) Complete(ctx context.Context, cfg *config.Config, line string, where Where) Completion {
	typed, ok := strings.CutPrefix(line, "/")
	if !ok || strings.Contains(typed, "\n") {
		return Completion{}
	}
	commands := r.visible(cfg, where)
	name, argument, spaced := strings.Cut(typed, " ")
	if !spaced {
		return Completion{Offers: names(commands, name)}
	}
	// A command that the surface answers itself completes from its own usage, with values from the profile's command with the same name
	// when that command exists, such as /model, which the app answers and the agent fills
	at := slices.IndexFunc(commands, func(c Command) bool { return c.Name == name || slices.Contains(c.Aliases, name) })
	var command Command
	switch {
	case where.Usage != "":
		command = Command{Name: name, Usage: where.Usage}
		if at >= 0 {
			command.Values = commands[at].Values
		}
	case at >= 0:
		command = commands[at]
	default:
		return Completion{}
	}
	done, typing := slashmatch.Words(argument)
	from := utf8.RuneCountInString(line) - utf8.RuneCountInString(typing)
	if command.Skill {
		return Completion{Offers: stacked(commands, command, done, typing), From: from}
	}
	ask := Ask{Config: cfg, Command: command.Name, Session: where.Session, Folder: where.Folder, Platform: where.Platform, Words: done,
		Typing: typing}
	return Completion{Offers: r.arguments(ctx, command, ask), From: from}
}

// Rows of the commands the name being typed finds, ranked, each under the heading of what brought it
func names(commands []Command, typed string) []Offer {
	items := make([]slashmatch.Item, len(commands))
	byName := map[string]Command{}
	for i, c := range commands {
		items[i] = c.Item()
		byName[c.Name] = c
	}
	var out []Offer
	for _, hit := range slashmatch.Rank(items, typed) {
		c := byName[hit.Name]
		offer := Offer{Text: "/" + c.Name + " ", Shown: "/" + c.Name, About: c.Help, Group: c.Group()}
		if hit.Alias != "" {
			offer.Text, offer.Shown = "/"+hit.Alias+" ", "/"+hit.Alias
			offer.About = strings.TrimSpace("Same as /" + c.Name + ". " + c.Help)
		}
		out = append(out, offer)
	}
	return out
}

// Skills a skill's line may load beside the first: those the word being typed finds as it starts with a slash, while every word before it
// names a skill not named before and the line holds fewer than five
func stacked(commands []Command, first Command, done []string, typing string) []Offer {
	skill := func(token string) (string, bool) {
		at := slices.IndexFunc(commands, func(c Command) bool { return c.Skill && (c.Name == token || slices.Contains(c.Aliases, token)) })
		if at < 0 {
			return "", false
		}
		return commands[at].Name, true
	}
	seen, more := slashmatch.Stack(first.Name, done, skill)
	if !more || !strings.HasPrefix(typing, "/") {
		return nil
	}
	var items []slashmatch.Item
	byName := map[string]Command{}
	for _, c := range commands {
		if c.Skill && !slices.Contains(seen, c.Name) {
			items = append(items, c.Item())
			byName[c.Name] = c
		}
	}
	var out []Offer
	for _, hit := range slashmatch.Rank(items, typing) {
		c := byName[hit.Name]
		out = append(out, Offer{Text: "/" + c.Name + " ", Shown: "/" + c.Name, About: c.Help, Group: c.Group()})
	}
	return out
}

// Rows of what may come at the place being typed after the command's name: the words its usage writes there and the values of its holes,
// found by the word being typed. With nothing to offer, a row telling what each hole there takes
func (r *Registry) arguments(ctx context.Context, command Command, ask Ask) []Offer {
	slots := slashmatch.Next(command.Usage, ask.Words)
	var items []slashmatch.Item
	about := map[string]string{}
	var holes []string
	for _, slot := range slots {
		if slot.Word != "" {
			items = append(items, slashmatch.Item{Name: slot.Word})
			continue
		}
		holes = append(holes, slot.Hole)
		hole := ask
		hole.Hole = slot.Hole
		for _, value := range r.values(ctx, command, hole) {
			if _, known := about[value.Text]; !known {
				items = append(items, slashmatch.Item{Name: value.Text, About: value.About})
				about[value.Text] = value.About
			}
		}
	}
	var out []Offer
	for _, hit := range slashmatch.Rank(items, ask.Typing) {
		// A folder takes no space after it, so its entries are offered next
		text := hit.Name
		if !strings.HasSuffix(text, "/") && !strings.HasSuffix(text, string(filepath.Separator)) {
			text += " "
		}
		out = append(out, Offer{Text: text, Shown: hit.Name, About: hit.About})
	}
	if len(out) > 0 {
		return out
	}
	for _, hole := range holes {
		out = append(out, Offer{Shown: "<" + hole + ">", About: command.Help})
	}
	return out
}

// Values a hole of the command takes: the command's own, otherwise those of a registrant that fills holes of that name, read within their
// time; a reading that fails or runs over gives none
func (r *Registry) values(ctx context.Context, command Command, ask Ask) []Value {
	ctx, cancel := context.WithTimeout(ctx, valuesWait)
	defer cancel()
	read := func(fill func(ctx context.Context, ask Ask) ([]Value, bool)) (values []Value, ok bool) {
		defer func() {
			if recovered := recover(); recovered != nil {
				log.Error().Any("panic", recovered).Str("command", command.Name).Msg("Reading the values of a command's hole failed")
				values, ok = nil, false
			}
		}()
		return fill(ctx, ask)
	}
	if command.Values != nil {
		if values, ok := read(func(ctx context.Context, ask Ask) ([]Value, bool) { return command.Values(ctx, ask), true }); ok && len(values) > 0 {
			return values
		}
	}
	for _, filler := range r.fillers() {
		if values, ok := read(filler.Fill); ok {
			return values
		}
	}
	return nil
}

// Registrants that fill holes, those of the registries nested in this one in their place
func (r *Registry) fillers() []Filler {
	var out []Filler
	for _, registrant := range r.registrants.All() {
		if nested, ok := registrant.(*Registry); ok {
			out = append(out, nested.fillers()...)
		} else if filler, ok := registrant.(Filler); ok {
			out = append(out, filler)
		}
	}
	return out
}
