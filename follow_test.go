package icebath

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/client"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	pausev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/pause/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/pause/v1/pausev1connect"
	profilev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
)

// dropping is a transport over a connection whose open streams a test ends at once, as a network that drops them does. Unary calls pass
// untouched.
type dropping struct {
	inner *connect.Client
	mu    sync.Mutex
	// life ends the streams open now, and drop ends it
	life context.Context
	drop context.CancelFunc
	// opens counts the streams opened so far
	opens int
}

// newDropping returns a dropping transport over inner.
func newDropping(inner *connect.Client) *dropping {
	d := &dropping{inner: inner}
	d.life, d.drop = context.WithCancel(context.Background())
	return d
}

// NewClientStream opens a stream on the inner connection that the next cut ends.
func (d *dropping) NewClientStream(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
	if spec.StreamType == connect.StreamTypeUnary {
		return d.inner.CallClientStream(ctx, spec)
	}
	d.mu.Lock()
	life := d.life
	d.opens++
	d.mu.Unlock()
	streaming, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(life, cancel)
	inner, err := d.inner.CallClientStream(streaming, spec)
	if err != nil {
		stop()
		cancel()
		return nil, err
	}
	return &droppable{ClientStream: inner, release: func() {
		stop()
		cancel()
	}}, nil
}

// cut ends every stream open now. The streams opened later stand until the next cut.
func (d *dropping) cut() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.drop()
	d.life, d.drop = context.WithCancel(context.Background())
}

// opened returns how many streams were opened so far.
func (d *dropping) opened() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.opens
}

// droppable is a stream a dropping transport opened, which releases what ends it once it closes.
type droppable struct {
	connect.ClientStream
	release func()
	once    sync.Once
}

func (s *droppable) Close() error {
	err := s.ClientStream.Close()
	s.once.Do(s.release)
	return err
}

// droppingClient returns a client of srv made with opts whose streams the test ends with the transport's cut, as a network that drops
// them does, and closes the client when the test ends.
func droppingClient(t *testing.T, srv *Server, opts ClientOptions) (*Client, *dropping) {
	t.Helper()
	c := newClient(opts, srv.Dir())
	d := newDropping(client.InProcess(srv.e.Services, c.id))
	on := newTarget(inProcess, connect.NewClient(d), nil)
	on.embedded = srv.e
	if err := c.enter(timed(t), on, Reach{Profile: c.id.Profile()}, "This client reaches the icebath server inside this test through a "+
		"connection the test drops.", true); err != nil {
		c.Close()
		t.Fatalf("a client on a connection the test drops could not say hello: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	return c, d
}

// moveOn moves c to a new connection to srv the way a client made with Connect moves to another server: the streams open on the
// connection it leaves end with ErrMoved, and the next ones open on the new connection.
func moveOn(t *testing.T, c *Client, srv *Server) {
	t.Helper()
	on := newTarget(inProcess, client.InProcess(srv.e.Services, c.id), nil)
	on.embedded = srv.e
	if err := c.enter(timed(t), on, c.Reach(), "This client moved to a new connection to the icebath server inside this test.",
		false); err != nil {
		t.Fatalf("the move to a new connection failed: %v", err)
	}
}

// followed keeps what a follower tells a test, for the test to await.
type followed struct {
	mu     sync.Mutex
	events []FollowEvent
	// wake is closed and replaced at every event
	wake chan struct{}
}

func newFollowed() *followed {
	return &followed{wake: make(chan struct{})}
}

// hear keeps event and wakes whoever awaits one.
func (f *followed) hear(event FollowEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, event)
	close(f.wake)
	f.wake = make(chan struct{})
}

// await returns the nth event of kind, and fails the test when it does not come within the test's bound, or at once when the follower
// told its end without it, since FollowEnded is the last event a follower tells.
func (f *followed) await(t *testing.T, kind FollowKind, n int) FollowEvent {
	t.Helper()
	bounded := timed(t)
	for {
		f.mu.Lock()
		seen, ended := 0, false
		var why error
		for _, event := range f.events {
			if event.Kind == kind {
				if seen++; seen == n {
					f.mu.Unlock()
					return event
				}
			}
			if event.Kind == FollowEnded {
				ended, why = true, event.Err
			}
		}
		wake := f.wake
		f.mu.Unlock()
		if ended {
			t.Fatalf("the follower ended with %v before it told %s %d times: it told %v", why, kind, n, f.kinds())
		}
		select {
		case <-wake:
		case <-bounded.Done():
			t.Fatalf("the follower never told %s %d times: it told %v", kind, n, f.kinds())
		}
	}
}

// count returns how many events of kind the follower told.
func (f *followed) count(kind FollowKind) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, event := range f.events {
		if event.Kind == kind {
			n++
		}
	}
	return n
}

