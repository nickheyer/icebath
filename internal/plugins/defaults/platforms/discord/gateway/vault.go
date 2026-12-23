package gateway

import (
	"context"
	"crypto/rand"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// One-time code card limits: Discord caps a modal title and an input label at 45 characters and an embed title at 256, and the page's
// hint is cut at 300 characters. codePrefix marks the card's button and modal, and codeInput names the modal's text field.
const (
	modalText  = 45
	embedTitle = 256
	hintLimit  = 300
	codeLength = 32
	codePrefix = "~vault-"
	codeInput  = "icebath_vault_code_value"
	codeColor  = 0xF1C40F
)

// Notes shown about a one-time code card.
const (
	codeEnded     = "This code request has ended."
	codeNotAuthor = "Only the person whose request asked for this code can enter it."
	codeTaken     = "Code submitted."
	codeExpired   = "This prompt expired."
)

// codeCard is one posted one-time code card waiting for its author to enter the code.
type codeCard struct {
	// Author allowed to open the modal, the page asking, and where the card was posted.
	user, site, channel, message string
	// Card body and embed title, kept to restore the card when it is retired.
	text, title string
	submit      func(code string) bool
	deadline    time.Time
}

// CodeCard posts the card a browser vault request asks through for a one-time code in chat (inside thread when set), answerable only
// by the user with ID author. It returns once the card is shown; ctx ends when the request settles, and the card retires then.
func (b *bot) CodeCard(ctx context.Context, chat, thread, author string, ask browser.CodeAsk) error {
	return b.askCode(ctx, gateway.Chat{ID: chat, Thread: thread}, author, ask.Site, ask.Hint, ask.Deadline, ask.Submit)
}

// askCode posts a card asking user for the one-time code that site sent them, and returns once the card is shown. Only user can open
// its modal, and the code goes from the modal straight to submit: it is never posted, echoed or logged. The card retires itself when
// ctx ends or deadline passes, which is when the request can no longer be answered.
func (b *bot) askCode(ctx context.Context, chat gateway.Chat, user, site, hint string, deadline time.Time,
	submit func(code string) bool) error {
	token := rand.Text()
	text := "The page at " + site + " sent you a one-time code. Press Enter code to type it privately. It is never posted in this chat."
	if hint = strs.Line(hint); hint != "" {
		text += "\n" + strs.Head(hint, hintLimit)
	}
	title := strs.Fit("Verification code for "+site, embedTitle, "...")
	send := &discordgo.MessageSend{Content: text, AllowedMentions: b.mentions(),
		Embeds: []*discordgo.MessageEmbed{{Title: title, Color: codeColor}},
		Components: []discordgo.MessageComponent{discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			discordgo.Button{Label: "Enter code", Style: discordgo.PrimaryButton, CustomID: codePrefix + token}}}}}
	posted, err := b.session.ChannelMessageSendComplex(target(chat), send, discordgo.WithContext(ctx))
	if err != nil {
		return settled(err)
	}
	b.remember(posted.ID)
	b.mu.Lock()
	if b.codes == nil {
		b.codes = map[string]*codeCard{}
	}
	b.codes[token] = &codeCard{user: user, site: site, channel: target(chat), message: posted.ID, text: text, title: title, submit: submit,
		deadline: deadline}
	b.mu.Unlock()
	go b.retireCode(ctx, token, deadline)
	return nil
}

// retireCode ends the card once the request settles, its deadline passes, or the connection closes.
func (b *bot) retireCode(ctx context.Context, token string, deadline time.Time) {
	timer := time.NewTimer(max(time.Until(deadline), 0))
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	case <-b.link.Context().Done():
	}
	b.endCode(token, codeEnded)
}

// liveCode returns the card for token while it can still be answered.
func (b *bot) liveCode(token string) *codeCard {
	b.mu.Lock()
	defer b.mu.Unlock()
	card := b.codes[token]
	if card == nil || !card.deadline.IsZero() && time.Now().After(card.deadline) {
		return nil
	}
	return card
}

// endCode removes the card for token and replaces its button with footer.
func (b *bot) endCode(token, footer string) {
	b.mu.Lock()
	card := b.codes[token]
	delete(b.codes, token)
	b.mu.Unlock()
	if card == nil {
		return
	}
	ctx, cancel := context.WithTimeout(b.link.Context(), callLimit)
	defer cancel()
	edit := discordgo.NewMessageEdit(card.channel, card.message)
	edit.Content = &card.text
	edit.Embeds = &[]*discordgo.MessageEmbed{{Title: card.title, Color: codeColor, Footer: &discordgo.MessageEmbedFooter{Text: footer}}}
	edit.Components = &[]discordgo.MessageComponent{}
	if _, err := b.session.ChannelMessageEditComplex(edit, discordgo.WithContext(ctx)); err != nil {
		b.link.Log().Debug().Err(err).Msg("Could not retire the one-time code card")
	}
}

