package gateway

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"strings"
	"time"

	"github.com/slack-go/slack"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// One-time code card identifiers and limits: the card's button action, the modal's callback, its input block and field, the longest
// code, the hint cut, Slack's 24-character cap on a modal title and submit label, a section's 3000 characters, and the most cards kept.
const (
	codeOpen    = "icebath_vault_code_open"
	codeSubmit  = "icebath_vault_code_submit"
	codeBlock   = "icebath_vault_code_block"
	codeInput   = "icebath_vault_code_value"
	codeLength  = 32
	hintLimit   = 300
	modalTitle  = 24
	sectionText = 3000
	codesKept   = 200
)

// Notes shown about a one-time code card.
const (
	codeEnded     = "This code request has ended."
	codeNotAuthor = "Only the person whose request asked for this code can enter it."
	codeTaken     = "Code submitted."
)

// codeCard is one posted one-time code card waiting for its author to enter the code. The button carries an opaque token, never the
// code or the session.
type codeCard struct {
	submit func(code string) bool
	// Author allowed to open the modal, and the workspace the card was posted in.
	user, team string
	site       string
	// Where the card was posted and its body, kept to retire it.
	channel, ts, text string
	deadline          time.Time
}

// CodeCard posts the card a browser vault request asks through for a one-time code, answerable only by author in chat and thread.
// It returns once the card is shown; ctx ends when the request settles, and the card retires then.
func (a *app) CodeCard(ctx context.Context, chat, thread, author string, ask browser.CodeAsk) error {
	return a.askCode(ctx, gateway.Chat{ID: chat, Thread: thread}, author, ask.Site, ask.Hint, ask.Deadline, ask.Submit)
}

// askCode posts a card asking user for the one-time code that site sent them, and returns once the card is shown. Only user, in the
// workspace the card was posted to, can open its private modal, and the code goes from the modal submission straight to submit: it is
// never posted, echoed or logged. The card retires itself when ctx ends or deadline passes.
func (a *app) askCode(ctx context.Context, chat gateway.Chat, user, site, hint string, deadline time.Time,
	submit func(code string) bool) error {
	token := rand.Text()
	title := "Verification code for " + site
	escape := escaped()
	body := "The page at " + escape.Replace(site) + " sent you a one-time code. Press Enter code to type it privately. It is never " +
		"posted in this chat."
	if hint = strs.Line(hint); hint != "" {
		body += "\n" + escape.Replace(strs.Head(hint, hintLimit))
	}
	text := strs.Head("*"+escape.Replace(title)+"*\n"+body, sectionText)
	button := slack.NewButtonBlockElement(codeOpen, token, slack.NewTextBlockObject(slack.PlainTextType, "Enter code", false, false))
	button.Style = slack.StylePrimary
	blocks := []slack.Block{slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, text, false, false), nil, nil),
		slack.NewActionBlock("", button)}
	var ts, channel, team string
	err := a.through(chat, func(w workspace) error {
		options := append(a.posting(chat, false), slack.MsgOptionText(title, false), slack.MsgOptionBlocks(blocks...))
		posted, at, err := w.api.PostMessageContext(ctx, chat.ID, options...)
		channel, ts, team = posted, at, w.team
		return err
	})
	if err != nil {
		return settled(err)
	}
	a.mu.Lock()
	a.codes.put(token, &codeCard{submit: submit, user: user, team: team, site: site, channel: strs.Filled(channel, chat.ID), ts: ts,
		text: text, deadline: deadline}, codesKept)
	a.mu.Unlock()
	go a.retireCode(ctx, token, deadline)
	return nil
}

// retireCode ends the card once the request settles, its deadline passes, or the connection closes.
func (a *app) retireCode(ctx context.Context, token string, deadline time.Time) {
	timer := time.NewTimer(max(time.Until(deadline), 0))
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	case <-a.link.Context().Done():
	}
	a.endCode(token, codeEnded)
}

// liveCode returns the card for token while it can still be answered.
func (a *app) liveCode(token string) *codeCard {
	a.mu.Lock()
	defer a.mu.Unlock()
	card, ok := a.codes.get(token)
	if !ok || !card.deadline.IsZero() && time.Now().After(card.deadline) {
		return nil
	}
	return card
}

// endCode removes the card for token and replaces its button with notice.
func (a *app) endCode(token, notice string) {
	a.mu.Lock()
	card, ok := a.codes.get(token)
	a.codes.forget(token)
	a.mu.Unlock()
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(a.link.Context(), 30*time.Second)
	defer cancel()
	blocks := []slack.Block{slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, card.text, false, false), nil, nil),
		slack.NewContextBlock("", slack.NewTextBlockObject(slack.MarkdownType, "_"+notice+"_", false, false))}
	if _, _, _, err := a.in(card.team).api.UpdateMessageContext(ctx, card.channel, card.ts, slack.MsgOptionText(notice, false),
		slack.MsgOptionBlocks(blocks...)); err != nil {
		a.link.Log().Debug().Err(err).Msg("Could not retire the one-time code card")
	}
}

