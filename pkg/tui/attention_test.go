package tui

import (
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/display"
)

func TestWhenTheBellRings(t *testing.T) {
	long, short := 2*time.Minute, 3*time.Second
	for _, step := range []struct {
		name string
		a    Attention
		bell bool
	}{
		{"reply done with bell on", Attention{Kind: ReplyDone, Bell: true}, true},
		{"reply done with bell off", Attention{Kind: ReplyDone}, false},
		{"stopped reply", Attention{Kind: ReplyDone, Bell: true, Stopped: true}, false},
		{"reply meeting minimum duration", Attention{Kind: ReplyDone, Bell: true, Took: long, After: time.Minute}, true},
		{"reply matching minimum duration", Attention{Kind: ReplyDone, Bell: true, Took: time.Minute, After: time.Minute}, true},
		{"reply shorter than minimum duration", Attention{Kind: ReplyDone, Bell: true, Took: short, After: time.Minute}, false},
		{"failed reply with bell on", Attention{Kind: ReplyFailed, Bell: true, Took: long}, true},
		{"failed reply shorter than minimum duration", Attention{Kind: ReplyFailed, Bell: true, Took: short, After: time.Minute}, false},
		{"waiting prompt ignores minimum duration", Attention{Kind: WaitsOnYou, Bell: true, Took: short, After: time.Minute}, true},
		{"waiting prompt with bell off", Attention{Kind: WaitsOnYou}, false},
		{"typing suppresses bell", Attention{Kind: ReplyDone, Bell: true, Took: long, Typing: true}, false},
		{"typing suppresses bell while waiting", Attention{Kind: WaitsOnYou, Bell: true, Typing: true}, false},
	} {
		if got := Weigh(step.a, display.NotifyOff, false, false, false).Bell; got != step.bell {
			t.Errorf("%s: bell = %v, want %v", step.name, got, step.bell)
		}
	}
}

func TestWhenANotificationGoes(t *testing.T) {
	done, waits := Attention{Kind: ReplyDone}, Attention{Kind: WaitsOnYou}
	for _, step := range []struct {
		name                       string
		a                          Attention
		notify                     string
		ignores, blurred, reported bool
		goes                       bool
	}{
		{"all mode when terminal is unfocused", done, display.NotifyAll, false, true, true, true},
		{"all mode when terminal is focused", done, display.NotifyAll, false, false, true, false},
		{"all mode when focus reporting is unsupported", done, display.NotifyAll, false, false, false, true},
		{"waiting mode notifies on waiting prompt", waits, display.NotifyWaiting, false, true, true, true},
		{"waiting mode skips finished reply", done, display.NotifyWaiting, false, true, true, false},
		{"off mode", waits, display.NotifyOff, false, true, true, false},
		{"ignored by terminal", waits, display.NotifyAll, true, true, true, false},
		{"typing suppresses notification", Attention{Kind: WaitsOnYou, Typing: true}, display.NotifyAll, false, false, false, false},
		{"stopped reply suppresses notification", Attention{Kind: ReplyDone, Stopped: true}, display.NotifyAll, false, true, true, false},
	} {
		if got := Weigh(step.a, step.notify, step.ignores, step.blurred, step.reported).Notify; got != step.goes {
			t.Errorf("%s: notify = %v, want %v", step.name, got, step.goes)
		}
	}
}
