package icebath

import (
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
)

// The bounds of the pause a follower takes before it opens a stream that broke again, when FollowOptions sets none: the first pause,
// which doubles after every break that brought nothing new, up to the longest.
const (
	// FollowPause is the first pause after a stream broke
	FollowPause = time.Second
	// FollowPauseMost is the longest pause between two opens of a stream
	FollowPauseMost = time.Minute
)

// The wake rule of the default wait: it looks this often whether this computer slept, which it tells by the wall clock running ahead of the
// monotonic clock by more than sleptBy.
const (
	wakeLook = time.Second
	sleptBy  = 2 * time.Second
)

// FinalCodes returns the codes that end a follower for good unless FollowOptions.Final names others: the server has no such stream
// (Unimplemented), what the stream follows is gone (NotFound), and the caller may not follow it (PermissionDenied). Opening the stream
// again would only be refused again.
func FinalCodes() []connect.Code {
	return []connect.Code{connect.CodeUnimplemented, connect.CodeNotFound, connect.CodePermissionDenied}
}

// ErrNoMessage is the break a follower tells when a stream handed over neither a message nor an error, or Course.Open returned neither a
// stream nor an error, which no generated Connect stream does. The follower counts it as a break of code Internal and opens the stream
// again after the pause, so no Course.Take is ever handed a nil message.
var ErrNoMessage = connect.NewError(connect.CodeInternal, "The stream handed over neither a message nor an error.")

// Stream is an open server stream: what a generated Connect client returns for a streaming call, such as the
// pausev1connect.PauseServiceWatchClientStream that PauseServiceClient.Watch returns. Opens adapts such a call for a Course.
type Stream[Resp any] interface {
	// Receive returns the next message, or the error the stream ended with: io.EOF when the server closed it. A nil message with no error
	// breaks the stream with ErrNoMessage
	Receive() (*Resp, error)
	// Close releases the stream, also one that has not ended
	Close() error
}

// Opens adapts the streaming call of a generated Connect client to Course.Open, as in
//
//	Opens[pausev1.GetRequest, pausev1.GetResponse](pausev1connect.NewPauseServiceClient(c.Conn()).Watch)
func Opens[Req, Resp any, S Stream[Resp]](open func(context.Context, *Req) (S, error)) func(context.Context, *Req) (Stream[Resp], error) {
	return func(ctx context.Context, req *Req) (Stream[Resp], error) {
		stream, err := open(ctx, req)
		if err != nil {
			return nil, err
		}
		return stream, nil
	}
}

// Opening says why a follower opens its stream, so Course.Request returns the request that fits.
type Opening int

const (
	// OpeningFirst is the first open of the stream
	OpeningFirst Opening = iota
	// OpeningAgain is an open on the same server after the stream broke: a stream that resumes from a cursor resumes from the last one it
	// took
	OpeningAgain
	// OpeningMoved is an open on the server a client made with Connect moved to, or an open after the window the follower follows switched
	// profile (Course.Again). No cursor of the stream before holds for the new one, so a stream that resumes from a cursor starts over, as
	// on its first open
	OpeningMoved
)

// After is what a follower does once a stream ended without an error that ends the follower (Course.Ended).
type After int

const (
	// AfterPause opens the stream again after the follower's pause
	AfterPause After = iota
	// AfterNow opens the stream again at once, as for a stream the server ended so that the client opens it again. A stream that ended
	// before its first message opens again after the pause all the same, so a stream refused at every open never spins
	AfterNow
	// AfterDone ends the follower with no error: what it followed is complete, such as a job that finished
	AfterDone
)