// kinds returns the kinds of every event told so far, in order.
func (f *followed) kinds() []FollowKind {
	f.mu.Lock()
	defer f.mu.Unlock()
	var kinds []FollowKind
	for _, event := range f.events {
		kinds = append(kinds, event.Kind)
	}
	return kinds
}

// promptly returns options that open a stream again at once after a break, with no real wait, and tell f what happens.
func promptly(f *followed) FollowOptions {
	return FollowOptions{Jitter: func(pause time.Duration) time.Duration { return pause },
		Wait: func(context.Context, time.Duration) bool { return false }, Events: f.hear}
}

// inbox keeps what a follower hands a test, in order, for the test to await.
type inbox[T any] struct {
	mu    sync.Mutex
	items []T
	// from is where the next await starts looking
	from int
	wake chan struct{}
	// feeder is the follower that hands the items over, nil when the test named none
	feeder *Follower
}

func newInbox[T any]() *inbox[T] {
	return &inbox[T]{wake: make(chan struct{})}
}

// put keeps item and wakes whoever awaits one.
func (b *inbox[T]) put(item T) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.items = append(b.items, item)
	close(b.wake)
	b.wake = make(chan struct{})
}

// fedBy names f as the follower that hands the inbox its items, so an await fails at once, with the error f ended with, once f ended
// without the item it waits for.
func (b *inbox[T]) fedBy(f *Follower) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.feeder = f
}

// await returns the first item after the one the last await returned that match accepts, and fails the test, saying what it waited for,
// when none comes within the test's bound, or when the follower that feeds the inbox ended without it.
func (b *inbox[T]) await(t *testing.T, what string, match func(T) bool) T {
	t.Helper()
	bounded := timed(t)
	for over := false; ; {
		b.mu.Lock()
		for i := b.from; i < len(b.items); i++ {
			if match(b.items[i]) {
				b.from = i + 1
				item := b.items[i]
				b.mu.Unlock()
				return item
			}
		}
		wake, feeder := b.wake, b.feeder
		b.mu.Unlock()
		if over {
			t.Fatalf("the follower ended with %v and never handed over %s", feeder.Err(), what)
		}
		var ended <-chan struct{}
		if feeder != nil {
			ended = feeder.Done()
		}
		select {
		case <-wake:
		case <-ended:
			// The follower hands its items over before it ends, so one more look settles it.
			over = true
		case <-bounded.Done():
			t.Fatalf("the follower never handed over %s", what)
		}
	}
}

// all returns every item kept so far.
func (b *inbox[T]) all() []T {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.items)
}

// mark is a message of a scripted stream, numbered in the order the stream's source made it.
type mark struct {
	seq int
}

// since is the request of a scripted stream: the number of the last mark the client took.
type since struct {
	after int
}

// scripted is a stream that sends its marks, then ends with end (io.EOF, the server closing it, when end is nil), waits until its
// context ends when hang is set, or hands over neither a message nor an error when empty is set, as a broken Stream would.
type scripted struct {
	ctx    context.Context
	marks  []int
	end    error
	hang   bool
	empty  bool
	closed chan struct{}
	once   sync.Once
}

func (s *scripted) Receive() (*mark, error) {
	switch {
	case len(s.marks) > 0:
		next := &mark{seq: s.marks[0]}
		s.marks = s.marks[1:]
		return next, nil
	case s.hang:
		<-s.ctx.Done()
		return nil, connect.NewError(connect.CodeCanceled, s.ctx.Err().Error())
	case s.empty:
		return nil, nil
	case s.end == nil:
		return nil, io.EOF
	}
	return nil, s.end
}

func (s *scripted) Close() error {
	s.once.Do(func() { close(s.closed) })
	return nil
}

// turn is one stream a script opens: the marks it sends and how it ends (scripted), or no stream and no error when none is set.
type turn struct {
	marks []int
	end   error
	hang  bool
	empty bool
	none  bool
}

