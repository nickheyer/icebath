package app

import (
	"time"

	tea "charm.land/bubbletea/v2"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/pkg/calls"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen whose key asks the server again every call it did not answer in time
const askAgainScreen = "ask_again"

// How long the window waits for its server to answer a request, as Answer wait says; none for no limit
func (a *App) RequestWait() time.Duration {
	return a.config.GetDuration(appconfig.RequestWait)
}

// Asks the person whether a call its server did not answer in time goes again: a warning names the call, the wait and the key that asks
// again, and the call is given up when the key is not pressed while the warning stands, or the window closes. A call made before the
// window runs, or with no window at all, is given up at once
func (a *App) Unanswered(timed *calls.TimedOut) bool {
	a.mu.Lock()
	kit := a.kit
	a.mu.Unlock()
	if kit == nil || kit.Env.Send == nil {
		return false
	}
	answer := make(chan bool, 1)
	a.asking.Lock()
	a.asked = append(a.asked, answer)
	a.asking.Unlock()
	defer a.unask(answer)
	// A call that changes something is said to have perhaps been done already, so asking it again is the person's choice made knowing that
	text := timed.Said()
	if key := kit.Env.Keys.Reach("open." + askAgainScreen); key != "" {
		text += " " + key + " asks again."
	}
	// Handed to the UI loop from a goroutine of its own, so a call made on that loop waits out its answer rather than the loop itself
	go kit.Apply(func() tea.Cmd { return kit.WM.Toast(text, wm.Warn, calls.Offered) })
	timer := time.NewTimer(calls.Offered)
	defer timer.Stop()
	select {
	case again := <-answer:
		return again
	case <-timer.C:
	case <-kit.Env.Ctx.Done():
	}
	return false
}

// Takes the answer of a call off the calls waiting on the person
func (a *App) unask(answer chan bool) {
	a.asking.Lock()
	defer a.asking.Unlock()
	for i, waiting := range a.asked {
		if waiting == answer {
			a.asked = append(a.asked[:i], a.asked[i+1:]...)
			return
		}
	}
}

// Whether a call waits on the person to say it goes again
func (a *App) unanswered() bool {
	a.asking.Lock()
	defer a.asking.Unlock()
	return len(a.asked) > 0
}

// Has every call that waits on the person go again
func (a *App) askAgain() {
	a.asking.Lock()
	defer a.asking.Unlock()
	for _, answer := range a.asked {
		select {
		case answer <- true:
		default:
		}
	}
	a.asked = nil
}

// The screen whose key asks again what the server did not answer in time, ready while a call waits on the person
func (a *App) againScreen() tui.Screen {
	return tui.Screen{ID: askAgainScreen, Title: "Ask again", Short: "Ask the server again for what it did not answer in time",
		Actions: []keys.Action{keys.Leading("", "open."+askAgainScreen, "ask again", "Ask the server again for what it did not answer in time", "W")},
		Ready:   func(*tui.Kit) bool { return a.unanswered() },
		Open: func(*tui.Kit, string) tea.Cmd {
			a.askAgain()
			return nil
		}}
}
