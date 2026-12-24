package icebath

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	extensionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/v1/extensionsv1connect"
)

// The pauses a list follower takes before it opens a stream that broke again (ListFollow): the first, doubled after each break that
// brought nothing new, up to the most. A stream that delivered a new list, or that stayed open longer than the pause, opens again after
// the first pause, and a stream that ended because the client moved to another server, or because the window it follows switched
// profile, opens again at once.
const (
	ListPause     = FollowPause
	ListPauseMost = FollowPauseMost
)

// ListFollow says how a program follows a list a server streams (FollowExtensions, FollowWidgets).
type ListFollow struct {
	// Profile is the profile whose list is followed. Empty follows the window's profile, and the follow moves to the new profile at
	// once when the window switches (Client.Use)
	Profile string
	// Pause is the first pause before a stream that broke opens again. Zero takes ListPause
	Pause time.Duration
	// PauseMost is the longest such pause. Zero takes ListPauseMost
	PauseMost time.Duration
	// Events receives what happens to the stream, each break, move and resume and the end, in order, and must return quickly. Nil
	// tells nothing
	Events func(FollowEvent)
}

// options returns the follower options f asks for: its pauses, and an end only when the server has no such stream, since a list a
// profile or a permission refuses for now is asked for again after the pause.
func (f ListFollow) options() FollowOptions {
	return FollowOptions{Pause: f.Pause, PauseMost: f.PauseMost, Final: []connect.Code{connect.CodeUnimplemented}, Events: f.Events}
}

// switchedWith returns what tells a follow of profile that the window switched profile: nothing for a named profile, which the follow
// keeps whatever the window does.
func (c *Client) switchedWith(profile string) func() <-chan struct{} {
	if profile != "" {
		return nil
	}
	return c.profileChanged
}

// FollowExtensions follows the extensions of the profile follow names (ExtensionService.Watch) for as long as ctx lasts: listed is called
// with the list as the follow starts and with each later list that differs from the last one it was called with, so a list the server
// sends again after a break or a move, unchanged, is not told twice. It is called from one goroutine, one call at a time, in order, and
// must return quickly. FollowExtensions returns the cause of ctx, ErrClosed when the client closed, and the error of a server that has no
// extension stream.
func (c *Client) FollowExtensions(ctx context.Context, follow ListFollow, listed func(*extensionsv1.ListResponse)) error {
	service := extensionsv1connect.NewExtensionServiceClient(c.conn)
	return latest(ctx, Opens[extensionsv1.WatchRequest, extensionsv1.ListResponse](service.Watch),
		&extensionsv1.WatchRequest{Profile: follow.Profile}, listed, c.tracking(follow.Profile, follow.options())).Wait()
}

// FollowWidgets follows the widgets of the profile follow names (WidgetService.Watch) as FollowExtensions follows the extensions: the
// built-in widgets first, under the extension icebath, then those of each running extension. A program closes a widget it shows that
// leaves the list or whose mode changed (WidgetRun.Listed).
func (c *Client) FollowWidgets(ctx context.Context, follow ListFollow, listed func([]*extensionsv1.Widget)) error {
	service := extensionsv1connect.NewWidgetServiceClient(c.conn)
	return latest(ctx, Opens[extensionsv1.WidgetsRequest, extensionsv1.WidgetsResponse](service.Watch),
		&extensionsv1.WidgetsRequest{Profile: follow.Profile}, func(list *extensionsv1.WidgetsResponse) { listed(list.GetWidgets()) },
		c.tracking(follow.Profile, follow.options())).Wait()
}

// FollowExtensionEvents hands each the events the extensions of request's profile broadcast to clients, all of them or those request
// names (ExtensionService.Events), for as long as ctx lasts. Every stream opens with an event of sequence 0 that carries nothing else and
// marks it open, and numbers its events from 1: the broadcasts sent while a stream was down are not sent again, so after a break the
// sequence 0 event tells the program to read again what it builds from the events. ExtensionEvent.dropped counts the events a stream
// skipped because the program took them too slowly. It ends when ctx ends, when the client closes, or when the server has no such
// stream, and follows the window's new profile at once when request names none and the window switches.
func (c *Client) FollowExtensionEvents(ctx context.Context, request *extensionsv1.EventsRequest, each func(*extensionsv1.ExtensionEvent),
	opts FollowOptions) *Follower {
	request = orNew(request)
	service := extensionsv1connect.NewExtensionServiceClient(c.conn)
	return signals(ctx, Opens[extensionsv1.EventsRequest, extensionsv1.ExtensionEvent](service.Events), request, each,
		c.tracking(request.GetProfile(), opts))
}