// script opens its turns in order, the last one for every later open, and keeps the requests and contexts it was opened with.
type script struct {
	mu       sync.Mutex
	turns    []turn
	requests []int
	streams  []*scripted
	contexts []context.Context
}

func (s *script) open(ctx context.Context, req *since) (Stream[mark], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	at := min(len(s.requests), len(s.turns)-1)
	s.requests = append(s.requests, req.after)
	s.contexts = append(s.contexts, ctx)
	played := s.turns[at]
	if played.none {
		return nil, nil
	}
	stream := &scripted{ctx: ctx, marks: slices.Clone(played.marks), end: played.end, hang: played.hang, empty: played.empty,
		closed: make(chan struct{})}
	s.streams = append(s.streams, stream)
	return stream, nil
}

// asked returns the requests the script was opened with, in order.
func (s *script) asked() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// cursored returns the course of a stream that resumes from the last mark taken, handing the new marks to took.
func cursored(s *script, took *[]int) Course[since, mark] {
	last := 0
	return Course[since, mark]{
		Open: s.open,
		Request: func(opening Opening) *since {
			if opening == OpeningMoved {
				last = 0
			}
			return &since{after: last}
		},
		Take: func(m *mark) bool {
			if m.seq <= last {
				return false
			}
			last = m.seq
			*took = append(*took, m.seq)
			return true
		},
	}
}

// broken is the error of a stream that broke.
var broken = connect.NewError(connect.CodeUnavailable, "The stream broke.")

// TestAFollowerResumesWhereTheStreamBroke verifies that a stream that broke opens again from the last mark taken, that the marks a resumed
// stream sends again are dropped, that every break and resume is told, and that a final code ends the follower with that error.
func TestAFollowerResumesWhereTheStreamBroke(t *testing.T) {
	s := &script{turns: []turn{
		{marks: []int{1, 2, 3}, end: broken},
		{marks: []int{3, 4, 5}, end: broken},
		{marks: []int{5, 6}, end: connect.NewError(connect.CodeNotFound, "What the stream follows is gone.")},
	}}
	var took []int
	told := newFollowed()
	f := Follow(t.Context(), cursored(s, &took), promptly(told))
	err := f.Wait()
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("the follower ended with %v, want the NotFound that ended its last stream", err)
	}
	if !slices.Equal(took, []int{1, 2, 3, 4, 5, 6}) {
		t.Errorf("the follower took %v, want every mark once in order", took)
	}
	if asked := s.asked(); !slices.Equal(asked, []int{0, 3, 5}) {
		t.Errorf("the stream opened with %v, want the first request and then the last mark taken", asked)
	}
	want := []FollowKind{FollowOpened, FollowBroke, FollowResumed, FollowBroke, FollowResumed, FollowEnded}
	if kinds := told.kinds(); !slices.Equal(kinds, want) {
		t.Errorf("the follower told %v, want %v", kinds, want)
	}
	for _, stream := range s.streams {
		select {
		case <-stream.closed:
		default:
			t.Error("a stream the follower left was never closed")
		}
	}
}

// TestEveryFinalCodeEndsAFollower verifies that each default final code ends a follower at its first break, that a code the options
// name ends it in their place, and that a stream refused at every open with a code that is not final is opened again.
func TestEveryFinalCodeEndsAFollower(t *testing.T) {
	for _, code := range FinalCodes() {
		s := &script{turns: []turn{{marks: []int{1}, end: connect.NewError(code, "Refused.")}}}
		var took []int
		if err := Follow(t.Context(), cursored(s, &took), promptly(newFollowed())).Wait(); connect.CodeOf(err) != code ||
			len(s.asked()) != 1 {
			t.Errorf("a stream that ends with %s ended the follower with %v after %d opens, want %s after one", code, err, len(s.asked()), code)
		}
	}
	s := &script{turns: []turn{
		{end: connect.NewError(connect.CodeInvalidArgument, "The cursor does not fit.")},
		{end: connect.NewError(connect.CodeInvalidArgument, "The cursor does not fit.")},
		{end: connect.NewError(connect.CodeDataLoss, "The log is gone.")},
	}}
	opts := promptly(newFollowed())
	opts.Final = []connect.Code{connect.CodeDataLoss}
	var took []int
	if err := Follow(t.Context(), cursored(s, &took), opts).Wait(); connect.CodeOf(err) != connect.CodeDataLoss || len(s.asked()) != 3 {
		t.Errorf("with DataLoss final the follower ended with %v after %d opens, want DataLoss after 3", err, len(s.asked()))
	}
}

