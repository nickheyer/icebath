package slash

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/pkg/slashmatch"
)

// Ask provides context and partial argument tokens when completing a slash command.
type Ask struct {
	Config *config.Config
	// Command name without the leading slash.
	Command string
	// Target session ID, working directory, and client platform, or empty if unavailable.
	Session, Folder, Platform string
	// Completed argument words, current partial token, and target usage placeholder name (for example, name, @profile, n).
	Words  []string
	Typing string
	Hole   string
}

// Value represents a single completion candidate and optional description.
type Value struct {
	Text, About string
}

// Filler provides completion candidates for shared usage placeholders (such as @profile) across commands.
type Filler interface {
	Fill(ctx context.Context, ask Ask) ([]Value, bool)
}

// Where describes the completion context and an optional usage for a command of the client's own.
type Where struct {
	Session, Folder, Platform string
	Usage                     string
	// Client is what the caller's client declared about itself. Its Surface is Platform when left empty.
	Client surface.Client
	// Link is what the server knows about the connection the caller came over (LinkOf), which decides the commands and verbs it is
	// offered. A zero Link leaves the checks that need the connection out.
	Link Link
}

// caller returns who the completion is for: the client on the surface Where names, over the connection Where knows.
func (w Where) caller() Caller {
	client := w.Client
	if client.Surface == "" {
		client.Surface = w.Platform
	}
	return Caller{Client: client, Link: w.Link}
}

// Offer represents a single completion menu item. Offers without Text are informational (such as placeholder hints).
type Offer struct {
	Text, Shown, About, Group string
}

// Completion stores ranked completion offers and the rune offset in the input line where replacement begins.
type Completion struct {
	Offers []Offer
	From   int
}

// valuesWait caps how long completion waits for a placeholder filler before timing out.
const valuesWait = 2 * time.Second

// Command group headings displayed in completion menus.
const (
	GroupCommands = "Commands"
	GroupOwn      = "Your commands"
	GroupExtras   = "Extensions"
	GroupProject  = "This project"
	GroupSkills   = "Skills"
	GroupBundles  = "Skill bundles"
)

// Group returns the display heading for the command.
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

// Item converts the command into a slashmatch ranking item.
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

// visible returns the commands offered to the caller where describes.
func (r *Registry) visible(cfg *config.Config, where Where) []Command {
	return r.Offering(cfg, where.caller(), where.Folder)
}

// keeps reports whether the command's rules keep caller from the word offered next after the finished words done: the verb words of
// both together (VerbOf) make a verb a rule keeps from caller.
func (c Command) keeps(caller Caller, done []string, word string) bool {
	return word != "" && c.Kept(caller, VerbOf(strings.Join(append(slices.Clone(done), word), " "))) != ""
}

// Complete returns completion offers and replacement offset for a typed slash input line.
func (r *Registry) Complete(ctx context.Context, cfg *config.Config, line string, where Where) Completion {
	typed, ok := strings.CutPrefix(line, "/")
	if !ok || strings.Contains(typed, "\n") {
		return Completion{}
	}
	commands := r.visible(cfg, where)
	name, argument, spaced := Split(typed)
	if !spaced {
		return Completion{Offers: names(commands, name)}
	}
	// Locally handled commands (e.g., /model) use where.Usage while inheriting value providers from any matching profile command.
	at := Find(commands, name)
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
	return Completion{Offers: r.arguments(ctx, command, ask, where.caller()), From: from}
}

// names ranks commands matching the typed prefix and returns formatted offers.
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

// stacked returns additional skill offers that can be chained onto a skill command (up to five total, prefixed with /).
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

// arguments collects matching keywords and placeholder values at the current position, or placeholder hints if none match. A verb the
// command's rules keep from caller is not offered.
func (r *Registry) arguments(ctx context.Context, command Command, ask Ask, caller Caller) []Offer {
	slots := slashmatch.Next(command.Usage, ask.Words)
	var items []slashmatch.Item
	about := map[string]string{}
	var holes []string
	for _, slot := range slots {
		if slot.Word != "" {
			if !command.keeps(caller, ask.Words, slot.Word) {
				items = append(items, slashmatch.Item{Name: slot.Word})
			}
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
		// Omit trailing space after directory paths so nested entries can be completed immediately.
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

// values queries the command's Value provider or registered Fillers within valuesWait, recovering from panics.
func (r *Registry) values(ctx context.Context, command Command, ask Ask) []Value {
	ctx, cancel := context.WithTimeout(ctx, valuesWait)
	defer cancel()
	read := func(fill func(ctx context.Context, ask Ask) ([]Value, bool)) (values []Value, ok bool) {
		defer func() {
			if recovered := recover(); recovered != nil {
				log.Error().Any("panic", recovered).Str("command", command.Name).Msg("Slash command completion value provider panicked")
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

// fillers collects all Filler instances across this registry and any nested registries.
func (r *Registry) fillers() []Filler {
	var out []Filler
	for _, item := range r.registrants.All() {
		if nested, ok := inner(item).(*Registry); ok {
			out = append(out, nested.fillers()...)
		} else if filler, ok := inner(item).(Filler); ok {
			out = append(out, filler)
		}
	}
	return out
}