// Names of the keys a widget takes, as protocolv1.Key.name names them, beside one lowercase character and the function keys
// (FunctionKey). The server also takes the names a program's toolkit may give a key, such as escape, return, pagedown or a keypad name,
// and ctrl+, alt+ and shift+ before a name, and names each key in this vocabulary before a widget sees it.
const (
	KeyEsc       = "esc"
	KeyEnter     = "enter"
	KeyTab       = "tab"
	KeyBackspace = "backspace"
	KeyDelete    = "delete"
	KeyInsert    = "insert"
	KeySpace     = "space"
	KeyUp        = "up"
	KeyDown      = "down"
	KeyLeft      = "left"
	KeyRight     = "right"
	KeyHome      = "home"
	KeyEnd       = "end"
	KeyPageUp    = "pgup"
	KeyPageDown  = "pgdn"
)

// FunctionKey returns the name of the function key n, from f1 to f24.
func FunctionKey(n int) string {
	return "f" + strconv.Itoa(n)
}

// FeatureWidgets is the client feature a window declares when it shows widgets itself (ClientOptions.Features). A widget's slash
// command then sends that window the client action OPEN_WIDGET in place of text, and the program opens the widget with OpenWidget. A
// window that does not declare it gets the widget rendered once as text.
const FeatureWidgets = "widgets"

// WidgetRefreshLeast is the shortest pace at which a program ticks and renders a widget again, whatever its spec says.
const WidgetRefreshLeast = 100 * time.Millisecond

// WidgetOptions say how a program shows one widget (OpenWidget).
type WidgetOptions struct {
	// Profile is the profile the widget's extension runs in, the window's profile when empty
	Profile string
	// Argument is what the widget's slash command was given after its name, whole, as UiAction.argument carries it
	Argument string
	// Cols and Rows are the size, in character cells, the program shows the widget at, each at least 1. Resize changes it
	Cols, Rows int
	// Viewed receives each view the widget renders that differs from the one before, and the view again after a failure ended. It is
	// called from the widget's own goroutine, one call at a time, and must return quickly
	Viewed func(*protocolv1.WidgetView)
	// Failed receives a call that failed, once until a later call succeeds, or until another failure says something else. Nil drops it
	Failed func(error)
}

// WidgetUsageError says a widget does not take the argument it was opened with.
type WidgetUsageError struct {
	// Usage is the line that says what the widget takes, such as "Usage: /weather [place]"
	Usage string
}

// Error returns the usage line.
func (w *WidgetUsageError) Error() string {
	if w.Usage == "" {
		return "The widget does not take that argument."
	}
	return w.Usage
}

// Errors of a widget a program shows.
var (
	errWidgetSize   = errors.New("A widget is shown at least one cell wide and one cell tall.")
	errWidgetKeys   = errors.New("This widget takes no keys.")
	errWidgetGone   = errors.New("The widget is closed, so it takes no more keys.")
	errWidgetNone   = errors.New("Name the widget to open, as the widget list gives it.")
	errWidgetClosed = errors.New("The program closed the widget.")
)

// WidgetRun is one widget a program shows. The program holds nothing of it but the run: the run holds the widget's state, renders it
// at the size the program shows it at, ticks it at the pace its spec declares, and sends it the keys the program passes on, all through
// the server the client reaches, and hands the program each view as data. Its methods are safe for use by several goroutines.
type WidgetRun struct {
	service extensionsv1connect.WidgetServiceClient
	widget  *extensionsv1.Widget
	opts    WidgetOptions
	stop    context.CancelCauseFunc
	done    chan struct{}
	// wake says keys or a new size wait for the run
	wake chan struct{}
	// state is the widget's state as the last call returned it, shown the view the program was handed last, failing what the last
	// failure said, empty after a call that succeeded, and told set once a failure was told since the program was handed a view. Only
	// the run's goroutine uses them
	state   []byte
	shown   *protocolv1.WidgetView
	failing string
	told    bool

	mu sync.Mutex
	// keys wait to be sent, in order, and cols and rows are the size the program shows the widget at, resized once it changed
	keys       []*protocolv1.Key
	cols, rows int
	resized    bool
	// err is why the run ended, ended once it did
	err   error
	ended bool
}

