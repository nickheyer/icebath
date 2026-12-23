package server

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	extensionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/v1/extensionsv1connect"
)

// shelf is a set of built-in widgets a test can change, which records what each widget is asked.
type shelf struct {
	mu      sync.Mutex
	widgets []extensions.Builtin
	keys    []*protocolv1.Key
	served  []string
}

func (*shelf) Runtimes() []extensions.Runtime { return nil }
func (*shelf) Kinds() []extensions.Kind       { return nil }

func (s *shelf) Builtins(*config.Config) []extensions.Builtin {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]extensions.Builtin(nil), s.widgets...)
}

// put replaces the widgets of the shelf.
func (s *shelf) put(widgets ...extensions.Builtin) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.widgets = widgets
}

// pressed returns the keys the widgets were given so far.
func (s *shelf) pressed() []*protocolv1.Key {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*protocolv1.Key(nil), s.keys...)
}

// asked returns the kinds of request the widgets were sent so far.
func (s *shelf) asked() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.served...)
}

// clockState is the state of the test clock widget.
type clockState struct {
	Zone  string `json:"zone"`
	Ticks int    `json:"ticks"`
}

// clock returns a built-in widget with spec that opens closed for the argument "nowhere", records each key and request, counts its
// ticks and renders its zone, the size it was asked for and a picture.
func (s *shelf) clock(spec *protocolv1.Widget) extensions.Builtin {
	return extensions.Builtin{Spec: spec, Serve: func(_ context.Context, _ *config.Config, request proto.Message) (proto.Message, error) {
		s.mu.Lock()
		s.served = append(s.served, extensions.KindOf(request))
		s.mu.Unlock()
		encode := func(state clockState, open bool) (proto.Message, error) {
			data, err := json.Marshal(state)
			return &protocolv1.WidgetState{State: data, Open: open}, err
		}
		decode := func(data []byte) clockState {
			var state clockState
			json.Unmarshal(data, &state)
			return state
		}
		switch asked := request.(type) {
		case *protocolv1.WidgetOpen:
			return encode(clockState{Zone: asked.GetArgument()}, asked.GetArgument() != "nowhere")
		case *protocolv1.WidgetInput:
			s.mu.Lock()
			s.keys = append(s.keys, asked.GetKey())
			s.mu.Unlock()
			return &protocolv1.WidgetState{State: asked.GetState(), Open: asked.GetKey().GetName() != "esc"}, nil
		case *protocolv1.WidgetTick:
			state := decode(asked.GetState())
			state.Ticks++
			return encode(state, true)
		case *protocolv1.WidgetRender:
			state := decode(asked.GetState())
			return &protocolv1.WidgetView{Lines: []*protocolv1.WidgetLine{
				{Spans: []*protocolv1.Span{{Text: "Zone "}, {Text: state.Zone, Bold: true}}},
				{Spans: []*protocolv1.Span{{Text: "ticks " + strings.Repeat("|", state.Ticks)}}},
				{Picture: []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")},
			}}, nil
		}
		return nil, nil
	}}
}

// widgetHarness starts a server with the widgets of s and returns its configuration, host, verbs and widget client.
func widgetHarness(t *testing.T, s *shelf) (*config.Config, *extensions.Extensions, *Verbs, extensionsv1connect.WidgetServiceClient) {
	t.Helper()
	cfg, host, srv, svc, _ := newExtensionHarness(t, s)
	seedCatalog(t, cfg)
	client := extensionsv1connect.NewWidgetServiceClient(connect.NewClient(connectinprocess.New(srv.Services())))
	return cfg, host, &Verbs{service: svc}, client
}

// clockSpec is the spec of the test clock widget.
func clockSpec() *protocolv1.Widget {
	return &protocolv1.Widget{Id: "clock", Help: "Shows the time", Usage: "Usage: /clock [zone]", Mode: protocolv1.Mode_MODE_MODAL,
		Refresh: durationpb.New(time.Second), Tick: true, Input: true}
}

// TestListNormalizesWidgetSpecs verifies the server serves every widget spec normalized: help and usage as one line of plain text
// (usage without its label and command), an unspecified or unknown mode as ambient, a refresh of at least 100 milliseconds or none,
// and no widget whose id cannot be a slash command.
func TestListNormalizesWidgetSpecs(t *testing.T) {
	s := &shelf{}
	s.put(s.clock(&protocolv1.Widget{Id: "clock", Help: "\x1b[31mRed\x1b[0m\tclock\nface\x07", Usage: "usage: /clock [zone]\n",
		Refresh: durationpb.New(10 * time.Millisecond), Tick: true}),
		s.clock(&protocolv1.Widget{Id: "odd", Mode: protocolv1.Mode(7), Refresh: durationpb.New(-time.Second)}),
		s.clock(&protocolv1.Widget{Id: "two words"}))
	_, _, _, client := widgetHarness(t, s)
	listed, err := client.List(t.Context(), &extensionsv1.WidgetsRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.GetWidgets()) != 2 {
		t.Fatalf("List = %v, want clock and odd alone", listed.GetWidgets())
	}
	clock, odd := listed.GetWidgets()[0].GetSpec(), listed.GetWidgets()[1].GetSpec()
	if clock.GetHelp() != "Red clock face" || clock.GetUsage() != "[zone]" || clock.GetMode() != protocolv1.Mode_MODE_AMBIENT ||
		clock.GetRefresh().AsDuration() != 100*time.Millisecond {
		t.Errorf("clock spec = %v, want plain help, bare usage, ambient, refresh 100ms", clock)
	}
	if odd.GetMode() != protocolv1.Mode_MODE_AMBIENT || odd.GetRefresh() != nil {
		t.Errorf("odd spec = %v, want ambient with no refresh", odd)
	}
}

// TestPressAndTickRefuseWidgetsThatDoNotTakeThem verifies a widget that takes no keys is sent none and one that does not tick is
// ticked never, each refused with FAILED_PRECONDITION before the widget is asked.
func TestPressAndTickRefuseWidgetsThatDoNotTakeThem(t *testing.T) {
	s := &shelf{}
	s.put(s.clock(&protocolv1.Widget{Id: "still", Mode: protocolv1.Mode_MODE_MODAL}))
	_, _, _, client := widgetHarness(t, s)
	ctx := t.Context()
	_, err := client.Press(ctx, &extensionsv1.PressWidgetRequest{Profile: "default", Extension: extensions.Itself, Id: "still",
		Key: &protocolv1.Key{Name: "enter"}})
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("Press on a widget without input = %v, want FAILED_PRECONDITION", err)
	}
	_, err = client.Tick(ctx, &extensionsv1.TickWidgetRequest{Profile: "default", Extension: extensions.Itself, Id: "still"})
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("Tick on a widget that does not tick = %v, want FAILED_PRECONDITION", err)
	}
	if asked := s.asked(); len(asked) != 0 {
		t.Errorf("the widget was asked %v, want nothing", asked)
	}
	if _, err := client.Press(ctx, &extensionsv1.PressWidgetRequest{Profile: "default", Extension: extensions.Itself, Id: "gone",
		Key: &protocolv1.Key{Name: "enter"}}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("Press on a widget that does not exist = %v, want NOT_FOUND", err)
	}
}

