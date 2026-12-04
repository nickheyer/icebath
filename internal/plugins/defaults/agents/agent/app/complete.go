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
)

// Pause after the last key before the server is asked what the argument of a slash line takes, so a word typed fast asks once
const completeWait = 60 * time.Millisecond

// Offers what the slash line being typed completes to. Its name is found here at once among every command the window lists, anywhere in a
// name, an alias or what the command does, ranked as the slash list ranks them. After the name the server is asked, off the UI loop once
// the keys rest, for the skills a skill's line stacks and the words and live values the argument takes at the place typed. An answer a
// later key outran is dropped, and a server that can't be asked says so in a row with why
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
	// A command the app answers itself, one of its own or a screen's, completes by its usage, with the values the server's command of its
	// name takes, so a line typed with an alias goes as one of the name and the place the offers replace from moves back by the difference;
	// one whose usage takes nothing is offered nothing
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
		// What the screen fills its holes with itself comes first, then what the server offers that it did not
		own := screenValues(still, fill, request.Usage, done, typing)
		response, err := c.desk.slash.Complete(ctx, request)
		offers, from := append(own, cards.Offer{Display: "Completion is unavailable", Meta: tui.Reason(err)}), utf8.RuneCountInString(value)-
			utf8.RuneCountInString(typing)
		if err == nil {
			offers, from = own, int(response.GetFrom())-shift
			for _, offer := range response.GetOffers() {
				// A row that only tells what a hole takes says what the command does where the server knows it not, and goes where the
				// screen offered values of its own
				about := offer.GetAbout()
				if offer.GetText() == "" && about == "" {
					about = help
				}
				if offer.GetText() == "" && len(own) > 0 || slices.ContainsFunc(own, func(o cards.Offer) bool { return o.Text == offer.GetText() }) {
					continue
				}
				offers = append(offers, cards.Offer{Text: offer.GetText(), Display: offer.GetShown(), Meta: about, Group: offer.GetGroup()})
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

// Offers again the commands the name being typed finds once the commands of the server were read again, while the popup is open on a name
func (c *chat) renamed() bool {
	value := c.composer.Value()
	typed, slashed := strings.CutPrefix(value, "/")
	if !slashed || strings.ContainsAny(typed, " \n") || !c.composer.Completing() {
		return false
	}
	c.composer.Offer(value, c.names(typed), 0)
	return true
}

// Rows of the commands the name being typed finds anywhere in a name, an alias or what it does, ranked: icebath's own and those a person,
// an extension or a project brings, then the skills by how much they were used, each under the heading of what brought it, and an alias
// found said with the command it stands for. A name a screen answers that no list shows is offered nothing, so enter runs it as typed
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
		offers = append(offers, cards.Offer{Text: "/" + name + " ", Display: "/" + name, Meta: about, Group: heading(command)})
	}
	return offers
}

// The command as the ranking of the slash list sees it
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

// What the screen of the command fills the holes of its usage with itself, nil for a command no screen fills
func (c *chat) fills(name string) func(kit *tui.Kit, hole string, words []string) []cards.Offer {
	for _, screen := range c.kit.Screens() {
		if screen.Values != nil && (slices.Contains(screen.Slash, name) || slices.Contains(screen.Aliases, name)) {
			return screen.Values
		}
	}
	return nil
}

// Rows of the values a screen fills the holes at the place typed with, found by the word being typed and ranked as the server ranks its
// own. A value that is a folder takes no space after it, so its entries come next. Read off the UI loop on a still kit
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
		offer.Display = cmp.Or(offer.Display, hit.Name)
		if !strings.HasSuffix(offer.Text, "/") {
			offer.Text += " "
		}
		out = append(out, offer)
	}
	return out
}

// Whether the app answers the command of the name itself, as one of the window's own or a screen's, rather than the server
func (c *chat) answers(name string) bool {
	if slices.ContainsFunc(locals(), func(local command) bool { return local.name == name || slices.Contains(local.aliases, name) }) {
		return true
	}
	return slices.ContainsFunc(c.kit.Screens(), func(screen tui.Screen) bool {
		return slices.Contains(screen.Slash, name) || slices.Contains(screen.Aliases, name)
	})
}
