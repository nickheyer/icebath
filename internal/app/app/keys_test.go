package app

import (
	"reflect"
	"testing"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// Saving the keys sends the written setting text for each action with unchanged keys, so every ${NAME} stays, and sends the current keys
// for every other action
func TestUnchangedKeysAreSavedAsWritten(t *testing.T) {
	changed := map[string][]string{"palette": {"ctrl+k"}, "open.chat": {"alt+n"}, "quit": {"ctrl+q"}}
	written := map[string]any{"palette": []any{"${PALETTE_KEY}"}, "open.chat": []any{"${CHAT_KEY}"}}
	used := map[string][]string{"palette": {"ctrl+k"}, "open.chat": {"alt+c"}}
	want := map[string]any{"palette": []any{"${PALETTE_KEY}"}, "open.chat": []string{"alt+n"}, "quit": []string{"ctrl+q"}}
	if got := keptAsWritten(changed, written, used); !reflect.DeepEqual(got, want) {
		t.Fatalf("the keys saved are %v", got)
	}
}

// The style row shows a style that refers to a variable in its written form, and shows any other style by its name with a capital first
// letter
func TestTheStyleIsShownAsWritten(t *testing.T) {
	for value, want := range map[string]string{`"${MY_STYLE}"`: "${MY_STYLE}", `"midnight"`: "Midnight"} {
		if got := shownStyle(tui.Ask{Key: appconfig.Style, Values: map[string]string{appconfig.Style: value}}); got != want {
			t.Errorf("the style %s is shown as %q", value, got)
		}
	}
}