// TestPressNamesKeysInTheProtocolVocabulary verifies every key reaches a widget named in the protocol vocabulary: aliases and keypad
// names become the names they stand for, modifiers become flags, an uppercase character becomes the lowercase one with shift set, a
// printable key gets the text it types, and a name outside the vocabulary is refused before the widget sees it.
func TestPressNamesKeysInTheProtocolVocabulary(t *testing.T) {
	s := &shelf{}
	s.put(s.clock(clockSpec()))
	_, _, _, client := widgetHarness(t, s)
	cases := []struct {
		sent, want *protocolv1.Key
	}{
		{&protocolv1.Key{Name: "pgdown"}, &protocolv1.Key{Name: "pgdn"}},
		{&protocolv1.Key{Name: "kppgdown"}, &protocolv1.Key{Name: "pgdn"}},
		{&protocolv1.Key{Name: "PageUp"}, &protocolv1.Key{Name: "pgup"}},
		{&protocolv1.Key{Name: "escape"}, &protocolv1.Key{Name: "esc"}},
		{&protocolv1.Key{Name: "Return"}, &protocolv1.Key{Name: "enter"}},
		{&protocolv1.Key{Name: "space", Text: " "}, &protocolv1.Key{Name: "space", Text: " "}},
		{&protocolv1.Key{Name: " "}, &protocolv1.Key{Name: "space", Text: " "}},
		{&protocolv1.Key{Name: "F12"}, &protocolv1.Key{Name: "f12"}},
		{&protocolv1.Key{Name: "kpplus", Text: "+"}, &protocolv1.Key{Name: "+", Text: "+"}},
		{&protocolv1.Key{Name: "kpmultiply"}, &protocolv1.Key{Name: "*", Text: "*"}},
		{&protocolv1.Key{Name: "a", Shift: true, Text: "A"}, &protocolv1.Key{Name: "a", Shift: true, Text: "A"}},
		{&protocolv1.Key{Name: "A"}, &protocolv1.Key{Name: "a", Shift: true, Text: "A"}},
		{&protocolv1.Key{Name: "c", Ctrl: true}, &protocolv1.Key{Name: "c", Ctrl: true}},
		{&protocolv1.Key{Name: "ctrl+c"}, &protocolv1.Key{Name: "c", Ctrl: true}},
		{&protocolv1.Key{Name: "\x03"}, &protocolv1.Key{Name: "c", Ctrl: true}},
		{&protocolv1.Key{Name: "alt+shift+x"}, &protocolv1.Key{Name: "x", Alt: true, Shift: true}},
		{&protocolv1.Key{Text: "q"}, &protocolv1.Key{Name: "q", Text: "q"}},
	}
	ctx := t.Context()
	for _, tc := range cases {
		if _, err := client.Press(ctx, &extensionsv1.PressWidgetRequest{Profile: "default", Extension: extensions.Itself, Id: "clock",
			Key: tc.sent}); err != nil {
			t.Errorf("Press(%v) = %v", tc.sent, err)
		}
	}
	got := s.pressed()
	if len(got) != len(cases) {
		t.Fatalf("the widget was given %d keys, want %d", len(got), len(cases))
	}
	for i, tc := range cases {
		if !proto.Equal(got[i], tc.want) {
			t.Errorf("Press(%v) reached the widget as %v, want %v", tc.sent, got[i], tc.want)
		}
	}
	for _, refused := range []*protocolv1.Key{{Name: "hyper"}, {Name: "f25"}, {}, {Text: "two"}} {
		if _, err := client.Press(ctx, &extensionsv1.PressWidgetRequest{Profile: "default", Extension: extensions.Itself, Id: "clock",
			Key: refused}); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("Press(%v) = %v, want INVALID_ARGUMENT", refused, err)
		}
	}
	if len(s.pressed()) != len(cases) {
		t.Error("a refused key reached the widget")
	}
}

