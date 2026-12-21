package extensionsdk

import (
	"context"
	"testing"

	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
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