// authored reports whether the person answering is the card's author in the card's workspace.
func (card *codeCard) authored(user, team string) bool {
	return user == card.user && (card.team == "" || team == "" || team == card.team)
}

// codeOpened answers a press on a one-time code card's button by opening the private modal for its author. Anyone else, and anyone
// the chat's access rules turn away, is told privately that only the author can enter the code.
func (a *app) codeOpened(w workspace, press slack.InteractionCallback, token string) {
	card := a.liveCode(token)
	user, team := press.User.ID, strs.Filled(press.Team.ID, press.User.TeamID)
	place := a.pressedIn(w, press, strs.Filled(press.Container.MessageTs, press.Message.Timestamp))
	refusal := ""
	switch {
	case card == nil:
		refusal = codeEnded
	case !card.authored(user, team) || !a.link.Lets(place, a.person(w, user)):
		refusal = codeNotAuthor
	}
	ctx, cancel := context.WithTimeout(a.link.Context(), 30*time.Second)
	defer cancel()
	if refusal != "" {
		if err := a.ephemeral(ctx, w, place, user, refusal, nil); err != nil {
			a.link.Log().Debug().Err(err).Msg("Could not tell a Slack user why the code card refused them")
		}
		return
	}
	input := slack.NewPlainTextInputBlockElement(nil, codeInput).WithMaxLength(codeLength)
	view := slack.ModalViewRequest{Type: slack.VTModal, CallbackID: codeSubmit, PrivateMetadata: token,
		Title:  slack.NewTextBlockObject(slack.PlainTextType, strs.Head("One-time code", modalTitle), false, false),
		Submit: slack.NewTextBlockObject(slack.PlainTextType, strs.Head("Enter code", modalTitle), false, false),
		Blocks: slack.Blocks{BlockSet: []slack.Block{slack.NewInputBlock(codeBlock,
			slack.NewTextBlockObject(slack.PlainTextType, strs.Head("Code for "+card.site, 2000), false, false), nil, input)}}}
	// A failed open leaves the card live for another try.
	if _, err := w.api.OpenViewContext(ctx, press.TriggerID, view); err != nil {
		a.link.Log().Warn().Err(err).Msg("Could not open the one-time code window in Slack")
	}
}

// submission decodes a view_submission payload.
type submission struct {
	Type string `json:"type"`
	User struct {
		ID   string `json:"id"`
		Team string `json:"team_id"`
	} `json:"user"`
	Team struct {
		ID string `json:"id"`
	} `json:"team"`
	View struct {
		Callback string `json:"callback_id"`
		Metadata string `json:"private_metadata"`
		State    struct {
			Values map[string]map[string]struct {
				Value string `json:"value"`
			} `json:"values"`
		} `json:"state"`
	} `json:"view"`
}

// modalRefusal is the acknowledgement that keeps a modal open with a note under one of its fields.
type modalRefusal struct {
	Action string            `json:"response_action"`
	Errors map[string]string `json:"errors"`
}

// codeSubmitted hands the code from a one-time code modal to the waiting request and returns the refusal Slack shows, nil when the
// entry was accepted, or false when payload is not such a submission. The acknowledgement must travel with the Socket Mode ack, so this
// runs before it: a refused entry keeps the modal open with the reason under the field, and an accepted one closes it. The code never
// becomes a message.
func (a *app) codeSubmitted(payload json.RawMessage) (*modalRefusal, bool) {
	var sent submission
	if json.Unmarshal(payload, &sent) != nil || sent.Type != "view_submission" || sent.View.Callback != codeSubmit {
		return nil, false
	}
	token := sent.View.Metadata
	card := a.liveCode(token)
	refuse := func(note string) *modalRefusal {
		return &modalRefusal{Action: "errors", Errors: map[string]string{codeBlock: note}}
	}
	if card == nil {
		return refuse(codeEnded), true
	}
	if !card.authored(sent.User.ID, strs.Filled(sent.Team.ID, sent.User.Team)) {
		return refuse(codeNotAuthor), true
	}
	// A code pasted with a stray space or line break is still the code.
	code := strings.TrimSpace(sent.View.State.Values[codeBlock][codeInput].Value)
	if accepted := code != "" && card.submit(code); !accepted {
		go a.endCode(token, codeEnded)
		return refuse(codeEnded), true
	}
	go a.endCode(token, codeTaken)
	return nil, true
}
