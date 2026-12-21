package browser

import (
	"context"
	"errors"
	"testing"
	"time"
)

// shower is a CodeAsker that shows every prompt at once and hands each request to the test.
type shower struct{ asked chan CodeAsk }

func newShower() *shower { return &shower{asked: make(chan CodeAsk, 4)} }

func (s *shower) AskCode(_ context.Context, ask CodeAsk) error {
	s.asked <- ask
	return nil
}

// shownTo waits for the next prompt s shows.
func shownTo(t *testing.T, s *shower, who string) CodeAsk {
	t.Helper()
	select {
	case ask := <-s.asked:
		return ask
	case <-time.After(5 * time.Second):
		t.Fatalf("%s was never shown the code prompt", who)
		return CodeAsk{}
	}
}

// answer is what one Ask returned.
type answer struct {
	code string
	err  error
}

func asking(c *Codes, ctx context.Context) chan answer {
	done := make(chan answer, 1)
	go func() {
		code, err := c.Ask(ctx, "default", "s1", "example.com", "SMS")
		done <- answer{code, err}
	}()
	return done
}

func got(t *testing.T, done chan answer) answer {
	t.Helper()
	select {
	case a := <-done:
		return a
	case <-time.After(5 * time.Second):
		t.Fatal("Ask never returned")
		return answer{}
	}
}

// A connected client that withdraws its offer while it shows a request hands the request to the next client that offers the session,
// which collects the code. The request the first client showed accepts nothing more.
func TestAWithdrawnClientHandsTheRequestOn(t *testing.T) {
	c := newCodes()
	older, newer := newShower(), newShower()
	c.OfferIn("default", "s1", older)
	withdraw := c.OfferIn("default", "s1", newer)
	done := asking(c, t.Context())
	first := shownTo(t, newer, "the newest client")
	withdraw()
	second := shownTo(t, older, "the remaining client")
	if second.ID == first.ID || !second.Deadline.Equal(first.Deadline) {
		t.Fatalf("handed-on request = %+v, want a new request ID with the first request's deadline %v", second, first.Deadline)
	}
	if first.Submit("111111") {
		t.Fatal("the withdrawn client's request took a code")
	}
	if !second.Submit("222222") {
		t.Fatal("the remaining client's request refused the code")
	}
	if a := got(t, done); a.err != nil || a.code != "222222" {
		t.Fatalf("Ask() = (%q, %v), want 222222", a.code, a.err)
	}
}

// A code the person submitted before their client withdrew its offer is still entered.
func TestACodeSubmittedBeforeTheClientLeftIsKept(t *testing.T) {
	c := newCodes()
	client := newShower()
	withdraw := c.OfferIn("default", "s1", client)
	done := asking(c, t.Context())
	shown := shownTo(t, client, "the client")
	if !shown.Submit("333333") {
		t.Fatal("the request refused the code")
	}
	withdraw()
	if a := got(t, done); a.err != nil || a.code != "333333" {
		t.Fatalf("Ask() = (%q, %v), want 333333", a.code, a.err)
	}
}

// When the client showing the request leaves and no other prompt is offered, the caller is told that no private prompt can collect
// the code, so it may ask another way.
func TestTheLastClientLeavingLeavesNoAsker(t *testing.T) {
	c := newCodes()
	client := newShower()
	withdraw := c.OfferIn("default", "s1", client)
	done := asking(c, t.Context())
	shownTo(t, client, "the client")
	withdraw()
	if a := got(t, done); !errors.Is(a.err, ErrNoAsker) {
		t.Fatalf("Ask() = (%q, %v), want ErrNoAsker", a.code, a.err)
	}
}

// A chat turn's card that is withdrawn when the turn ends ends the request, even with a client still offering the session, so a tool
// call that outlives the turn gets no code.
func TestAWithdrawnTurnCardEndsTheRequest(t *testing.T) {
	c := newCodes()
	client, card := newShower(), newShower()
	c.OfferIn("default", "s1", client)
	withdraw := c.Offer("s1", card)
	done := asking(c, t.Context())
	shown := shownTo(t, card, "the turn's card")
	withdraw()
	if shown.Submit("444444") {
		t.Fatal("the withdrawn card's request took a code")
	}
	if a := got(t, done); !errors.Is(a.err, ErrNoCode) || a.code != "" {
		t.Fatalf("Ask() = (%q, %v), want ErrNoCode and no code", a.code, a.err)
	}
	select {
	case ask := <-client.asked:
		t.Fatalf("the client was shown %+v after the turn's card ended the request", ask)
	default:
	}
}