// TestThePauseGrowsAndStartsOver verifies that the pause doubles after every break that brought nothing new up to its bound, starts over
// once a stream brought something new, and starts over after the computer woke from sleep, with every wait going through the option.
func TestThePauseGrowsAndStartsOver(t *testing.T) {
	const first = time.Hour
	s := &script{turns: []turn{
		{end: broken}, {end: broken}, {end: broken}, {end: broken}, {end: broken},
		{marks: []int{1}, end: broken},
		{end: broken},
		{end: broken},
		{end: broken},
		{end: connect.NewError(connect.CodeUnimplemented, "No such stream.")},
	}}
	var waits []time.Duration
	opens := 0
	told := newFollowed()
	opts := FollowOptions{Pause: first, PauseMost: 8 * first, Jitter: func(pause time.Duration) time.Duration { return pause },
		Wait: func(_ context.Context, pause time.Duration) bool {
			waits = append(waits, pause)
			opens++
			// The computer sleeps through the wait before the ninth open.
			return opens == 8
		}, Events: told.hear}
	var took []int
	Follow(t.Context(), cursored(s, &took), opts).Wait()
	want := []time.Duration{first, 2 * first, 4 * first, 8 * first, 8 * first, first, 2 * first, 4 * first, first}
	if !slices.Equal(waits, want) {
		t.Errorf("the follower waited %v, want %v", waits, want)
	}
	if broke := told.await(t, FollowBroke, 5); broke.Breaks != 5 || broke.Pause != 8*first || !errors.Is(broke.Err, broken) {
		t.Errorf("the fifth break was told as %+v, want five breaks in a row, the longest pause and the error", broke)
	}
	for range 200 {
		if pause := jittered(first); pause < first/2 || pause > first {
			t.Fatalf("the default jitter took %s of a pause of %s, want between half and all of it", pause, first)
		}
	}
}

// TestAStreamTheCourseEndsOpensAgainOrCompletes verifies Course.Ended: a stream the server ended so the client opens it again opens again
// at once, unless it ended before its first message, and a follow the course calls complete ends with no error.
func TestAStreamTheCourseEndsOpensAgainOrCompletes(t *testing.T) {
	aborted := connect.NewError(connect.CodeAborted, "The server released it.")
	s := &script{turns: []turn{{marks: []int{1}, end: aborted}, {end: aborted}, {marks: []int{2}}}}
	var took []int
	course := cursored(s, &took)
	course.Ended = func(err error) After {
		switch {
		case err == nil:
			return AfterDone
		case connect.CodeOf(err) == connect.CodeAborted:
			return AfterNow
		}
		return AfterPause
	}
	var waits []time.Duration
	opts := FollowOptions{Jitter: func(pause time.Duration) time.Duration { return pause },
		Wait: func(_ context.Context, pause time.Duration) bool {
			waits = append(waits, pause)
			return false
		}}
	if err := Follow(t.Context(), course, opts).Wait(); err != nil || !slices.Equal(took, []int{1, 2}) {
		t.Errorf("the follow ended with %v after taking %v, want nil after 1 and 2", err, took)
	}
	if !slices.Equal(waits, []time.Duration{FollowPause}) {
		t.Errorf("the follower waited %v, want one pause, after the stream that was refused before its first message", waits)
	}
}

// TestEndingTheContextEndsTheFollower verifies that a follower whose context ends while a stream is open closes the stream, ends the
// stream's context, tells its end and is gone, and that Stop does the same.
func TestEndingTheContextEndsTheFollower(t *testing.T) {
	s := &script{turns: []turn{{marks: []int{1}, hang: true}}}
	var took []int
	told := newFollowed()
	ctx, cancel := context.WithCancel(t.Context())
	f := Follow(ctx, cursored(s, &took), promptly(told))
	told.await(t, FollowOpened, 1)
	cancel()
	if err := f.Wait(); !errors.Is(err, context.Canceled) {
		t.Errorf("the follower ended with %v, want the end of its context", err)
	}
	if ended := told.await(t, FollowEnded, 1); !errors.Is(ended.Err, context.Canceled) {
		t.Errorf("the follower told its end with %v, want the end of its context", ended.Err)
	}
	select {
	case <-s.streams[0].closed:
	default:
		t.Error("the open stream was never closed")
	}
	if s.contexts[0].Err() == nil {
		t.Error("the open stream's context still runs after the follower ended")
	}
	stopped := &script{turns: []turn{{hang: true}}}
	g := Follow(t.Context(), cursored(stopped, &took), promptly(newFollowed()))
	g.Stop()
	select {
	case <-g.Done():
	default:
		t.Error("Stop returned before the follower was gone")
	}
	if !errors.Is(g.Err(), context.Canceled) {
		t.Errorf("a stopped follower ended with %v, want context.Canceled", g.Err())
	}
}

