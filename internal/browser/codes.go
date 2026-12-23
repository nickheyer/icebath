package browser

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// One-time code timing: how long a request waits for the person to answer, and how long an asker may take to show its prompt before
// the request keeps waiting on the chance that the prompt appeared with a late acknowledgement.
const (
	CodeWait  = 180 * time.Second
	codeShown = 15 * time.Second
)

// ErrNoAsker reports that no private prompt is offered for the session, or that none could be shown. The caller may ask another way.
var ErrNoAsker = errors.New("No private prompt can collect a one-time code for this session.")

// ErrNoCode reports that a prompt was shown but nobody answered it: it timed out, the turn was interrupted, or a chat turn's prompt was
// withdrawn. A code prompt has no decline, so this is never the user refusing.
var ErrNoCode = errors.New("Nobody answered the one-time code prompt.")

// CodeAsk is one request for a one-time code that a site sent the user by text message, email or app.
type CodeAsk struct {
	// ID names the request for clients that deliver the code through Codes.Submit.
	ID string
	// Profile and Session name the agent session whose browser vault call is waiting.
	Profile, Session string
	// Site is the host of the page asking for the code.
	Site string
	// Hint says where the page reports it sent the code, or is empty.
	Hint string
	// Deadline is when the request stops waiting.
	Deadline time.Time
	// Submit hands code to the waiting request and reports false, entering nothing, when the request already ended or code is empty.
	Submit func(code string) bool
}

// CodeAsker puts a one-time code prompt in front of the person behind a session: a chat card only the turn's author can answer, or a
// connected client. AskCode returns once the prompt is shown, and an error means it could not be shown. The code arrives later through
// ask.Submit. ctx ends when the request settles (answered, timed out or withdrawn), which is when the asker removes its prompt.
type CodeAsker interface {
	AskCode(ctx context.Context, ask CodeAsk) error
}

// codeRequest is one pending code, settled once: by a submit, or by the wait ending.
type codeRequest struct {
	ask   CodeAsk
	offer *codeOffer
	// Ends the asker's context once the request settles.
	cancel context.CancelFunc

	mu      sync.Mutex
	done    chan struct{}
	value   string
	settled bool
	// moved is true when the request ended because the connected client showing it withdrew its offer before a code arrived, so the
	// code is asked through the next offer for the session.
	moved bool
}

func (q *codeRequest) submit(code string) bool {
	code = strings.TrimSpace(code)
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.settled || code == "" {
		return false
	}
	q.value, q.settled = code, true
	close(q.done)
	return true
}

// settle ends the request; drop also discards a code submitted but not yet taken.
func (q *codeRequest) settle(drop bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if drop {
		q.value = ""
	}
	if !q.settled {
		q.settled = true
		close(q.done)
	}
}

// move ends the request because the client offer showing it was withdrawn. A code already submitted stays to be taken.
func (q *codeRequest) move() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.settled {
		q.moved, q.settled = true, true
		close(q.done)
	}
}

// handedOn reports whether the request ended by move with no code to take, so it goes to the next offer.
func (q *codeRequest) handedOn() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.moved && q.value == ""
}

// take returns the submitted code and forgets it, or returns empty when none arrived.
func (q *codeRequest) take() string {
	q.mu.Lock()
	defer q.mu.Unlock()
	code := q.value
	q.value = ""
	return code
}

// codeOffer is one asker installed for a session until it is withdrawn.
type codeOffer struct {
	asker CodeAsker
	// Profile the offer is confined to, or empty for an in-process offer bound to its session alone.
	profile string
	// moves is true for an offer a connected client makes: withdrawing it hands a request it was showing on to the next offer for the
	// session. Withdrawing an in-process offer, such as a chat turn's card, ends the request.
	moves bool
	// Guarded by Codes.mu.
	open    bool
	pending map[string]*codeRequest
}

// Codes routes one-time code requests from the browser vault to the private prompts offered for each session. A chat platform offers a
// card for the length of a turn and a client offers itself while its stream is open; the code travels from the prompt straight to the
// waiting vault call and is never sent as a message, stored or logged.
type Codes struct {
	mu      sync.Mutex
	offers  map[string][]*codeOffer
	pending map[string]*codeRequest
}

func newCodes() *Codes {
	return &Codes{offers: map[string][]*codeOffer{}, pending: map[string]*codeRequest{}}
}

// Codes returns the host's one-time code broker.
func (b *Browser) Codes() *Codes { return b.codes }

// Offer installs asker as a one-time code prompt for session until withdraw is called; the newest offer is asked first. withdraw ends
// every request still waiting on this offer and drops any code submitted but not yet taken, so a tool call that outlives the turn can
// neither ask again through it nor receive a late code. Offer is for in-process askers that serve the session they name, such as a
// chat turn's card.
func (c *Codes) Offer(session string, asker CodeAsker) (withdraw func()) {
	return c.offer("", session, asker, false)
}

// OfferIn installs asker as Offer does, confined to profile: a request from a session of another profile never reaches it. A connected
// client offers itself this way, bound to the profile its connection reaches. The client leaving does not end the session's turn, so
// withdraw hands a request still waiting on this offer on to the next offer for the session, keeping a code already submitted.
func (c *Codes) OfferIn(profile, session string, asker CodeAsker) (withdraw func()) {
	return c.offer(profile, session, asker, true)
}