// Course is how a follower keeps one server stream: how the stream opens, the request it opens with each time, what the follower does
// with each message, and what it does once the stream ended. Its functions run on the follower's goroutine, one at a time and in order.
type Course[Req, Resp any] struct {
	// Open opens the stream with a request, such as Opens(...) of a generated client's streaming call
	Open func(ctx context.Context, req *Req) (Stream[Resp], error)
	// Request returns the request the stream opens with: the first request, or the one that resumes from where the last stream stopped.
	// Nil opens nothing and ends the follower with the error the last stream ended with, for a stream that must not open again for that
	// opening, such as a run that must never start again on another server
	Request func(opening Opening) *Req
	// Take takes one message and reports whether it was new. It drops a message it already took, as a stream opened again sends one
	// first: the last answer of a stream that sends its whole answer, or the events a cursor stream resends. A new message restarts the
	// pause from its first bound
	Take func(msg *Resp) bool
	// Ended is asked once a stream ended or broke without an error that ends the follower, with the error it ended with: nil for a
	// stream the server closed. Nil opens the stream again after the pause
	Ended func(err error) After
	// Again returns what is closed when the stream must open again at once and from the start, asked before each open: the follower then
	// ends the stream it holds, or the pause it waits, and opens the stream with OpeningMoved, as it does after a move. A client's own
	// followers of the window's profile reopen this way when the window switches profile (Client.Use). Nil reopens only after a move
	Again func() <-chan struct{}
}

// FollowKind says what a FollowEvent reports.
type FollowKind string

const (
	// FollowOpened says the first stream delivered its first message
	FollowOpened FollowKind = "opened"
	// FollowBroke says the stream broke: Err says why, and Pause how long the follower waits before it opens the stream again
	FollowBroke FollowKind = "broke"
	// FollowResumed says the stream opened again after it broke or moved, and delivered its first message. What the program missed in
	// between reaches it through the follower's messages from then on
	FollowResumed FollowKind = "resumed"
	// FollowMoved says the client moved to another server (ErrMoved), or the window the follower follows switched profile, and the
	// follower opens the stream there at once and from the start
	FollowMoved FollowKind = "moved"
	// FollowEnded is the last event: the follower stopped for good, and Err says why, nil for a follow that completed
	FollowEnded FollowKind = "ended"
)

// FollowEvent is what happens to a followed stream. A follower tells every break, move and resume, and its end.
type FollowEvent struct {
	// Kind says what happened
	Kind FollowKind
	// Err is why the stream broke, on FollowBroke, and why the follower ended, on FollowEnded
	Err error
	// Pause is how long the follower waits before it opens the stream again, on FollowBroke, zero when it opens it at once
	Pause time.Duration
	// Breaks counts the breaks in a row since the stream last delivered a message, on FollowBroke and FollowResumed
	Breaks int
}

// FollowOptions say how a follower waits after a break, which codes end it, and how it tells the program what happens.
type FollowOptions struct {
	// Pause is the first pause after a stream broke, which doubles after every break that brought nothing new. Zero takes FollowPause
	Pause time.Duration
	// PauseMost bounds the pause. Zero takes FollowPauseMost
	PauseMost time.Duration
	// Final lists the codes that end the follower for good. Nil takes FinalCodes, with the codes the follower's own protocol adds
	Final []connect.Code
	// Jitter returns the pause the follower takes for a pause, so many clients of a server that came back do not all open their streams
	// at the same moment. Nil takes a pause between half the pause and all of it, at random
	Jitter func(pause time.Duration) time.Duration
	// Wait waits for a pause, or until ctx ends, and reports whether this computer woke from sleep meanwhile, which starts the pause over
	// from its first bound. Nil waits on a timer and looks every second whether the wall clock jumped past the time that ran
	Wait func(ctx context.Context, pause time.Duration) (woke bool)
	// Events receives what happens to the stream, in order, on the follower's goroutine. It must return quickly and must not wait for the
	// follower to end, which happens only after it returned from FollowEnded
	Events func(FollowEvent)
	// switched returns what is closed when the window a client's own follower follows switches profile, nil for a follower of a named
	// profile: it stands for Course.Again where the course sets none
	switched func() <-chan struct{}
}

// Follower is a stream a program follows across every break: it opens the stream, hands each message to its course, and when the stream
// breaks it waits, opens it again from where it stopped, and tells the program. It ends when its context ends, when the client closes,
// when the stream ends with a final code, or when its course says the follow is complete.
type Follower struct {
	done   chan struct{}
	stop   context.CancelFunc
	mu     sync.Mutex
	err    error
	ending bool
}

