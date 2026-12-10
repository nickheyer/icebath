package app

import (
	"cmp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	slashv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/slash/v1"
	"github.com/nickheyer/icebath/v2/pkg/slashmatch"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
)

// Delay after typing before querying the server for slash argument completions.
const completeWait = 60 * time.Millisecond

// complete updates slash command or argument completions for the current prompt.
func (c *chat) complete() tea.Cmd {
	asked := c.slashed.Add(1)
	value := c.composer.Value()
	typed, slashed := strings.CutPrefix(value, "/")
	if !slashed || strings.Contains(typed, "\n") {
		return nil
	}
	name, _, spaced := strings.Cut(typed, " ")
	if !spaced {
		c.composer.Offer(value, c.names(name), 0)
		return nil
	}
	command, known := c.command(value)
	request := &slashv1.CompleteRequest{Profile: c.on(), Line: value, Session: c.id, Folder: cmp.Or(c.folder, c.kit.Env.WorkDir()),
		Surface: "tui"}
	// Local and screen commands query server completions using their usage string and canonical name.
	shift := 0
	var fill func(kit *tui.Kit, hole string, words []string) []cards.Offer
	if known && c.answers(command.GetName()) {
		if command.GetUsage() == "" {
			c.composer.Offer(value, nil, 0)
			return nil
		}
		request.Usage = command.GetUsage()
		if named := command.GetName(); named != name {
			request.Line = "/" + named + strings.TrimPrefix(typed, name)
			shift = utf8.RuneCountInString(named) - utf8.RuneCountInString(name)
		}
		fill = c.fills(command.GetName())
	}
	help := command.GetHelp()
	ctx, still := c.kit.Env.Ctx, c.kit.Still()
	_, argument, _ := strings.Cut(typed, " ")
	done, typing := slashmatch.Words(argument)
	return tui.Reread(c, func() func() bool {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(completeWait):
		}
		if c.slashed.Load() != asked {
			return nil
		}
		// Prepend screen-provided values before server offers.
		own := screenValues(still, fill, request.Usage, done, typing)
		response, err := c.desk.slash.Complete(ctx, request)
		offers, from := append(own, cards.Offer{Display: "Completion is unavailable", Meta: safeLine(lang.Reason(err))}), utf8.RuneCountInString(value)-
			utf8.RuneCountInString(typing)
		if err == nil {
			offers, from = own, int(response.GetFrom())-shift
			for _, offer := range response.GetOffers() {
				// Fall back to command help when a placeholder hint has no description.
				about := offer.GetAbout()
				if offer.GetText() == "" && about == "" {
					about = help
				}
				if offer.GetText() == "" && len(own) > 0 || slices.ContainsFunc(own, func(o cards.Offer) bool { return o.Text == offer.GetText() }) {
					continue
				}
				// Sanitize display and metadata fields while preserving the raw insertion text.
				offers = append(offers, cards.Offer{Text: offer.GetText(), Display: offerLabel(offer.GetShown(), offer.GetText()), Meta: safeLine(about),
					Group: safeLine(offer.GetGroup())})
			}
		}
		return func() bool {
			if c.slashed.Load() != asked || c.composer.Value() != value {
				return false
			}
			c.composer.Offer(value, offers, from)
			return true
		}
	})
}

// renamed refreshes name completions if the command popup is open while commands reload.
func (c *chat) renamed() bool {
	value := c.composer.Value()
	typed, slashed := strings.CutPrefix(value, "/")
	if !slashed || strings.ContainsAny(typed, " \n") || !c.composer.Completing() {
		return false
	}
	c.composer.Offer(value, c.names(typed), 0)
	return true
}

// names ranks matching slash commands and skills for the typed prefix.
func (c *chat) names(typed string) []cards.Offer {
	if slices.ContainsFunc(c.kit.Screens(), func(screen tui.Screen) bool { return slices.Contains(screen.Aliases, typed) }) {
		return nil
	}
	catalog := c.catalog()
	items := make([]slashmatch.Item, len(catalog))
	byName := make(map[string]*slashv1.Command, len(catalog))
	for i, command := range catalog {
		items[i] = rankedAs(command)
		byName[command.GetName()] = command
	}
	var offers []cards.Offer
	for _, hit := range slashmatch.Rank(items, typed) {
		command := byName[hit.Name]
		name, about := command.GetName(), command.GetHelp()
		if hit.Alias != "" {
			name, about = hit.Alias, strings.TrimSpace("Same as /"+command.GetName()+". "+about)
		}
		// Sanitize skill names and descriptions loaded from disk.
		offers = append(offers, cards.Offer{Text: "/" + name + " ", Display: "/" + safeLine(name), Meta: safeLine(about), Group: heading(command)})
	}
	return offers
}

// rankedAs converts a Command proto into a slashmatch.Item.
func rankedAs(command *slashv1.Command) slashmatch.Item {
	item := slashmatch.Item{Name: command.GetName(), Aliases: command.GetAliases(), About: command.GetHelp(), Bundled: command.GetBundled(),
		Uses: command.GetUses()}
	switch {
	case command.GetSkill():
		item.Kind = slashmatch.Skill
	case command.GetExtra():
		item.Kind = slashmatch.Extra
	}
	return item
}

// fills returns the screen completion provider for command name, or nil.
func (c *chat) fills(name string) func(kit *tui.Kit, hole string, words []string) []cards.Offer {
	for _, screen := range c.kit.Screens() {
		if screen.Values != nil && (slices.Contains(screen.Slash, name) || slices.Contains(screen.Aliases, name)) {
			return screen.Values
		}
	}
	return nil
}

// screenValues ranks screen-provided completion offers for the current argument slot.
func screenValues(kit *tui.Kit, fill func(kit *tui.Kit, hole string, words []string) []cards.Offer, usage string, done []string,
	typing string) []cards.Offer {
	if fill == nil {
		return nil
	}
	var items []slashmatch.Item
	byText := map[string]cards.Offer{}
	for _, slot := range slashmatch.Next(usage, done) {
		if slot.Hole == "" {
			continue
		}
		for _, offer := range fill(kit, slot.Hole, done) {
			if _, seen := byText[offer.Text]; !seen && offer.Text != "" {
				byText[offer.Text] = offer
				items = append(items, slashmatch.Item{Name: offer.Text, About: offer.Meta})
			}
		}
	}
	var out []cards.Offer
	for _, hit := range slashmatch.Rank(items, typing) {
		offer := byText[hit.Name]
		// Sanitize screen offer labels and metadata.
		offer.Display, offer.Meta = offerLabel(offer.Display, hit.Name), safeLine(offer.Meta)
		if !strings.HasSuffix(offer.Text, "/") {
			offer.Text += " "
		}
		out = append(out, offer)
	}
	return out
}

// answers reports whether command name is handled locally by the app or a screen.
func (c *chat) answers(name string) bool {
	if slices.ContainsFunc(locals(), func(local command) bool { return local.name == name || slices.Contains(local.aliases, name) }) {
		return true
	}
	return slices.ContainsFunc(c.kit.Screens(), func(screen tui.Screen) bool {
		return slices.Contains(screen.Slash, name) || slices.Contains(screen.Aliases, name)
	})
}