// TestPressPasteReachesTheWidgetMarkedAsPaste verifies a paste reaches the widget as one key marked paste with its text whole and no
// name or modifier, and that a paste with no text is refused.
func TestPressPasteReachesTheWidgetMarkedAsPaste(t *testing.T) {
	s := &shelf{}
	s.put(s.clock(clockSpec()))
	_, _, _, client := widgetHarness(t, s)
	sent := &protocolv1.Key{Text: "pasted\ntext", Paste: true, Name: "v", Ctrl: true}
	if _, err := client.Press(t.Context(), &extensionsv1.PressWidgetRequest{Profile: "default", Extension: extensions.Itself,
		Id: "clock", Key: sent}); err != nil {
		t.Fatal(err)
	}
	got := s.pressed()
	if want := (&protocolv1.Key{Text: "pasted\ntext", Paste: true}); len(got) != 1 || !proto.Equal(got[0], want) {
		t.Errorf("pasted key = %v, want %v", got, want)
	}
	if _, err := client.Press(t.Context(), &extensionsv1.PressWidgetRequest{Profile: "default", Extension: extensions.Itself,
		Id: "clock", Key: &protocolv1.Key{Paste: true}}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("an empty paste = %v, want INVALID_ARGUMENT", err)
	}
}

// TestOpenAnswersTheUsageOfAClosedWidget verifies an Open the widget answers closed comes back with the usage line to show instead,
// and an Open that opens comes back with none.
func TestOpenAnswersTheUsageOfAClosedWidget(t *testing.T) {
	s := &shelf{}
	s.put(s.clock(clockSpec()))
	_, _, _, client := widgetHarness(t, s)
	closed, err := client.Open(t.Context(), &extensionsv1.OpenWidgetRequest{Profile: "default", Extension: extensions.Itself, Id: "clock",
		Argument: "nowhere"})
	if err != nil || closed.GetState().GetOpen() || closed.GetUsage() != "Usage: /clock [zone]" {
		t.Errorf("Open(nowhere) = %v, %v, want closed with the usage line", closed, err)
	}
	opened, err := client.Open(t.Context(), &extensionsv1.OpenWidgetRequest{Profile: "default", Extension: extensions.Itself, Id: "clock",
		Argument: "Paris"})
	if err != nil || !opened.GetState().GetOpen() || opened.GetUsage() != "" {
		t.Errorf("Open(Paris) = %v, %v, want open with no usage line", opened, err)
	}
}

