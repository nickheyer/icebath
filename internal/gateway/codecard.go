package gateway

import (
	"context"
	"errors"

	"github.com/lotekrelay/icebath/v2/internal/browser"
)

// CodeCarder is implemented by connections that can collect a one-time code privately. CodeCard posts a card in the chat with ID chat,
// inside thread when it is set, that only the user with ID author can answer, and passes the code to ask.Submit from the platform's
// private input (a modal, or a reply it deletes at once); the code is never posted, journaled or logged. CodeCard returns once the card
// is shown, and an error means it could not be shown. ctx ends when the request settles (answered, timed out or withdrawn), which is
// when the card is removed or marked finished.
type CodeCarder interface {
	CodeCard(ctx context.Context, chat, thread, author string, ask browser.CodeAsk) error
}

// errNoCard reports that the link's current connection cannot show a code card, so the browser vault asks another way.
var errNoCard = errors.New("This chat app cannot show a private one-time code card right now.")

// Coding hands over the browser's one-time code broker, so each turn on a chat app that shows code cards offers one to the browser vault.
func (g *Gateway) Coding(codes *browser.Codes) {
	g.codes = codes
}

// cardAsker shows the browser vault's one-time code prompt as a chat card only the turn's author can answer.
type cardAsker struct {
	link   *Link
	chat   Chat
	author Person
}

// AskCode posts the card on the link's live connection, so a reconnect during the turn is followed.
func (a cardAsker) AskCode(ctx context.Context, ask browser.CodeAsk) error {
	conn, err := a.link.connection()
	if err != nil {
		return err
	}
	carder, ok := conn.(CodeCarder)
	if !ok {
		return errNoCard
	}
	return carder.CodeCard(ctx, a.chat.ID, a.chat.Thread, a.author.ID, ask)
}

// codeCard is the code card offer a running turn holds.
type codeCard struct {
	asker cardAsker
	// Session the offer is installed for.
	session  string
	withdraw func()
}

// Offers a private one-time code card to the human sender answered by f's active turn.
func (g *Gateway) coded(f *follow) {
	g.uncoded(f)
	if g.codes == nil {
		return
	}
	conn, err := f.link.connection()
	if err != nil {
		return
	}
	if _, ok := conn.(CodeCarder); !ok {
		return
	}
	f.route.mu.Lock()
	// Binds the card only to the sender of the answered message, never to a later writer in the chat.
	session, chat, author, asked := f.route.Session, f.route.Chat, f.route.starter, f.route.Asked
	if author.ID == "" && asked != "" {
		if at := f.route.waiterOf(asked, session); at >= 0 {
			author = f.route.Waiters[at].From
		}
	}
	f.route.mu.Unlock()
	if author.ID == "" || author.Bot || asked == "" || session == "" {
		return
	}
	asker := cardAsker{link: f.link, chat: chat, author: author}
	f.coding = &codeCard{asker: asker, session: session, withdraw: g.codes.Offer(session, asker)}
}

// Updates the active code card offer once a turn or steer resolves the answered sender.
func (g *Gateway) rebindCoded(f *follow) {
	f.route.mu.Lock()
	session, chat, author, asked, nonHuman := f.route.Session, f.route.Chat, f.route.starter, f.route.Asked, f.route.nonHumanTurn
	if author.ID == "" && !nonHuman && asked != "" {
		if at := f.route.waiterOf(asked, session); at >= 0 {
			author = f.route.Waiters[at].From
		}
	}
	f.route.mu.Unlock()
	if nonHuman || author.ID == "" || author.Bot || asked == "" || session == "" {
		g.uncoded(f)
		return
	}
	if f.coding != nil && f.coding.session == session && f.coding.asker.author.ID == author.ID &&
		f.coding.asker.chat.ID == chat.ID && f.coding.asker.chat.Thread == chat.Thread {
		return
	}
	g.coded(f)
}

// recoded moves a running turn's code card offer to the session compression continued it in, keeping the turn's author.
func (g *Gateway) recoded(f *follow) {
	if f.coding == nil {
		return
	}
	f.route.mu.Lock()
	session := f.route.Session
	f.route.mu.Unlock()
	if session == "" || session == f.coding.session {
		return
	}
	f.coding.withdraw()
	f.coding.session, f.coding.withdraw = session, g.codes.Offer(session, f.coding.asker)
}

// uncoded withdraws the turn's code card offer when the turn ends, ending any request still waiting on it and dropping a code
// submitted but not yet entered.
func (g *Gateway) uncoded(f *follow) {
	if f.coding != nil {
		f.coding.withdraw()
		f.coding = nil
	}
}