// TestEveryFollowerOnOneServer runs every test of the followers that needs a real embedded server on one server with the mock model
// provider, a subtest each, so the suite starts a single server for all of them. Each subtest bounds its own steps (timed), stops what
// it follows before it ends, and leaves the server as it found it or changes only what no later subtest reads. The subtests that stop
// the server's work, the pause stream and the emergency stop, go last. The exchange that counts in the background is added to the mock
// provider's script before the journey starts and taken away after it stopped, so no request reads the script while it changes.
func TestEveryFollowerOnOneServer(t *testing.T) {
	talked := talk
	talk = append(slices.Clip(talk), exchange{say: sayCount, reply: "I will count in the background.", command: countCommand,
		after: "The count runs in the background."})
	// Registered before the journey, so it runs after the server and the mock provider stopped.
	t.Cleanup(func() { talk = talked })
	j := begin(t, ClientOptions{})
	for _, check := range []struct {
		name  string
		check func(t *testing.T, j *journey)
	}{
		{"update notices", updateNoticesFollowed},
		{"unattended runs", unattendedRunsFollowed},
		{"background services", backgroundServicesFollowed},
		{"chat app connections", chatAppConnectionsFollowed},
		{"chat apps", chatAppsFollowed},
		{"first-run setup", setupFollowed},
		{"saved server", savedServerFollowed},
		{"bot desktop", botDesktopFollowed},
		{"hooks", hooksFollowed},
		{"batches", batchesFollowed},
		{"nemo relay", nemoRelayFollowed},
		{"langfuse", langfuseFollowed},
		{"local models", localModelsFollowed},
		{"model catalog", modelCatalogFollowed},
		{"scheduled jobs", scheduledJobsFollowed},
		{"disk cleanup", diskCleanupFollowed},
		{"kanban boards", kanbanBoardsFollowed},
		{"kanban events", kanbanEventsFollowed},
		{"webhooks", webhooksFollowed},
		{"webhook deliveries", webhookDeliveriesFollowed},
		{"security guidance", securityGuidanceFollowed},
		{"teams pipeline", teamsPipelineFollowed},
		{"loops", loopsFollowed},
		{"migrations", migrationsFollowed},
		{"peer runs", peerRunsFollowed},
		{"trajectory jobs", trajectoryJobsFollowed},
		{"a transcript across a break", transcriptAcrossABreak},
		{"a deleted session", deletedSessionEndsItsFollower},
		{"session lists and signals", sessionListsAndSignalsFollowed},
		{"fences", changeToAnOldReadFenced},
		{"presence", activityReportedInOrder},
		{"the window's profile switch", windowProfileSwitchFollowed},
		{"a log", logFollowedAcrossBreaksRotationsAndMoves},
		{"background processes", backgroundProcessesFollowed},
		{"rooms", roomsFollowed},
		{"bots", botsFollowed},
		{"pets", petsInstalledAndHatchesFollowed},
		{"the pause stream", pauseStreamFollowed},
		{"emergency stop", emergencyStopFollowed},
	} {
		t.Run(check.name, func(t *testing.T) { check.check(t, j) })
	}
}

