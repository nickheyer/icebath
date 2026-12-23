package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
)

// A prompt card, a question or an approval with its buttons, can fail to appear in ways the person never sees: the chat app rejects
// the card, the send fails before it leaves, or nothing is connected. The agent would then wait out the prompt's whole time limit
// for an answer nobody was asked for. So a card the chat app certainly did not take is posted again in words, to be answered by
// typing; a question that still cannot be shown is handed back to the agent as undeliverable, and one that only waits for the chat
// app to connect is posted when it does. A card whose send may have arrived is left alone, since posting it again could show it
// twice.

// cardOutcome says what became of a prompt card.
type cardOutcome int

const (
	// cardPosted: the card, or the same prompt in words, is in the chat.
	cardPosted cardOutcome = iota
	// cardUnsure: the send was cut off after it left, so the card may be in the chat and is not posted again.
	cardUnsure
	// cardWaits: the chat app is not connected, so the prompt is posted when it is back.
	cardWaits
	// cardLost: the prompt is certainly not in the chat and cannot be put there.
	cardLost
	// cardRefused: the chat app refused the chat or the content for good.
	cardRefused
)

// cardRetry is the longest rate limit a prompt card waits out before it is sent once more.
const cardRetry = 15 * time.Second

// explainLimit bounds posting the text an agent wrote beside a question, so a send that never returns cannot hold the question back.
const explainLimit = 15 * time.Second

// Unasker is implemented by agents whose pending questions can be ended when no chat can show them.
type Unasker interface {
	// Unasked ends the pending question set of session because the chat could not be shown it, so the reply continues without an
	// answer instead of waiting out the question's time limit. With refused the chat app refused the chat or the content for good;
	// otherwise the send failed.
	Unasked(ctx context.Context, session, set string, refused bool) error
}

// cardFailure says what a failed card send means for the prompt.
func cardFailure(err error) cardOutcome {
	var refused *Refusal
	switch {
	case err == nil:
		return cardPosted
	case errors.Is(err, ErrOffline):
		return cardWaits
	case errors.As(err, &refused):
		return cardRefused
	case neverLeft(err):
		return cardLost
	}
	if _, limited := errors.AsType[*Later](err); limited {
		return cardLost
	}
	return cardUnsure
}

// posed posts a prompt card and returns the ID of the message that carries it, the text that was posted, and what became of it. A
// card the chat app turned away before taking it is sent once more after a short rate limit, and otherwise posted as typed, the
// same prompt worded for an answer in text, when there is such a wording. A chat that is gone for good gets no second try.
func (g *Gateway) posed(ctx context.Context, link *Link, r *route, text string, choices []Button, listed bool, asker Person,
	typed string) (carried, posted string, outcome cardOutcome) {
	carried, shown, err := g.offered(ctx, link, r, text, choices, listed, asker)
	if err == nil && shown {
		return carried, text, cardPosted
	}
	if later, limited := errors.AsType[*Later](err); limited {
		if wait := time.Until(later.Until); wait <= cardRetry {
			timer := time.NewTimer(max(wait, 0))
			select {
			case <-ctx.Done():
				timer.Stop()
				return "", text, cardLost
			case <-timer.C:
			}
			if carried, shown, err = g.offered(ctx, link, r, text, choices, listed, asker); err == nil && shown {
				return carried, text, cardPosted
			}
		}
	}
	outcome = cardFailure(err)
	if err == nil {
		// Nothing to post: the prompt had no text.
		return "", text, cardLost
	}
	// A chat that is gone, and a destination that was declined, get the prompt no other way.
	var refused *Refusal
	gone := errors.As(err, &refused) && (refused.Gone || refused.Declined)
	if outcome == cardUnsure || outcome == cardWaits || gone || typed == "" || len(choices) == 0 {
		return "", text, outcome
	}
	link.Log().Warn().Err(err).Msg("A prompt card could not be posted, so the prompt is posted in words")
	carried, shown, err = g.offered(ctx, link, r, typed, nil, false, Person{})
	if err == nil && shown {
		return carried, typed, cardPosted
	}
	if again := cardFailure(err); again != cardPosted {
		outcome = again
	}
	return "", typed, outcome
}

// approvalTyped words an approval prompt for an answer typed as a command, which every chat takes whatever its buttons do.
func approvalTyped(base string, approval Approval) string {
	var ways []string
	for _, choice := range approval.Choices {
		switch choice.Value {
		case approvals.Once:
			ways = append(ways, "/approve to allow it once")
		case approvals.Session:
			ways = append(ways, "/approve session to allow it for this session")
		case approvals.Always:
			ways = append(ways, "/approve always to always allow it")
		case approvals.Deny:
			ways = append(ways, "/deny to refuse it")
		}
	}
	if len(ways) == 0 {
		return ""
	}
	said := base + "\n\nReply with " + strings.Join(ways, ", ")
	if last := strings.LastIndex(said, ", "); len(ways) > 1 && last >= 0 {
		said = said[:last] + ", or " + said[last+2:]
	}
	return said + "."
}

// questionTyped words a question for an answer typed in the chat: its choices as numbered lines and how to pick one.
func questionTyped(base string, shown []string, question Question) string {
	if len(shown) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(base)
	for i, choice := range shown {
		fmt.Fprintf(&b, "\n%d. %s", i+1, choice)
	}
	own := ", or reply with your own answer."
	if question.Closed {
		own = "."
	}
	if question.Multi {
		b.WriteString("\n\nReply with the numbers of your choices, such as 1 3" + own)
	} else {
		b.WriteString("\n\nReply with the number of your choice" + own)
	}
	return b.String()
}

// unasked hands a question the chat could not be shown back to the agent, so the reply goes on without an answer at once.
func (g *Gateway) unasked(ctx context.Context, link *Link, r *route, asking *Questions, refused bool) {
	r.mu.Lock()
	session := r.Session
	r.mu.Unlock()
	agent, ok := g.agent()
	unasker, able := agent.(Unasker)
	if !ok || !able {
		link.Log().Warn().Str("session", session).Msg("A question could not be shown in the chat and waits for its time limit")
		return
	}
	if err := unasker.Unasked(context.WithoutCancel(ctx), session, asking.ID, refused); err != nil {
		link.Log().Warn().Str("session", session).Err(err).Msg("Could not tell the agent that its question was not shown")
		return
	}
	link.Log().Warn().Str("session", session).Bool("refused", refused).Msg("A question could not be shown in the chat, so the agent was told")
}

// explained posts the text the agent wrote beside the question it is about to ask, when the chat does not show interim messages:
// that text is what the person is asked to decide on. It is posted before the question and within explainLimit, after which the
// question follows whatever became of it.
func (g *Gateway) explained(ctx context.Context, f *follow) {
	text := f.unsaid
	f.unsaid = ""
	if strings.TrimSpace(text) == "" || silent(text) {
		return
	}
	link, r := f.link, f.route
	r.mu.Lock()
	session, chat, asked := r.Session, r.Chat, r.Asked
	r.mu.Unlock()
	bounded, cancel := context.WithTimeout(ctx, explainLimit)
	defer cancel()
	text = g.fetched(bounded, link.Config, session, r.voiced(text, true))
	if strings.TrimSpace(text) == "" {
		return
	}
	r.posting.Lock()
	defer r.posting.Unlock()
	if _, _, err := g.posts(bounded, link, chat, terminal.RedactChat(link.Config, text), sending{reply: asked, role: Interim}); err != nil {
		link.Log().Warn().Err(err).Msg("Could not post the text that explains a question before the question")
	}
}