// OpenWidget opens widget, as the widget list gives it (FollowWidgets, WidgetService.List), with the argument its slash command was
// given (WidgetService.Open), and runs it until the widget closes itself, the program closes it, it is no longer registered, or ctx
// ends. A slash command answered with the client action OPEN_WIDGET names the widget by UiAction.extension and UiAction.target, its
// key in the list, and carries the argument. Only a window that declared FeatureWidgets gets that action. The run renders the widget at
// once and hands each view to WidgetOptions.Viewed. A widget that does not take the argument fails the open with *WidgetUsageError,
// whose usage line the program shows instead.
func (c *Client) OpenWidget(ctx context.Context, widget *extensionsv1.Widget, opts WidgetOptions) (*WidgetRun, error) {
	if widget == nil || widget.GetKey() == "" {
		return nil, errWidgetNone
	}
	if opts.Cols < 1 || opts.Rows < 1 {
		return nil, errWidgetSize
	}
	service := extensionsv1connect.NewWidgetServiceClient(c.conn)
	opened, err := service.Open(ctx, &extensionsv1.OpenWidgetRequest{Profile: opts.Profile, Extension: widget.GetExtension(),
		Id: widget.GetKey(), Argument: opts.Argument})
	if err != nil {
		return nil, err
	}
	if !opened.GetState().GetOpen() {
		return nil, &WidgetUsageError{Usage: opened.GetUsage()}
	}
	life, stop := context.WithCancelCause(ctx)
	w := &WidgetRun{service: service, widget: widget, opts: opts, stop: stop, done: make(chan struct{}), wake: make(chan struct{}, 1),
		state: opened.GetState().GetState(), cols: opts.Cols, rows: opts.Rows}
	go w.run(life)
	return w, nil
}

// Press sends key to the widget: a key a person pressed, by its name (KeyEnter, FunctionKey, one lowercase character) with its
// modifiers, or text a person pasted, with paste set and no name. Keys go one at a time, in the order Press was called, each with the
// state the call before it returned, and no tick runs while one is on its way. A key that fails is told to Failed, and the keys pressed
// before that failure was told that still wait are dropped. Press refuses a key for a widget that takes none, and once the widget closed.
func (w *WidgetRun) Press(key *protocolv1.Key) error {
	if !w.widget.GetSpec().GetInput() {
		return errWidgetKeys
	}
	w.mu.Lock()
	if w.ended {
		w.mu.Unlock()
		return errWidgetGone
	}
	w.keys = append(w.keys, key)
	w.mu.Unlock()
	w.poke()
	return nil
}

// Resize says the program shows the widget at cols by rows character cells from now on, and the widget is rendered again at that size.
func (w *WidgetRun) Resize(cols, rows int) error {
	if cols < 1 || rows < 1 {
		return errWidgetSize
	}
	w.mu.Lock()
	if cols != w.cols || rows != w.rows {
		w.cols, w.rows, w.resized = cols, rows, true
	}
	w.mu.Unlock()
	w.poke()
	return nil
}

// Listed reports whether the widget is still in widgets, a widget list the server sent, with the mode it was opened with. A program
// closes a widget that is not.
func (w *WidgetRun) Listed(widgets []*extensionsv1.Widget) bool {
	for _, listed := range widgets {
		if listed.GetExtension() == w.widget.GetExtension() && listed.GetKey() == w.widget.GetKey() {
			return listed.GetSpec().GetMode() == w.widget.GetSpec().GetMode()
		}
	}
	return false
}

// Close closes the widget: no call goes to the server for it any more. It returns at once, and Done is closed once the run is gone.
func (w *WidgetRun) Close() {
	w.stop(errWidgetClosed)
}

// Done is closed once the run ended and makes no more calls.
func (w *WidgetRun) Done() <-chan struct{} {
	return w.done
}

// Err returns why the run ended, once Done is closed: nil when the widget closed itself or the program closed it, the server's error
// when the widget is no longer registered (NotFound), ErrClosed when the client closed, and the cause of the context the widget was
// opened with when that ended.
func (w *WidgetRun) Err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

// poke wakes the run.
func (w *WidgetRun) poke() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// end records why the run ended and refuses keys from now on.
func (w *WidgetRun) end(err error) {
	if errors.Is(err, errWidgetClosed) {
		err = nil
	}
	w.mu.Lock()
	w.err, w.ended, w.keys = err, true, nil
	w.mu.Unlock()
}

// taken returns the keys that wait, and whether the size the widget is shown at changed since the last render.
func (w *WidgetRun) taken() ([]*protocolv1.Key, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	keys, resized := w.keys, w.resized
	w.keys = nil
	return keys, resized
}

