package app

import (
	"cmp"
	"regexp"
	"strings"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	referencesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/references/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
)

// A prefix and the quote its value was opened with and not closed yet, which a word being completed may hold spaces after
var openQuote = regexp.MustCompile("^@[A-Za-z][A-Za-z0-9_-]*:[`\"'][^`\"']*$")

// The @ word the prompt ends with as the cursor stands at its end, and the place in runes it starts at; false for a prompt that ends with
// none, or whose cursor stands elsewhere
func (c *chat) mentioned() (string, int, bool) {
	value := c.composer.Value()
	if c.composer.Offset() != utf8.RuneCountInString(value) {
		return "", 0, false
	}
	at := strings.LastIndexByte(value, '@')
	for at >= 0 {
		if at == 0 || strings.ContainsRune(" \t\n([{", rune(value[at-1])) {
			break
		}
		at = strings.LastIndexByte(value[:at], '@')
	}
	if at < 0 {
		return "", 0, false
	}
	word := value[at:]
	if strings.ContainsAny(word, " \t\n") && !openQuote.MatchString(word) {
		return "", 0, false
	}
	return word, utf8.RuneCountInString(value[:at]), true
}

// Offers what the @ word being typed completes to, read from the server off the UI loop: the prefixes it starts and what it matches with
// none, then the paths, the commits or the values of the prefix typed; nil when the prompt ends with no @ word
func (c *chat) mention() tea.Cmd {
	word, start, ok := c.mentioned()
	if !ok || c.desk.references == nil {
		return nil
	}
	value := c.composer.Value()
	request := &referencesv1.CompleteRequest{Profile: c.on(), SessionId: c.id, Word: word, Directory: cmp.Or(c.folder, c.kit.Env.WorkDir()),
		Limit: completions}
	return tui.Reread(c, func() func() bool {
		response, err := c.desk.references.Complete(c.kit.Env.Ctx, request)
		if err != nil {
			return nil
		}
		offers := make([]cards.Offer, 0, len(response.GetOffers()))
		for _, offer := range response.GetOffers() {
			offers = append(offers, cards.Offer{Text: offer.GetText(), Display: cmp.Or(offer.GetDisplay(), offer.GetText()), Meta: offer.GetMeta()})
		}
		return func() bool {
			if c.composer.Value() != value {
				return false
			}
			c.composer.Offer(value, offers, start)
			return true
		}
	})
}

// Rows under a message the person sent of what its @ references attached: those that attached on one line with the tokens each took, then
// each that attached nothing with why
func (d *drawer) attached(message *sessionsv1.Message) {
	var took []string
	for _, one := range message.GetAttachments() {
		if one.GetFailure() == "" {
			took = append(took, one.GetReference()+" "+strs.Count(int(one.GetTokens()), "token"))
		}
	}
	if len(took) > 0 {
		d.add(render.Truncate(render.Dim("  Attached "+strings.Join(took, " · "), d.look), d.w, d.look))
	}
	for _, one := range message.GetAttachments() {
		if one.GetFailure() == "" {
			continue
		}
		wrapped := render.Wrap(one.GetReference()+" not attached: "+one.GetFailure(), max(d.w-4, 1))
		for i, line := range strings.Split(wrapped, "\n") {
			lead := "  " + d.look.Glyphs.Fail + " "
			if i > 0 {
				lead = "    "
			}
			d.add(render.Bad(lead+line, d.look))
		}
	}
}
