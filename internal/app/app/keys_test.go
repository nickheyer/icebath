package app

import (
	"reflect"
	"testing"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// keptAsWritten preserves raw ${VAR} entries for unchanged actions and writes current bindings for modified actions.
func TestUnchangedKeysAreSavedAsWritten(t *testing.T) {
	changed := map[string][]string{"palette": {"ctrl+k"}, "open.chat": {"alt+n"}, "quit": {"ctrl+q"}}
	written := map[string]any{"palette": []any{"${PALETTE_KEY}"}, "open.chat": []any{"${CHAT_KEY}"}}
	used := map[string][]string{"palette": {"ctrl+k"}, "open.chat": {"alt+c"}}
	want := map[string]any{"palette": []any{"${PALETTE_KEY}"}, "open.chat": []string{"alt+n"}, "quit": []string{"ctrl+q"}}
	if got := keptAsWritten(changed, written, used); !reflect.DeepEqual(got, want) {
		t.Fatalf("keptAsWritten() = %v, want %v", got, want)
	}
}

// shownStyle preserves ${VAR} references and capitalizes literal style names.
func TestTheStyleIsShownAsWritten(t *testing.T) {
	for value, want := range map[string]string{`"${MY_STYLE}"`: "${MY_STYLE}", `"midnight"`: "Midnight"} {
		if got := shownStyle(tui.Ask{Key: appconfig.Style, Values: map[string]string{appconfig.Style: value}}); got != want {
			t.Errorf("shownStyle(%s) = %q, want %q", value, got, want)
		}
	}
}