// TestWidgetWatchSendsOnlyWhenTheWidgetsChange verifies Watch sends the widget list on subscribe, nothing for a change that leaves it
// as it was, and the list again once it differs.
func TestWidgetWatchSendsOnlyWhenTheWidgetsChange(t *testing.T) {
	s := &shelf{}
	s.put(s.clock(clockSpec()))
	cfg, host, _, client := widgetHarness(t, s)
	place(t, cfg, "plain", "name: plain\ntitle: Plain\nversion: 1.0.0\n")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream, err := client.Watch(ctx, &extensionsv1.WidgetsRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	sent := make(chan *extensionsv1.WidgetsResponse, 8)
	go func() {
		defer close(sent)
		for {
			listed, err := stream.Receive()
			if err != nil {
				return
			}
			sent <- listed
		}
	}()
	if first := <-sent; len(first.GetWidgets()) != 1 || first.GetWidgets()[0].GetKey() != "clock" {
		t.Fatalf("first Watch message = %v, want the clock alone", first)
	}
	// An extension change that leaves the widgets as they were sends nothing.
	if err := host.Turn(cfg, "plain", false); err != nil {
		t.Fatal(err)
	}
	select {
	case again := <-sent:
		t.Errorf("Watch sent an unchanged widget list again: %v", again)
	case <-time.After(300 * time.Millisecond):
	}
	s.put(s.clock(clockSpec()), s.clock(&protocolv1.Widget{Id: "timer", Mode: protocolv1.Mode_MODE_AMBIENT}))
	if err := host.Turn(cfg, "plain", false); err != nil {
		t.Fatal(err)
	}
	select {
	case changed := <-sent:
		if len(changed.GetWidgets()) != 2 || changed.GetWidgets()[1].GetKey() != "timer" {
			t.Errorf("Watch message after the widgets changed = %v, want clock and timer", changed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Watch sent nothing after the widgets changed")
	}
}

// TestWidgetCommandGlanceRendersTheWidgetAsText verifies the text a widget's slash command answers a client that does not show
// widgets: the widget opened with the argument, ticked once, and rendered once as a code block with its spans joined and a picture
// named by its type, or the usage line when the widget does not open.
func TestWidgetCommandGlanceRendersTheWidgetAsText(t *testing.T) {
	s := &shelf{}
	s.put(s.clock(clockSpec()))
	cfg, _, verbs, _ := widgetHarness(t, s)
	widget := &extensionsv1.Widget{Extension: extensions.Itself, Key: "clock", Spec: normalized(clockSpec())}
	said, err := verbs.Glance(t.Context(), cfg, widget, "Paris")
	if err != nil {
		t.Fatal(err)
	}
	if want := "```\nZone Paris\nticks |\n[picture image/png]\n```"; said != want {
		t.Errorf("Glance = %q, want %q", said, want)
	}
	if asked := s.asked(); strings.Join(asked, " ") != strings.Join([]string{extensions.KindOf(&protocolv1.WidgetOpen{}),
		extensions.KindOf(&protocolv1.WidgetTick{}), extensions.KindOf(&protocolv1.WidgetRender{})}, " ") {
		t.Errorf("Glance asked the widget %v, want one open, one tick and one render", asked)
	}
	closed, err := verbs.Glance(t.Context(), cfg, widget, "nowhere")
	if err != nil || closed != "Usage: /clock [zone]" {
		t.Errorf("Glance(nowhere) = %q, %v, want the usage line", closed, err)
	}
	if fenced := glanced(normalized(clockSpec()), &protocolv1.WidgetView{Lines: []*protocolv1.WidgetLine{
		{Spans: []*protocolv1.Span{{Text: "a ``` b"}}}}}); !strings.HasPrefix(fenced, "````\n") {
		t.Errorf("glanced text holding a fence = %q, want a longer fence", fenced)
	}
}
