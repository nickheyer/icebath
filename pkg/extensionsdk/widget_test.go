package extensionsdk

import (
	"context"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// TestWidgetInputCarriesEveryKeyField verifies a widget's Input is handed every field of the key the client sent, the paste mark
// among them, so a widget can tell pasted text from a key press.
func TestWidgetInputCarriesEveryKeyField(t *testing.T) {
	var got Key
	widget := Widget[struct{}]{
		ID:   "notes",
		Mode: ModeModal,
		Input: func(_ context.Context, state struct{}, key Key) (struct{}, bool, error) {
			got = key
			return state, true, nil
		},
		Render: func(context.Context, WidgetFrame[struct{}]) ([]Line, error) { return nil, nil },
	}
	bound, err := widget.bind()
	if err != nil {
		t.Fatal(err)
	}
	sent := &protocolv1.Key{Text: "two\nlines", Name: "", Ctrl: true, Alt: true, Shift: true, Paste: true}
	if _, err := bound.serve(t.Context(), &protocolv1.WidgetInput{Key: sent}); err != nil {
		t.Fatal(err)
	}
	want := Key{Text: "two\nlines", Ctrl: true, Alt: true, Shift: true, Paste: true}
	if got != want {
		t.Errorf("Input key = %+v, want %+v", got, want)
	}
}

// TestWidgetSpecAndViewCarryMeaningAlone verifies a widget's spec says what the widget is (its command, mode, refresh, and whether it
// ticks and takes keys) and its view carries each span's text, role and emphasis, and that a widget without Input or Tick refuses the
// key or tick the server would never send it.
func TestWidgetSpecAndViewCarryMeaningAlone(t *testing.T) {
	widget := Widget[struct{}]{
		ID:      "/clock",
		Help:    "Shows the time",
		Refresh: time.Millisecond,
		Tick:    func(_ context.Context, state struct{}) (struct{}, error) { return state, nil },
		Render: func(_ context.Context, frame WidgetFrame[struct{}]) ([]Line, error) {
			if frame.Cols != 40 || frame.Rows != 3 {
				t.Errorf("Render frame = %dx%d, want the asked 40x3", frame.Cols, frame.Rows)
			}
			return []Line{{{Text: "noon", Role: RoleAccent, Bold: true, Italic: true, Underline: true}}, PictureLine([]byte("png"))}, nil
		},
	}
	bound, err := widget.bind()
	if err != nil {
		t.Fatal(err)
	}
	spec := bound.spec.(*protocolv1.Widget)
	if spec.GetId() != "clock" || spec.GetMode() != ModeAmbient || !spec.GetTick() || spec.GetInput() ||
		spec.GetRefresh().AsDuration() != shortestRefresh {
		t.Errorf("spec = %v, want clock, ambient, ticking, no input, refresh %v", spec, shortestRefresh)
	}
	answer, err := bound.serve(t.Context(), &protocolv1.WidgetRender{Cols: 40, Rows: 3})
	if err != nil {
		t.Fatal(err)
	}
	view := answer.(*protocolv1.WidgetView)
	want := &protocolv1.WidgetView{Lines: []*protocolv1.WidgetLine{
		{Spans: []*protocolv1.Span{{Text: "noon", Role: RoleAccent, Bold: true, Italic: true, Underline: true}}},
		{Picture: []byte("png")},
	}}
	if !proto.Equal(view, want) {
		t.Errorf("view = %v, want %v", view, want)
	}
	if _, err := bound.serve(t.Context(), &protocolv1.WidgetInput{Key: &protocolv1.Key{Name: "esc"}}); err == nil {
		t.Error("a widget without Input took a key")
	}
	untimed := Widget[struct{}]{ID: "still", Render: widget.Render}
	still, err := untimed.bind()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := still.serve(t.Context(), &protocolv1.WidgetTick{}); err == nil {
		t.Error("a widget without Tick took a tick")
	}
	if got := still.spec.(*protocolv1.Widget); got.GetTick() || got.GetRefresh() != nil {
		t.Errorf("spec without Tick or Refresh = %v, want no tick and no refresh", got)
	}
}