// codeAllowed reports whether the clicker passes the chat's access rules and is the author the card asks.
func (b *bot) codeAllowed(i *discordgo.Interaction, card *codeCard) bool {
	user, member := i.User, i.Member
	if member != nil {
		user = member.User
	}
	if user == nil || user.ID != card.user {
		return false
	}
	place := b.place(i.ChannelID, i.GuildID)
	person := b.person(user, member, place.Kind == gateway.Direct, true)
	person.Roles = b.roleNames(i.GuildID, person.Roles)
	return b.link.Lets(place, person)
}

// vaultPressed answers a press on a one-time code card's button by opening the code modal for its author, and reports whether the
// press belonged to such a card. Anyone else is told privately that only the author can enter the code.
func (b *bot) vaultPressed(i *discordgo.Interaction, data string) bool {
	token, ok := strings.CutPrefix(data, codePrefix)
	if !ok {
		return false
	}
	ctx, cancel := context.WithTimeout(b.link.Context(), pressWait)
	defer cancel()
	card := b.liveCode(token)
	var response *discordgo.InteractionResponse
	switch {
	case card == nil:
		response = privateNote(codeEnded)
	case !b.codeAllowed(i, card):
		response = privateNote(codeNotAuthor)
	default:
		response = &discordgo.InteractionResponse{Type: discordgo.InteractionResponseModal, Data: &discordgo.InteractionResponseData{
			CustomID: codePrefix + token, Title: strs.Fit("Code for "+card.site, modalText, "..."),
			Components: []discordgo.MessageComponent{discordgo.ActionsRow{Components: []discordgo.MessageComponent{
				discordgo.TextInput{CustomID: codeInput, Label: "One-time code", Style: discordgo.TextInputShort, Required: true,
					MinLength: 1, MaxLength: codeLength}}}}}}
	}
	if err := b.session.InteractionRespond(i, response, discordgo.WithContext(ctx)); err != nil {
		b.link.Log().Warn().Err(err).Msg("Failed to answer a one-time code button in time")
	}
	return true
}

// coded hands the code typed into a one-time code modal to the waiting request. The code never becomes a message: the author gets a
// private note, and the card loses its button.
func (b *bot) coded(i *discordgo.Interaction) {
	if i == nil || i.Type != discordgo.InteractionModalSubmit {
		return
	}
	data := i.ModalSubmitData()
	token, ok := strings.CutPrefix(data.CustomID, codePrefix)
	if !ok {
		return
	}
	code := strings.TrimSpace(modalValue(data.Components, codeInput))
	ctx, cancel := context.WithTimeout(b.link.Context(), pressWait)
	defer cancel()
	card := b.liveCode(token)
	var response *discordgo.InteractionResponse
	footer := ""
	switch {
	case card == nil:
		response = privateNote(codeEnded)
	case !b.codeAllowed(i, card):
		response = privateNote(codeNotAuthor)
	case code == "":
		// A blank entry submits nothing and ends nothing, so the button stays live for another try.
		response = &discordgo.InteractionResponse{Type: discordgo.InteractionResponseDeferredMessageUpdate}
	case card.submit(code):
		response, footer = privateNote(codeTaken), codeTaken
	default:
		response, footer = privateNote(codeEnded), codeExpired
	}
	if err := b.session.InteractionRespond(i, response, discordgo.WithContext(ctx)); err != nil {
		b.link.Log().Warn().Err(err).Msg("Failed to answer a one-time code entry in time")
	}
	if footer != "" {
		b.endCode(token, footer)
	}
}

// privateNote builds an ephemeral interaction reply.
func privateNote(text string) *discordgo.InteractionResponse {
	return &discordgo.InteractionResponse{Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{Content: text, Flags: discordgo.MessageFlagsEphemeral}}
}

// modalValue returns the value of the text input named id among a submitted modal's components.
func modalValue(components []discordgo.MessageComponent, id string) string {
	for _, component := range components {
		switch held := component.(type) {
		case *discordgo.ActionsRow:
			if value := modalValue(held.Components, id); value != "" {
				return value
			}
		case *discordgo.TextInput:
			if held.CustomID == id {
				return held.Value
			}
		}
	}
	return ""
}