// Done is closed once the follower ended and its goroutine is gone.
func (f *Follower) Done() <-chan struct{} {
	return f.done
}

// Err returns why the follower ended once Done is closed: nil for a follow that completed, the cause of its context, ErrClosed for a
// client that closed, the stream's error with a final code, or the error the last stream ended with when its course opens it no more. It
// returns nil while the follower runs.
func (f *Follower) Err() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}

// Wait waits until the follower ended and returns Err.
func (f *Follower) Wait() error {
	<-f.done
	return f.Err()
}

// Stop ends the follower and waits until it is gone. Err then returns context.Canceled.
func (f *Follower) Stop() {
	f.stop()
	<-f.done
}

// end records why the follower ended, once.
func (f *Follower) end(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.ending {
		f.ending, f.err = true, err
	}
}

// Follow follows a server stream on its own goroutine until ctx ends, and returns at once. It opens the stream with the course's first
// request and hands every message to Take. When the stream breaks it tells FollowBroke, waits the pause, and opens it again with the
// request that resumes; when the client moved to another server (ErrMoved) it tells FollowMoved and opens it there at once, starting
// over. It ends for good when ctx ends, when the client closed (ErrClosed), when the stream ends with a final code (FollowOptions.Final)
// and when Course.Ended says the follow is complete, and tells FollowEnded last.
func Follow[Req, Resp any](ctx context.Context, course Course[Req, Resp], opts FollowOptions) *Follower {
	life, stop := context.WithCancel(ctx)
	f := &Follower{done: make(chan struct{}), stop: stop}
	go func() {
		defer close(f.done)
		defer stop()
		err := following(life, course, opts)
		f.end(err)
		if opts.Events != nil {
			opts.Events(FollowEvent{Kind: FollowEnded, Err: err})
		}
	}()
	return f
}

// following runs the follow of course until it ends, and returns why.
func following[Req, Resp any](ctx context.Context, course Course[Req, Resp], opts FollowOptions) error {
	first, most := opts.Pause, opts.PauseMost
	if first <= 0 {
		first = FollowPause
	}
	if most <= 0 {
		most = FollowPauseMost
	}
	most = max(most, first)
	final := opts.Final
	if final == nil {
		final = FinalCodes()
	}
	tell := func(event FollowEvent) {
		if opts.Events != nil {
			opts.Events(event)
		}
	}
	again := course.Again
	if again == nil {
		again = opts.switched
	}
	// signal returns what is closed when the stream must open again from the start, nil when nothing asks for that.
	signal := func() <-chan struct{} {
		if again == nil {
			return nil
		}
		return again()
	}
	pause, opening, breaks, heard := first, OpeningFirst, 0, false
	var last error
	for {
		// The signal is taken before the request, so a switch made while the stream opens still opens it again.
		switched := signal()
		req := course.Request(opening)
		if req == nil {
			return last
		}
		opened := time.Now()
		got, fresh, err := streamed(ctx, course, req, switched, func() {
			if heard {
				tell(FollowEvent{Kind: FollowResumed, Breaks: breaks})
			} else {
				heard = true
				tell(FollowEvent{Kind: FollowOpened})
			}
			breaks = 0
		})
		last = err
		switch {
		case ctx.Err() != nil:
			return context.Cause(ctx)
		case errors.Is(err, ErrClosed):
			return ErrClosed
		case signaled(switched), errors.Is(err, ErrMoved):
			// The client reaches another server now, or the window works in another profile, where the stream opens at once and starts
			// over.
			pause, opening = first, OpeningMoved
			tell(FollowEvent{Kind: FollowMoved, Err: err})
			continue
		case err != nil && slices.Contains(final, connect.CodeOf(err)):
			return err
		}
		after := AfterPause
		if course.Ended != nil {
			after = course.Ended(err)
		}
		breaks++
		switch {
		case after == AfterDone:
			return nil
		case after == AfterNow && got:
			// A stream that ended before its first message opens again after the pause, so a stream refused at every open never spins.
			opening = OpeningAgain
			tell(FollowEvent{Kind: FollowBroke, Err: err, Breaks: breaks})
			continue
		}
		if fresh || time.Since(opened) > pause {
			// A stream that brought something new, or that stood longer than the pause, broke on its own, so the pause starts over.
			pause = first
		}
		wait := pause
		if opts.Jitter != nil {
			wait = opts.Jitter(pause)
		} else {
			wait = jittered(pause)
		}
		tell(FollowEvent{Kind: FollowBroke, Err: err, Pause: wait, Breaks: breaks})
		waited := pauseAwake
		if opts.Wait != nil {
			waited = opts.Wait
		}
		switching := signal()
		waiting, cancel := context.WithCancel(ctx)
		unwatch := cancelWhen(switching, cancel)
		woke := waited(waiting, wait)
		unwatch()
		cancel()
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if signaled(switching) {
			// The window switched profile while the follower waited, so the stream opens at once in the new one.
			pause, opening = first, OpeningMoved
			tell(FollowEvent{Kind: FollowMoved})
			continue
		}
		if woke {
			pause = first
		} else {
			pause = min(2*pause, most)
		}
		opening = OpeningAgain
	}
}

