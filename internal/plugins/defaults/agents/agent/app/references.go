package app

import (
	"cmp"
	"regexp"
	"strconv"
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

// openQuote matches an @ prefix with an unclosed quote so completions may contain spaces.
var openQuote = regexp.MustCompile("^@[A-Za-z][A-Za-z0-9_-]*:[`\"'][^`\"']*$")

// mentioned returns the trailing @ reference at the end of the prompt when the cursor is at the end, and its rune offset.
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

// mention requests server completions for the trailing @ reference asynchronously, returning nil if no @ reference is active.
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
			offers = append(offers, offered(offer))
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

// offered converts a server reference completion into a sanitized menu offer.
func offered(offer *referencesv1.Offer) cards.Offer {
	return cards.Offer{Text: offer.GetText(), Display: offerLabel(offer.GetDisplay(), offer.GetText()), Meta: safeLine(offer.GetMeta())}
}

// offerLabel sanitizes the display label (or raw text) for the completion menu, quoting it if sanitization leaves it empty.
func offerLabel(display, text string) string {
	label := cmp.Or(display, text)
	shown := safeLine(label)
	if shown == "" && label != "" {
		shown = strconv.QuoteToASCII(label)
	}
	return shown
}

// attached renders the attached and failed @ reference summary block beneath a user message.
func (d *drawer) attached(message *sessionsv1.Message) {
	var took []string
	failed := false
	for _, one := range message.GetAttachments() {
		if one.GetFailure() == "" {
			took = append(took, safeLine(one.GetReference())+" "+strs.Count(int(one.GetTokens()), "token"))
		} else {
			failed = true
		}
	}
	if len(took) == 0 && !failed {
		return
	}
	d.gap()
	if len(took) > 0 {
		d.text("", "Attached "+strings.Join(took, " · "), d.dim)
	}
	bad := func(text string) string { return render.Bad(text, d.look) }
	for _, one := range message.GetAttachments() {
		if one.GetFailure() != "" {
			reference, failure := safeLine(one.GetReference()), safe(one.GetFailure())
			d.text(bad(d.look.Glyphs.Fail), reference+" not attached: "+failure, bad)
		}
	}
}