// pauseStreamFollowed follows the pause state of a real embedded server with the generic follower: the first state arrives, a change
// arrives, a dropped stream opens again and resumes without handing the same state twice, a move to another connection tells FollowMoved
// and opens the stream there at once, and a client that closes ends the follower with ErrClosed. The server is not paused when it ends.
func pauseStreamFollowed(t *testing.T, j *journey) {
	srv := j.srv
	ctx := timed(t)
	c, drops := droppingClient(t, srv, ClientOptions{})
	states := newInbox[*pausev1.GetResponse]()
	told := newFollowed()
	var waits []time.Duration
	opts := promptly(told)
	opts.Wait = func(_ context.Context, pause time.Duration) bool {
		waits = append(waits, pause)
		return false
	}
	service := pausev1connect.NewPauseServiceClient(c.Conn())
	f := latest(ctx, Opens[pausev1.GetRequest, pausev1.GetResponse](service.Watch), &pausev1.GetRequest{}, states.put, opts)
	states.fedBy(f)
	first := states.await(t, "the pause state as the follow starts", func(*pausev1.GetResponse) bool { return true })
	if first.GetHolding() != nil {
		t.Fatalf("the first state holds %v, want a server that is not paused", first.GetHolding())
	}
	if _, err := service.Pause(ctx, &pausev1.PauseRequest{Reason: "a follower test"}); err != nil {
		t.Fatal(err)
	}
	undoLater(t, func(ctx context.Context) {
		pausev1connect.NewPauseServiceClient(j.c.Conn()).Unpause(ctx, &pausev1.UnpauseRequest{})
	})
	states.await(t, "the stop", func(state *pausev1.GetResponse) bool { return state.GetHolding().GetReason() == "a follower test" })
	opened := drops.opened()
	drops.cut()
	told.await(t, FollowBroke, 1)
	told.await(t, FollowResumed, 1)
	if drops.opened() <= opened {
		t.Error("the stream was never opened again after it dropped")
	}
	if _, err := service.Unpause(ctx, &pausev1.UnpauseRequest{}); err != nil {
		t.Fatal(err)
	}
	states.await(t, "the stop lifted", func(state *pausev1.GetResponse) bool { return state.GetHolding() == nil })
	moveOn(t, c, srv)
	told.await(t, FollowMoved, 1)
	told.await(t, FollowResumed, 2)
	if len(waits) != 1 {
		t.Errorf("the follower waited %d times, want once, after the drop and never after the move", len(waits))
	}
	handed := states.all()
	for i := 1; i < len(handed); i++ {
		if proto.Equal(handed[i], handed[i-1]) {
			t.Errorf("the follower handed the same state twice in a row: %v", handed[i])
		}
	}
	c.Close()
	if err := f.Wait(); !errors.Is(err, ErrClosed) {
		t.Errorf("the follower of a client that closed ended with %v, want ErrClosed", err)
	}
	if !errors.Is(told.await(t, FollowEnded, 1).Err, ErrClosed) {
		t.Error("the follower did not tell it ended with ErrClosed")
	}
}

// windowProfileSwitchFollowed verifies that a follower of the window's profile opens its stream again at once in the profile the window
// switches to, and tells FollowMoved. The profile it switches to is deleted once it ended.
func windowProfileSwitchFollowed(t *testing.T, j *journey) {
	const switched = "follower-switch"
	ctx := timed(t)
	c := clientOf(t, j.srv)
	profiles := profilev1connect.NewProfileServiceClient(j.c.Conn())
	if _, err := profiles.Create(ctx, &profilev1.CreateRequest{Name: switched, NoSkills: true}); err != nil {
		t.Fatal(err)
	}
	undoLater(t, func(ctx context.Context) {
		profiles.Delete(ctx, &profilev1.DeleteRequest{Name: switched, Others: true})
	})
	if _, err := configv1connect.NewConfigServiceClient(c.Conn()).Set(ctx, &configv1.SetRequest{Key: extensionsconfig.Debug, Value: "true",
		Profile: switched}); err != nil {
		t.Fatal(err)
	}
	values := newInbox[[]Change]()
	told := newFollowed()
	following, stop := context.WithCancel(ctx)
	ended := make(chan error, 1)
	go func() {
		ended <- c.FollowSettings(following, "", []string{extensionsconfig.Debug}, values.put, promptly(told))
	}()
	valued := func(value string) func([]Change) bool {
		return func(changes []Change) bool { return len(changes) == 1 && changes[0].JSON == value }
	}
	values.await(t, "the value in the window's profile", valued("false"))
	c.Use(switched)
	told.await(t, FollowMoved, 1)
	values.await(t, "the value in the profile the window switched to", valued("true"))
	stop()
	if err := <-ended; !errors.Is(err, context.Canceled) {
		t.Errorf("FollowSettings() ended with %v, want the end of its context", err)
	}
}

