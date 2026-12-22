package icebath

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/nickheyer/icebath/v2/internal/profile"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	extensionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1/extensionsv1connect"
)

// TestTheExtensionListsAreFollowed verifies, against a server in this process, that FollowExtensions and FollowWidgets each hand the
// program the list as the follow starts, and end with their context.
func TestTheExtensionListsAreFollowed(t *testing.T) {
	dir := isolated(t)
	srv := serving(t, ServerOptions{Dir: dir, Private: true})
	ctx := timed(t)
	c := clientOf(t, srv)
	extensions, widgets := make(chan *extensionsv1.ListResponse, 4), make(chan []*extensionsv1.Widget, 4)
	following, stop := context.WithCancel(ctx)
	ended := make(chan error, 2)
	go func() {
		ended <- c.FollowExtensions(following, ListFollow{}, func(list *extensionsv1.ListResponse) { extensions <- list })
	}()
	go func() {
		ended <- c.FollowWidgets(following, ListFollow{}, func(list []*extensionsv1.Widget) { widgets <- list })
	}()
	select {
	case <-extensions:
	case <-ctx.Done():
		t.Fatal("FollowExtensions() never handed the program the extension list")
	}
	select {
	case <-widgets:
	case <-ctx.Done():
		t.Fatal("FollowWidgets() never handed the program the widget list")
	}
	stop()
	for range 2 {
		if err := <-ended; !errors.Is(err, context.Canceled) {
			t.Errorf("a list follow ended with %v, want the end of its context", err)
		}
	}
}

// widgetCount is the state the widgets of shelf hold.
type widgetCount struct {
	Count int `json:"count"`
}

// shelf is a widget service on another computer. Its list holds a counter, which takes keys (up adds ten, q closes it, and the name bad
// is refused) and no argument but none or "start", a clock, which ticks every 10 milliseconds and closes itself on its third tick, and
// a ghost, which opens and then is no longer registered. Its first watch sends the list and breaks, and every later one sends that list
// again, then the list with a fourth widget, and stays open.
type shelf struct {
	extensionsv1connect.UnimplementedWidgetServiceHandler
	watches atomic.Int32
}

func (s *shelf) Mount(services *connect.Server) {
	extensionsv1connect.RegisterWidgetServiceHandler(services, s)
}

// shelved returns the widget of shelf with key, and the list of its widgets, with a fourth widget when more is set.
func shelved(key string, more bool) (*extensionsv1.Widget, []*extensionsv1.Widget) {
	widgets := []*extensionsv1.Widget{
		{Extension: "sample", Key: "counter", Spec: &protocolv1.Widget{Id: "counter", Help: "Counts.", Mode: protocolv1.Mode_MODE_MODAL,
			Input: true}},
		{Extension: "sample", Key: "clock", Spec: &protocolv1.Widget{Id: "clock", Help: "Ticks.", Mode: protocolv1.Mode_MODE_AMBIENT,
			Tick: true, Refresh: durationpb.New(10 * time.Millisecond)}},
		{Extension: "sample", Key: "ghost", Spec: &protocolv1.Widget{Id: "ghost", Help: "Goes.", Mode: protocolv1.Mode_MODE_AMBIENT}},
	}
	if more {
		widgets = append(widgets, &extensionsv1.Widget{Extension: "sample", Key: "late", Spec: &protocolv1.Widget{Id: "late"}})
	}
	for _, widget := range widgets {
		if widget.GetKey() == key {
			return widget, widgets
		}
	}
	return nil, widgets
}