// streamed opens one stream of course with req and takes its messages until it ends, or until switched is closed. It reports whether a
// message arrived, whether one was new, and the error the stream ended with, nil for a stream the server closed. arrived runs once, when
// the first message of the stream arrives, before Take sees it.
func streamed[Req, Resp any](ctx context.Context, course Course[Req, Resp], req *Req, switched <-chan struct{},
	arrived func()) (got, fresh bool, err error) {
	opened, cancel := context.WithCancel(ctx)
	defer cancel()
	defer cancelWhen(switched, cancel)()
	stream, err := course.Open(opened, req)
	switch {
	case err != nil:
		return false, false, err
	case stream == nil:
		return false, false, ErrNoMessage
	}
	defer stream.Close()
	for {
		msg, failed := stream.Receive()
		switch {
		case errors.Is(failed, io.EOF):
			return got, fresh, nil
		case failed != nil:
			return got, fresh, failed
		case msg == nil:
			// A stream that breaks its contract ends here, before any course sees a nil message.
			return got, fresh, ErrNoMessage
		}
		if !got {
			got = true
			arrived()
		}
		if course.Take(msg) {
			fresh = true
		}
	}
}

// cancelWhen calls cancel once signal is closed, and returns what stops watching signal. A nil signal is never closed.
func cancelWhen(signal <-chan struct{}, cancel context.CancelFunc) (stop func()) {
	if signal == nil {
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-signal:
			cancel()
		case <-done:
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(done) }) }
}

// signaled reports whether signal is closed. A nil signal is never closed.
func signaled(signal <-chan struct{}) bool {
	select {
	case <-signal:
		return true
	default:
		return false
	}
}

// jittered returns a pause between half of pause and all of it, at random.
func jittered(pause time.Duration) time.Duration {
	half := pause / 2
	if half <= 0 {
		return pause
	}
	return pause - half + rand.N(half+1)
}

// pauseAwake waits for pause, or until ctx ends, and reports whether this computer woke from sleep meanwhile: the timer counts the time
// the computer ran, so a computer that slept would wait the rest of the pause after it woke, while the wall clock already shows the pause
// as gone. It looks every wakeLook.
func pauseAwake(ctx context.Context, pause time.Duration) bool {
	began := time.Now()
	wall := began.Round(0)
	timer := time.NewTimer(pause)
	defer timer.Stop()
	look := time.NewTicker(wakeLook)
	defer look.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			return false
		case <-look.C:
			if time.Now().Round(0).Sub(wall)-time.Since(began) > sleptBy {
				return true
			}
		}
	}
}

