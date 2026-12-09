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
		{"a reply ends with its bell on", Attention{Kind: ReplyDone, Bell: true}, true},
		{"a reply ends with its bell off", Attention{Kind: ReplyDone}, false},
		{"a reply the user stopped", Attention{Kind: ReplyDone, Bell: true, Stopped: true}, false},
		{"a reply long enough for the bell", Attention{Kind: ReplyDone, Bell: true, Took: long, After: time.Minute}, true},
		{"a reply as long as the bell asks", Attention{Kind: ReplyDone, Bell: true, Took: time.Minute, After: time.Minute}, true},
		{"a reply shorter than the bell asks", Attention{Kind: ReplyDone, Bell: true, Took: short, After: time.Minute}, false},
		{"a reply that failed, its bell on", Attention{Kind: ReplyFailed, Bell: true, Took: long}, true},
		{"a reply that failed too soon", Attention{Kind: ReplyFailed, Bell: true, Took: short, After: time.Minute}, false},
		{"a wait on the user, however soon", Attention{Kind: WaitsOnYou, Bell: true, Took: short, After: time.Minute}, true},
		{"a wait with its bell off", Attention{Kind: WaitsOnYou}, false},
		{"the user types in that window", Attention{Kind: ReplyDone, Bell: true, Took: long, Typing: true}, false},
		{"the user types while the agent waits on them", Attention{Kind: WaitsOnYou, Bell: true, Typing: true}, false},
	} {
		if got := Weigh(step.a, display.NotifyOff, false, false, false).Bell; got != step.bell {
			t.Errorf("%s: the bell rings %v, want %v", step.name, got, step.bell)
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
		{"all, the terminal looked away from", done, display.NotifyAll, false, true, true, true},
		{"all, the terminal looked at", done, display.NotifyAll, false, false, true, false},
		{"all, a terminal without focus reports", done, display.NotifyAll, false, false, false, true},
		{"waiting covers a wait", waits, display.NotifyWaiting, false, true, true, true},
		{"waiting leaves out a reply that ended", done, display.NotifyWaiting, false, true, true, false},
		{"off", waits, display.NotifyOff, false, true, true, false},
		{"a terminal that ignores notifications", waits, display.NotifyAll, true, true, true, false},
		{"the user types in that window", Attention{Kind: WaitsOnYou, Typing: true}, display.NotifyAll, false, false, false, false},
		{"a reply the user stopped", Attention{Kind: ReplyDone, Stopped: true}, display.NotifyAll, false, true, true, false},
	} {
		if got := Weigh(step.a, step.notify, step.ignores, step.blurred, step.reported).Notify; got != step.goes {
			t.Errorf("%s: the notification goes %v, want %v", step.name, got, step.goes)
		}
	}
}