// TestAStreamThatEndsCleanlyIsABreak verifies that a stream the server closes counts as a break the follower opens again from, unless the
// course says the follow is complete.
func TestAStreamThatEndsCleanlyIsABreak(t *testing.T) {
	s := &script{turns: []turn{{marks: []int{1}, end: io.EOF}, {marks: []int{1, 2}, end: connect.NewError(connect.CodeNotFound, "Gone.")}}}
	var took []int
	told := newFollowed()
	Follow(t.Context(), cursored(s, &took), promptly(told)).Wait()
	if !slices.Equal(took, []int{1, 2}) || told.count(FollowBroke) != 1 {
		t.Errorf("after a clean end the follower took %v with %d breaks, want 1 and 2 after one break", took, told.count(FollowBroke))
	}
	if broke := told.await(t, FollowBroke, 1); broke.Err != nil {
		t.Errorf("a stream the server closed broke with %v, want no error", broke.Err)
	}
}

// TestNoCourseIsHandedANilMessage verifies that a stream that hands over neither a message nor an error, and an open that returns neither
// a stream nor an error, break with ErrNoMessage after the pause instead of reaching Take or Ended with nothing: the course's Take, which
// reads every message it gets, never sees a nil, the whole-answer course's ended is never asked about an answer before the first one,
// and the follower goes on to take what the next stream sends.
func TestNoCourseIsHandedANilMessage(t *testing.T) {
	s := &script{turns: []turn{
		{marks: []int{1}, empty: true},
		{none: true},
		{marks: []int{1, 2}, end: connect.NewError(connect.CodeNotFound, "Gone.")},
	}}
	var took []int
	told := newFollowed()
	var waits []time.Duration
	opts := promptly(told)
	opts.Wait = func(_ context.Context, pause time.Duration) bool {
		waits = append(waits, pause)
		return false
	}
	if err := Follow(t.Context(), cursored(s, &took), opts).Wait(); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("the follower ended with %v, want the NotFound of its last stream", err)
	}
	if !slices.Equal(took, []int{1, 2}) {
		t.Errorf("the follower took %v, want 1 and 2, each once", took)
	}
	for n := 1; n <= 2; n++ {
		if broke := told.await(t, FollowBroke, n); !errors.Is(broke.Err, ErrNoMessage) || connect.CodeOf(broke.Err) != connect.CodeInternal {
			t.Errorf("break %d was told with %v, want ErrNoMessage", n, broke.Err)
		}
	}
	if len(waits) != 2 {
		t.Errorf("the follower waited %v, want a pause before each of the two opens after a stream with nothing", waits)
	}
	// A whole-answer course whose every stream hands over nothing never asks its ended about an answer, and ends on the final code.
	empty := &script{turns: []turn{{empty: true}, {none: true}, {end: connect.NewError(connect.CodeNotFound, "Gone.")}}}
	asked := 0
	open := func(ctx context.Context, req *since) (Stream[pausev1.GetResponse], error) {
		stream, err := empty.open(ctx, req)
		if stream == nil || err != nil {
			return nil, err
		}
		return answering{stream}, nil
	}
	answers := wholeAnswers(t.Context(), open, &since{}, func(*pausev1.GetResponse) { t.Error("an answer was handed with no message") },
		answerCourse[pausev1.GetResponse]{ended: func(last *pausev1.GetResponse, _ error) After {
			asked++
			if last == nil {
				t.Error("ended was asked about a nil answer")
			}
			return AfterPause
		}}, promptly(newFollowed()))
	if err := answers.Wait(); connect.CodeOf(err) != connect.CodeNotFound || asked != 0 {
		t.Errorf("the whole-answer follower ended with %v after asking ended %d times, want NotFound and never", err, asked)
	}
}

// answering is a scripted stream read as pause states, for a whole-answer course: each mark is a state with a stop named by its number,
// and what ends the script ends it the same way.
type answering struct {
	marks Stream[mark]
}

func (a answering) Receive() (*pausev1.GetResponse, error) {
	m, err := a.marks.Receive()
	if m == nil {
		return nil, err
	}
	return &pausev1.GetResponse{Holding: &pausev1.Stop{Reason: fmt.Sprint(m.seq)}}, err
}

func (a answering) Close() error {
	return a.marks.Close()
}
