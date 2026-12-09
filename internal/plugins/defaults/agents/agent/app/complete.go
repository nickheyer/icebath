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

// Pause after the last key before asking the server what a slash line argument takes, so a word typed fast asks once
const completeWait = 60 * time.Millisecond

// Offers completions for the slash line being typed. While the name is typed, it is matched here at once against every command the window
// lists, anywhere in a name, an alias or what the command does, and ranked the same way the slash list ranks them. After the name, the
// server is asked off the UI loop once the keys rest, for the skills a skill line stacks and the words and live values the argument takes
// at the typed place. An answer that a later key outran is dropped, and when the server can't be asked a row says completion is
// unavailable and gives the reason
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
	// A command the app answers itself, from its own list or a screen, completes by its usage with the values that the server command with the
	// same name takes. A line typed with an alias goes to the server under the command name, and the offset where the offers start replacing
	// moves back by the length difference. A command with an empty usage is offered nothing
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
		// The screen's own values for its holes come first, then the offers from the server that the screen did not already give
		own := screenValues(still, fill, request.Usage, done, typing)
		response, err := c.desk.slash.Complete(ctx, request)
		offers, from := append(own, cards.Offer{Display: "Completion is unavailable", Meta: safeLine(lang.Reason(err))}), utf8.RuneCountInString(value)-
			utf8.RuneCountInString(typing)
		if err == nil {
			offers, from = own, int(response.GetFrom())-shift
			for _, offer := range response.GetOffers() {
				// A row that only says what a hole takes shows what the command does when the server has no description for it, and is
				// skipped when the screen offered its own values
				about := offer.GetAbout()
				if offer.GetText() == "" && about == "" {
					about = help
				}
				if offer.GetText() == "" && len(own) > 0 || slices.ContainsFunc(own, func(o cards.Offer) bool { return o.Text == offer.GetText() }) {
					continue
				}
				// An offer can quote a stored title, a skill's description or a value from the workspace, so what the menu draws of it goes
				// through offerLabel and safeLine, and the text that goes into the prompt is the text the server sent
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

// Offers the commands matching the typed name again after the server commands were read again, while the popup is open on a name
func (c *chat) renamed() bool {
	value := c.composer.Value()
	typed, slashed := strings.CutPrefix(value, "/")
	if !slashed || strings.ContainsAny(typed, " \n") || !c.composer.Completing() {
		return false
	}
	c.composer.Offer(value, c.names(typed), 0)
	return true
}

// Rows for the commands matching the typed name anywhere in a name, an alias or what the command does, ranked: icebath's own commands and
// those a user, an extension or a project brings, then the skills by how much they were used. Each row sits under the heading for what
// brought its command, and an alias match says which command it stands for. A name a screen answers that no list shows is offered
// nothing, so enter runs it as typed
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
		// A skill's name and description come from its own files, so the menu draws them through safeLine
		offers = append(offers, cards.Offer{Text: "/" + name + " ", Display: "/" + safeLine(name), Meta: safeLine(about), Group: heading(command)})
	}
	return offers
}

// The command in the form the slash list ranking uses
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

// Returns the function a command's screen uses to fill its usage holes, nil when no screen fills them for the command
func (c *chat) fills(name string) func(kit *tui.Kit, hole string, words []string) []cards.Offer {
	for _, screen := range c.kit.Screens() {
		if screen.Values != nil && (slices.Contains(screen.Slash, name) || slices.Contains(screen.Aliases, name)) {
			return screen.Values
		}
	}
	return nil
}

// Rows for the values a screen offers for the holes at the typed place, matched against the word being typed and ranked the same way the
// server ranks its offers. A folder value ends without a trailing space, so its entries come next. Read off the UI loop on a still kit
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
		// A screen's value can be a stored title or a path, drawn through offerLabel and safeLine
		offer.Display, offer.Meta = offerLabel(offer.Display, hit.Name), safeLine(offer.Meta)
		if !strings.HasSuffix(offer.Text, "/") {
			offer.Text += " "
		}
		out = append(out, offer)
	}
	return out
}

// Whether the app answers the named command itself, from the window's own commands or a screen, rather than the server
func (c *chat) answers(name string) bool {
	if slices.ContainsFunc(locals(), func(local command) bool { return local.name == name || slices.Contains(local.aliases, name) }) {
		return true
	}
	return slices.ContainsFunc(c.kit.Screens(), func(screen tui.Screen) bool {
		return slices.Contains(screen.Slash, name) || slices.Contains(screen.Aliases, name)
	})
}