func (c *Codes) offer(profile, session string, asker CodeAsker, moves bool) (withdraw func()) {
	o := &codeOffer{asker: asker, profile: profile, moves: moves, open: true, pending: map[string]*codeRequest{}}
	c.mu.Lock()
	c.offers[session] = append(c.offers[session], o)
	c.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			o.open = false
			left := slices.DeleteFunc(c.offers[session], func(x *codeOffer) bool { return x == o })
			if len(left) == 0 {
				delete(c.offers, session)
			} else {
				c.offers[session] = left
			}
			waiting := make([]*codeRequest, 0, len(o.pending))
			for _, q := range o.pending {
				waiting = append(waiting, q)
			}
			c.mu.Unlock()
			for _, q := range waiting {
				if o.moves {
					q.move()
				} else {
					q.settle(true)
				}
			}
		})
	}
}

// Offered reports whether any prompt is offered for profile's session.
func (c *Codes) Offered(profile, session string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.ContainsFunc(c.offers[session], func(o *codeOffer) bool { return o.reaches(profile) })
}

// reaches reports whether o may be asked for a session of profile.
func (o *codeOffer) reaches(profile string) bool { return o.profile == "" || o.profile == profile }

// Ask requests a one-time code for site from the person behind profile's session and waits up to CodeWait for it, asking the newest
// offer first. An offer that cannot show the prompt, and a connected client that withdraws its offer while showing it, pass the request
// to the next offer for the session, one made meanwhile included, within the same CodeWait. It returns ErrNoAsker when no offered
// prompt could be shown or keep showing, and ErrNoCode when a prompt was shown but no code arrived before the wait, a chat turn's
// withdrawal or the end of ctx. An interrupted turn wins over a code that raced it, so nothing is entered for a stopped turn.
func (c *Codes) Ask(ctx context.Context, profile, session, site, hint string) (string, error) {
	deadline := time.Now().Add(CodeWait)
	tried := map[*codeOffer]bool{}
	for {
		o := c.next(profile, session, tried)
		if o == nil {
			return "", ErrNoAsker
		}
		tried[o] = true
		if len(tried) > 1 && !time.Now().Before(deadline) {
			return "", ErrNoCode
		}
		q, ok := c.open(o, profile, session, site, hint, deadline)
		if !ok {
			continue
		}
		code, shown := c.wait(ctx, q)
		if !shown {
			continue
		}
		if code == "" {
			return "", ErrNoCode
		}
		return code, nil
	}
}

// next returns the newest offer for profile's session that tried does not hold, or nil when every one was tried.
func (c *Codes) next(profile, session string, tried map[*codeOffer]bool) *codeOffer {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, o := range slices.Backward(c.offers[session]) {
		if o.reaches(profile) && !tried[o] {
			return o
		}
	}
	return nil
}

// open registers a request on o that waits until deadline, or reports false when o was withdrawn.
func (c *Codes) open(o *codeOffer, profile, session, site, hint string, deadline time.Time) (*codeRequest, bool) {
	q := &codeRequest{offer: o, done: make(chan struct{})}
	q.ask = CodeAsk{ID: strs.Token(16), Profile: profile, Session: session, Site: site, Hint: hint, Deadline: deadline, Submit: q.submit}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !o.open {
		return nil, false
	}
	o.pending[q.ask.ID] = q
	c.pending[q.ask.ID] = q
	return q, true
}

// wait shows q's prompt and waits for its code. shown is false when the asker could not show the prompt, including an asker whose late
// acknowledgement turns out to be a failure while the request is still waiting, and when the client showing it withdrew its offer before
// a code arrived.
func (c *Codes) wait(ctx context.Context, q *codeRequest) (code string, shown bool) {
	asked, cancel := context.WithCancel(context.WithoutCancel(ctx))
	q.cancel = cancel
	defer c.close(q)
	showing := make(chan error, 1)
	go func() { showing <- q.offer.asker.AskCode(asked, q.ask) }()
	ack := time.NewTimer(codeShown)
	defer ack.Stop()
	select {
	case err := <-showing:
		if err != nil {
			return "", false
		}
		showing = nil
	case <-ack.C:
	case <-q.done:
	case <-ctx.Done():
		return "", true
	}
	deadline := time.NewTimer(time.Until(q.ask.Deadline))
	defer deadline.Stop()
	select {
	case err := <-showing:
		if err != nil {
			return "", false
		}
		select {
		case <-q.done:
		case <-deadline.C:
		case <-ctx.Done():
		}
	case <-q.done:
	case <-deadline.C:
	case <-ctx.Done():
	}
	q.settle(false)
	if ctx.Err() != nil {
		q.take()
		return "", true
	}
	if q.handedOn() {
		return "", false
	}
	return q.take(), true
}

// close settles q, removes its prompt and forgets it.
func (c *Codes) close(q *codeRequest) {
	q.settle(false)
	q.cancel()
	c.mu.Lock()
	delete(c.pending, q.ask.ID)
	delete(q.offer.pending, q.ask.ID)
	c.mu.Unlock()
}

// Submit delivers code for the request id made by a session of profile. It reports false, entering nothing, when no such request is
// waiting for profile, the request already ended, or code is empty.
func (c *Codes) Submit(profile, id, code string) bool {
	c.mu.Lock()
	q := c.pending[id]
	c.mu.Unlock()
	return q != nil && q.ask.Profile == profile && q.submit(code)
}