func (s *shelf) Watch(ctx context.Context, _ *extensionsv1.WidgetsRequest, stream extensionsv1connect.WidgetServiceWatchServerStream) error {
	_, first := shelved("", false)
	if err := stream.Send(&extensionsv1.WidgetsResponse{Widgets: first}); err != nil {
		return err
	}
	if s.watches.Add(1) == 1 {
		return nil
	}
	_, more := shelved("", true)
	if err := stream.Send(&extensionsv1.WidgetsResponse{Widgets: more}); err != nil {
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}

// counted returns the state the shelf's widgets hold as the count n says, open or not.
func counted(n int, open bool) *protocolv1.WidgetState {
	data, _ := json.Marshal(widgetCount{Count: n})
	return &protocolv1.WidgetState{State: data, Open: open}
}

// countOf returns the count a state holds.
func countOf(state []byte) int {
	var held widgetCount
	json.Unmarshal(state, &held)
	return held.Count
}

func (s *shelf) Open(_ context.Context, request *extensionsv1.OpenWidgetRequest) (*extensionsv1.OpenWidgetResponse, error) {
	if request.GetArgument() != "" && request.GetArgument() != "start" {
		return &extensionsv1.OpenWidgetResponse{State: counted(0, false), Usage: "Usage: /" + request.GetId() + " [start]"}, nil
	}
	return &extensionsv1.OpenWidgetResponse{State: counted(0, true)}, nil
}

func (s *shelf) Press(_ context.Context, request *extensionsv1.PressWidgetRequest) (*extensionsv1.PressWidgetResponse, error) {
	n := countOf(request.GetState())
	switch request.GetKey().GetName() {
	case KeyUp:
		return &extensionsv1.PressWidgetResponse{State: counted(n+10, true)}, nil
	case "q":
		return &extensionsv1.PressWidgetResponse{State: counted(n, false)}, nil
	}
	return nil, connect.NewError(connect.CodeInvalidArgument, "The key "+request.GetKey().GetName()+" is no key a widget takes.")
}

func (s *shelf) Tick(_ context.Context, request *extensionsv1.TickWidgetRequest) (*extensionsv1.TickWidgetResponse, error) {
	n := countOf(request.GetState()) + 1
	return &extensionsv1.TickWidgetResponse{State: counted(n, n < 3)}, nil
}

func (s *shelf) Render(_ context.Context, request *extensionsv1.RenderWidgetRequest) (*extensionsv1.RenderWidgetResponse, error) {
	if request.GetId() == "ghost" {
		return nil, connect.NewError(connect.CodeNotFound, "The widget ghost is no longer registered.")
	}
	text := fmt.Sprintf("%s %d at %dx%d", request.GetId(), countOf(request.GetState()), request.GetCols(), request.GetRows())
	return &extensionsv1.RenderWidgetResponse{View: &protocolv1.WidgetView{Lines: []*protocolv1.WidgetLine{{
		Spans: []*protocolv1.Span{{Text: text, Role: protocolv1.Role_ROLE_TEXT}}}}}}, nil
}

// viewed waits for the next view a widget run hands the program and returns its text.
func viewed(t *testing.T, ctx context.Context, views <-chan *protocolv1.WidgetView, what string) string {
	t.Helper()
	select {
	case view := <-views:
		var text strings.Builder
		for _, line := range view.GetLines() {
			for _, span := range line.GetSpans() {
				text.WriteString(span.GetText())
			}
		}
		return text.String()
	case <-ctx.Done():
		t.Fatalf("the widget never showed %s", what)
		return ""
	}
}

// runEnded waits for a widget run to end and returns its error.
func runEnded(t *testing.T, ctx context.Context, run *WidgetRun, what string) error {
	t.Helper()
	select {
	case <-run.Done():
		return run.Err()
	case <-ctx.Done():
		t.Fatalf("the widget never ended after %s", what)
		return nil
	}
}

// TestAWidgetIsDrivenByTheClientThatShowsIt verifies, against a widget service on another computer, that the widget list is followed
// across a break without telling an unchanged list twice; that a widget opened with an argument it does not take fails with its usage
// line; that a widget is rendered at the size it is shown at and again after a resize, takes keys in order, tells a refused key once and
// shows its view again once a key succeeds after it, and ends when it closes itself; that a ticking widget ticks at its pace until it
// closes itself and takes no keys; that a widget no longer registered ends the run with the server's error; and that the program can
// close a run.
func TestAWidgetIsDrivenByTheClientThatShowsIt(t *testing.T) {
	isolated(t)
	far := remoteServing(t, "secret-password-32", listing{names: []string{profile.Default}}, &shelf{})
	ctx := timed(t)
	c, err := Remote(ctx, far.link(t), ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	lists := make(chan []*extensionsv1.Widget, 8)
	following, stop := context.WithCancel(ctx)
	followed := make(chan error, 1)
	go func() {
		followed <- c.FollowWidgets(following, ListFollow{Pause: time.Millisecond}, func(list []*extensionsv1.Widget) { lists <- list })
	}()
	for i, want := range []int{3, 4} {
		select {
		case list := <-lists:
			if len(list) != want {
				t.Errorf("list %d holds %d widgets, want %d: an unchanged list was told again", i+1, len(list), want)
			}
		case <-ctx.Done():
			t.Fatalf("FollowWidgets() never told list %d", i+1)
		}
	}
	stop()
	if err := <-followed; !errors.Is(err, context.Canceled) {
		t.Errorf("FollowWidgets() ended with %v, want the end of its context", err)
	}

	counter, listed := shelved("counter", false)
	if _, err := c.OpenWidget(ctx, counter, WidgetOptions{Argument: "sideways", Cols: 20, Rows: 2}); err == nil ||
		err.Error() != "Usage: /counter [start]" {
		t.Errorf("OpenWidget() with an argument it does not take = %v, want its usage line", err)
	}
	if _, err := c.OpenWidget(ctx, counter, WidgetOptions{Cols: 0, Rows: 2}); err == nil {
		t.Error("OpenWidget() at no width succeeded")
	}
	views, failures := make(chan *protocolv1.WidgetView, 16), make(chan error, 16)
	run, err := c.OpenWidget(ctx, counter, WidgetOptions{Argument: "start", Cols: 20, Rows: 2,
		Viewed: func(view *protocolv1.WidgetView) { views <- proto.CloneOf(view) }, Failed: func(err error) { failures <- err }})
	if err != nil {
		t.Fatal(err)
	}
	if got := viewed(t, ctx, views, "its first view"); got != "counter 0 at 20x2" {
		t.Errorf("the first view = %q", got)
	}
	if !run.Listed(listed) {
		t.Error("Listed() of the list the widget came from = false")
	}
	moved := proto.CloneOf(counter)
	moved.Spec.Mode = protocolv1.Mode_MODE_AMBIENT
	if run.Listed([]*extensionsv1.Widget{moved}) || run.Listed(nil) {
		t.Error("Listed() of a list without the widget, or with its mode changed, = true")
	}
	if err := run.Resize(30, 3); err != nil {
		t.Fatal(err)
	}
	if got := viewed(t, ctx, views, "the view after a resize"); got != "counter 0 at 30x3" {
		t.Errorf("the view after a resize = %q", got)
	}
	if err := run.Resize(30, 0); err == nil {
		t.Error("Resize() to no height succeeded")
	}
	for _, key := range []*protocolv1.Key{{Name: KeyUp}, {Name: KeyUp}} {
		if err := run.Press(key); err != nil {
			t.Fatal(err)
		}
	}
	if got := viewed(t, ctx, views, "the first key"); got != "counter 10 at 30x3" {
		t.Errorf("the view after the first key = %q", got)
	}
	if got := viewed(t, ctx, views, "the second key"); got != "counter 20 at 30x3" {
		t.Errorf("the view after the second key = %q", got)
	}
	if err := run.Press(&protocolv1.Key{Name: "bad"}); err != nil {
		t.Fatal(err)
	}
	select {
	case failed := <-failures:
		if connect.CodeOf(failed) != connect.CodeInvalidArgument {
			t.Errorf("the refused key was told as %v", failed)
		}
	case <-ctx.Done():
		t.Fatal("the refused key was never told")
	}
	if err := run.Press(&protocolv1.Key{Name: KeyUp}); err != nil {
		t.Fatal(err)
	}
	if got := viewed(t, ctx, views, "the key after the refused one"); got != "counter 30 at 30x3" {
		t.Errorf("the view after the refused key = %q", got)
	}
	if err := run.Press(&protocolv1.Key{Name: "q"}); err != nil {
		t.Fatal(err)
	}
	if err := runEnded(t, ctx, run, "the key that closes it"); err != nil {
		t.Errorf("a widget that closed itself ended with %v, want nil", err)
	}
	if err := run.Press(&protocolv1.Key{Name: KeyUp}); err == nil {
		t.Error("Press() on a closed widget succeeded")
	}
	select {
	case failed := <-failures:
		t.Errorf("a failure was told twice, or once more: %v", failed)
	default:
	}

	clock, _ := shelved("clock", false)
	ticks := make(chan *protocolv1.WidgetView, 8)
	ticking, err := c.OpenWidget(ctx, clock, WidgetOptions{Cols: 10, Rows: 1,
		Viewed: func(view *protocolv1.WidgetView) { ticks <- proto.CloneOf(view) }})
	if err != nil {
		t.Fatal(err)
	}
	if err := ticking.Press(&protocolv1.Key{Name: KeyEnter}); err == nil {
		t.Error("Press() on a widget that takes no keys succeeded")
	}
	for _, want := range []string{"clock 0 at 10x1", "clock 1 at 10x1", "clock 2 at 10x1"} {
		if got := viewed(t, ctx, ticks, want); got != want {
			t.Errorf("the clock showed %q, want %q", got, want)
		}
	}
	if err := runEnded(t, ctx, ticking, "its third tick"); err != nil {
		t.Errorf("a clock that closed itself ended with %v, want nil", err)
	}

	ghost, _ := shelved("ghost", false)
	gone, err := c.OpenWidget(ctx, ghost, WidgetOptions{Cols: 10, Rows: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := runEnded(t, ctx, gone, "the server said it is no longer registered"); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("a widget no longer registered ended with %v, want NotFound", err)
	}

	closing, err := c.OpenWidget(ctx, counter, WidgetOptions{Cols: 10, Rows: 1})
	if err != nil {
		t.Fatal(err)
	}
	closing.Close()
	if err := runEnded(t, ctx, closing, "the program closed it"); err != nil {
		t.Errorf("a widget the program closed ended with %v, want nil", err)
	}
}

// TestFunctionKeysAreNamed verifies the names of the function keys.
func TestFunctionKeysAreNamed(t *testing.T) {
	if FunctionKey(1) != "f1" || FunctionKey(24) != "f24" {
		t.Errorf("FunctionKey() = %s, %s", FunctionKey(1), FunctionKey(24))
	}
}
