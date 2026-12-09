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

// Matches an @ prefix followed by an opening quote that has no closing quote, so the word being completed may contain spaces after the
// quote
var openQuote = regexp.MustCompile("^@[A-Za-z][A-Za-z0-9_-]*:[`\"'][^`\"']*$")

// Returns the @ word that ends the prompt while the cursor sits at the prompt end, and the rune offset where the word starts. It returns
// false when the prompt does not end with an @ word or the cursor is elsewhere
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

// Offers completions for the @ word being typed, read from the server off the UI loop. A word without a prefix gets the prefixes that start
// with it and its matches, and a word with a prefix gets the paths, commits or values for that prefix. It returns nil when the prompt does
// not end with an @ word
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

// offered returns a completion ready for the menu. The label and the note can quote a file name, a commit subject or a value from the
// workspace, so each goes through offerLabel and safeLine. The text that goes into the prompt is the text the server sent.
func offered(offer *referencesv1.Offer) cards.Offer {
	return cards.Offer{Text: offer.GetText(), Display: offerLabel(offer.GetDisplay(), offer.GetText()), Meta: safeLine(offer.GetMeta())}
}

// offerLabel returns the label a completion shows in the menu: the label given, otherwise the text, through safeLine. A label with no text
// left after that shows quoted with its escapes spelled out, because the menu would draw the raw text in place of an empty label.
func offerLabel(display, text string) string {
	label := cmp.Or(display, text)
	shown := safeLine(label)
	if shown == "" && label != "" {
		shown = strconv.QuoteToASCII(label)
	}
	return shown
}

// attached adds a block under a user's message with the files its @ references attached: those that attached, on one line with the tokens
// each took, then each that attached nothing, with the reason. The references and the reasons are stored with the message, so they go
// through safeLine and safe before they are drawn.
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