// tracking returns opts for a follower the client runs for profile: a follower of the window's profile, which profile leaves empty, opens
// its stream again at once and from the start when the window switches profile, since the server reads the window's profile as the
// stream opens.
func (c *Client) tracking(profile string, opts FollowOptions) FollowOptions {
	opts.switched = c.switchedWith(profile)
	return opts
}

// orNew returns req, or an empty request when the program gave none.
func orNew[Req any](req *Req) *Req {
	if req == nil {
		return new(Req)
	}
	return req
}

// finals returns the codes that end a follower with opts: the codes opts names, or FinalCodes with the codes the stream's own protocol
// adds.
func finals(opts FollowOptions, added ...connect.Code) FollowOptions {
	if opts.Final == nil {
		opts.Final = append(FinalCodes(), added...)
	}
	return opts
}

// Answers is a follower of a stream that sends its whole answer when it opens and again each time the answer differs from the one before.
// It hands the program every answer that differs from the last one it handed over, and keeps that last one. A stream opened again after
// a break, a move or a switch of the window's profile sends its answer again first, which reaches the program only when it differs.
type Answers[T any] struct {
	*Follower
	mu   sync.Mutex
	last *T
}

// Last returns the last answer handed to the program, nil before the first one arrived. It may be called from any goroutine, the
// program's callback included.
func (a *Answers[T]) Last() *T {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.last
}

// answerCourse is what a stream of whole answers needs beyond the rule every such stream follows.
type answerCourse[T any] struct {
	// same reports whether msg repeats last, the answer the program already holds. Nil compares the two with proto.Equal
	same func(last, msg *T) bool
	// ended says what the follower does once a stream ended with err, given the last answer handed over, never nil: before the first
	// answer the stream opens again after the pause without asking. Nil opens it again after the pause
	ended func(last *T, err error) After
}

// wholeAnswers follows the stream open opens with req: it hands each, which may be nil, every answer that differs from the last one
// handed over, and keeps that one.
func wholeAnswers[Req, Resp any](ctx context.Context, open func(context.Context, *Req) (Stream[Resp], error), req *Req, each func(*Resp),
	how answerCourse[Resp], opts FollowOptions) *Answers[Resp] {
	a := &Answers[Resp]{}
	same := how.same
	if same == nil {
		same = func(last, msg *Resp) bool { return proto.Equal(any(last).(proto.Message), any(msg).(proto.Message)) }
	}
	course := Course[Req, Resp]{
		Open:    open,
		Request: func(Opening) *Req { return req },
		Take: func(msg *Resp) bool {
			a.mu.Lock()
			if a.last != nil && same(a.last, msg) {
				a.mu.Unlock()
				return false
			}
			a.last = msg
			a.mu.Unlock()
			if each != nil {
				each(msg)
			}
			return true
		},
	}
	if how.ended != nil {
		course.Ended = func(err error) After {
			last := a.Last()
			if last == nil {
				return AfterPause
			}
			return how.ended(last, err)
		}
	}
	a.Follower = Follow(ctx, course, opts)
	return a
}

// latest follows a stream that sends its whole answer at once and again whenever it differs from the one before, and hands each a new
// answer once: an answer equal to the last one handed over, which a stream opened again sends first, is dropped.
func latest[Req, Resp any](ctx context.Context, open func(context.Context, *Req) (Stream[Resp], error), req *Req, each func(*Resp),
	opts FollowOptions) *Follower {
	return wholeAnswers(ctx, open, req, each, answerCourse[Resp]{}, opts).Follower
}

// signals follows a stream of change signals whose every stream opens with a message that marks it open, which tells a client to fetch
// what it lists again: hands each every message, so after a break the program fetches what changed while the stream was down.
func signals[Req, Resp any](ctx context.Context, open func(context.Context, *Req) (Stream[Resp], error), req *Req, each func(*Resp),
	opts FollowOptions) *Follower {
	return Follow(ctx, Course[Req, Resp]{
		Open:    open,
		Request: func(Opening) *Req { return req },
		Take: func(msg *Resp) bool {
			each(msg)
			return true
		},
	}, opts)
}