// size returns the size the widget is shown at, for a render that takes any change of it, and leaves the keys that wait.
func (w *WidgetRun) size() (int, int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.resized = false
	return w.cols, w.rows
}

// run drives the widget until ctx ends or the widget closes: it renders it, ticks and renders it again at its pace, and sends its keys
// and renders it after each, one call at a time.
func (w *WidgetRun) run(ctx context.Context) {
	defer close(w.done)
	spec := w.widget.GetSpec()
	pace := spec.GetRefresh().AsDuration()
	if pace > 0 {
		pace = max(pace, WidgetRefreshLeast)
	}
	ticks := spec.GetTick()
	var timer *time.Timer
	var due <-chan time.Time
	arm := func() {
		if pace <= 0 {
			return
		}
		if timer == nil {
			timer = time.NewTimer(pace)
		} else {
			timer.Reset(pace)
		}
		due = timer.C
	}
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	if !w.render(ctx) {
		return
	}
	arm()
	for {
		select {
		case <-ctx.Done():
			w.end(context.Cause(ctx))
			return
		case <-w.wake:
			keys, resized := w.taken()
			for _, key := range keys {
				answer, err := w.service.Press(ctx, &extensionsv1.PressWidgetRequest{Profile: w.opts.Profile,
					Extension: w.widget.GetExtension(), Id: w.widget.GetKey(), State: w.state, Key: key})
				if err != nil {
					if !w.failed(ctx, err) {
						return
					}
					// The keys pressed after the one that failed were meant for a widget that took it, so they are dropped.
					break
				}
				if !w.next(answer.GetState()) || !w.render(ctx) {
					return
				}
				resized = false
			}
			if resized && !w.render(ctx) {
				return
			}
		case <-due:
			due = nil
			if ticks {
				answer, err := w.service.Tick(ctx, &extensionsv1.TickWidgetRequest{Profile: w.opts.Profile,
					Extension: w.widget.GetExtension(), Id: w.widget.GetKey(), State: w.state})
				switch {
				case connect.CodeOf(err) == connect.CodeFailedPrecondition && ctx.Err() == nil:
					// The widget does not tick after all: it is still rendered at its pace.
					ticks = false
					w.failed(ctx, err)
				case err != nil:
					if !w.failed(ctx, err) {
						return
					}
					arm()
					continue
				case !w.next(answer.GetState()):
					return
				}
			}
			if !w.render(ctx) {
				return
			}
			arm()
		}
	}
}

// next takes the state a call returned, and ends the run when the widget closed itself, which it reports.
func (w *WidgetRun) next(state *protocolv1.WidgetState) bool {
	if !state.GetOpen() {
		w.end(nil)
		return false
	}
	w.state = state.GetState()
	w.failing = ""
	return true
}

// render renders the widget at the size the program shows it at and hands the program the view when it differs from the one it was
// handed last, or when a failure was told since. It reports whether the run goes on.
func (w *WidgetRun) render(ctx context.Context) bool {
	cols, rows := w.size()
	answer, err := w.service.Render(ctx, &extensionsv1.RenderWidgetRequest{Profile: w.opts.Profile, Extension: w.widget.GetExtension(),
		Id: w.widget.GetKey(), State: w.state, Cols: int32(cols), Rows: int32(rows)})
	if err != nil {
		return w.failed(ctx, err)
	}
	view := answer.GetView()
	w.failing = ""
	if w.shown != nil && !w.told && proto.Equal(view, w.shown) {
		return true
	}
	w.shown, w.told = view, false
	if w.opts.Viewed != nil {
		w.opts.Viewed(view)
	}
	return true
}

// failed handles a call that failed with err and reports whether the run goes on. A run whose context ended, a client that closed and
// a widget no longer registered end it. Any other failure is told to Failed once, until a call succeeds or another failure says
// something else.
func (w *WidgetRun) failed(ctx context.Context, err error) bool {
	switch {
	case ctx.Err() != nil:
		w.end(context.Cause(ctx))
		return false
	case errors.Is(err, ErrClosed):
		w.end(ErrClosed)
		return false
	case connect.CodeOf(err) == connect.CodeNotFound:
		w.end(err)
		return false
	}
	if said := err.Error(); said != w.failing {
		w.failing, w.told = said, true
		if w.opts.Failed != nil {
			w.opts.Failed(err)
		}
	}
	return true
}
